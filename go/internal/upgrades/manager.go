package upgrades

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/google/uuid"
)

// TerminalStatuses are immutable final upgrade transaction states matching backend/upgrades/manager.py.
var TerminalStatuses = map[string]bool{
	"succeeded":       true,
	"rolled_back":     true,
	"failed":          true,
	"cancelled":       true,
	"manual_recovery": true,
}

// HealthReport is returned by Runner.Probe to validate a prepared upgrade before cutover.
type HealthReport struct {
	Version      string         `json:"version"`
	Component    string         `json:"component"`
	Capabilities map[string]int `json:"capabilities"`
	Database     bool           `json:"database"`
	Archives     bool           `json:"archives"`
	Control      bool           `json:"control"`
	Frontend     bool           `json:"frontend"`
	Protocol     bool           `json:"protocol"`
}

// Runner is a fixed local executor (never supplied by HTTP input).
type Runner interface {
	Prepare(tx map[string]any, packagePath string) (map[string]any, error)
	Probe(tx map[string]any, installed map[string]any) (HealthReport, error)
	Activate(tx map[string]any, installed map[string]any) error
	StopNew(tx map[string]any) error
	Rollback(tx map[string]any) error
}

// CheckpointManager creates and restores pre-upgrade checkpoints.
type CheckpointManager interface {
	CheckMaterials() error
	Make(txID string) (map[string]any, error)
	Restore(checkpoint map[string]any) error
}

// ManagerConfig configures the upgrade Manager.
type ManagerConfig struct {
	Folder               string
	WorkspaceDir         string
	ControlDir           string
	RootFile             string
	Source               string
	GitHubAPIBase        string
	GitHubDownloadBase   string
	HTTPClient           *http.Client
	AllowLoopbackForTest bool
	StateKey             []byte
	FallbackStateKey     []byte
	Target               Target
	Checkpoints          CheckpointManager
	OnMaintenance        func(enabled bool) error
	HasBlockers          func() []string
}

// Manager coordinates verified upgrade transactions, package uploads, preflight, execution, and recovery.
type Manager struct {
	cfg   ManagerConfig
	State *State
}

// NewManager opens the HMAC-chained upgrade state and initializes default settings if absent.
func NewManager(cfg ManagerConfig) (*Manager, error) {
	st, err := NewState(cfg.Folder, cfg.StateKey)
	if err != nil && len(cfg.FallbackStateKey) > 0 && isUpgradeStateAuthError(err) {
		st, err = NewState(cfg.Folder, cfg.FallbackStateKey)
		if err == nil {
			cfg.StateKey = append([]byte(nil), cfg.FallbackStateKey...)
		}
	}
	if err != nil {
		return nil, err
	}
	if _, ok, err := st.Get("settings"); err != nil {
		return nil, err
	} else if !ok {
		ch := "stable"
		if v, err := ParseVersion(cfg.Target.Version); err == nil && len(v.Pre) > 0 {
			ch = "preview"
		}
		if err := st.Put("settings", map[string]any{
			"channel":            ch,
			"automatic_check":    true,
			"automatic_download": false,
		}); err != nil {
			return nil, err
		}
	}
	return &Manager{cfg: cfg, State: st}, nil
}

func isUpgradeStateAuthError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return msg == "升级锚点签名无效" || msg == "升级状态链损坏"
}

func (m *Manager) lock() (*core.ProcessLock, error) {
	return core.AcquireProcessLock(filepath.Join(m.cfg.Folder, "upgrade.lock"), false, time.Second)
}

// Trust opens the Trust verifier backed by Manager.State.
func (m *Manager) Trust() (*Trust, error) {
	return NewTrust(m.State, m.cfg.RootFile)
}

// Current returns the active upgrade transaction, if any.
func (m *Manager) Current() (map[string]any, error) {
	activeAny, ok, err := m.State.Get("active")
	if err != nil || !ok {
		return nil, err
	}
	ident, ok := activeAny.(string)
	if !ok || ident == "" {
		return nil, nil
	}
	txAny, ok, err := m.State.Get("transaction:" + ident)
	if err != nil || !ok {
		return nil, err
	}
	tx, _ := txAny.(map[string]any)
	return tx, nil
}

// Status returns a summary suitable for system upgrade status APIs matching SystemSettings.vue.
func (m *Manager) Status() (map[string]any, error) {
	settings := m.settingsMap()
	src := m.source()
	repo := ParseRepository(src)
	sourceKind := "unconfigured"
	var releasePage any
	if repo != "" {
		sourceKind = "github"
		releasePage = "https://github.com/" + repo + "/releases"
	} else if src != "" {
		sourceKind = "signed"
	}
	checkAny, _, _ := m.State.Get("check")
	check, _ := checkAny.(map[string]any)
	if check == nil || check["source_id"] != m.sourceID(settings) {
		check = map[string]any{"status": "never_checked"}
	}
	tx, err := m.Current()
	if err != nil {
		return nil, err
	}
	hist, _, err := m.State.Get("history")
	if err != nil {
		return nil, err
	}
	if hist == nil {
		hist = []any{}
	} else if s, ok := hist.([]any); ok && len(s) > 30 {
		hist = s[len(s)-30:]
	}
	cleanup, _, _ := m.State.Get("cache-cleanup")
	return map[string]any{
		"component":         m.cfg.Target.Component,
		"version":           m.cfg.Target.Version,
		"current_version":   m.cfg.Target.Version,
		"platform":          m.cfg.Target.Platform,
		"architecture":      m.cfg.Target.Architecture,
		"form":              m.cfg.Target.Form,
		"source_configured": src != "",
		"source_kind":       sourceKind,
		"release_page":      releasePage,
		"check":             check,
		"capabilities":      m.cfg.Target.Capabilities,
		"settings":          settings,
		"transaction":       tx,
		"history":           hist,
		"cache_cleanup":     cleanup,
		"executor":          m.cfg.Target.Component == "desktop",
	}, nil
}

// SetMaintenance toggles maintenance mode either via callback (e.g. cloud_meta) or local marker file.
func (m *Manager) SetMaintenance(enabled bool) error {
	if m.cfg.OnMaintenance != nil {
		return m.cfg.OnMaintenance(enabled)
	}
	val := []byte("0")
	if enabled {
		val = []byte("1")
	}
	return core.AtomicPrivate(filepath.Join(m.cfg.Folder, "maintenance"), val)
}

// PlanSigned verifies a signed release envelope and creates a planned upgrade transaction.
func (m *Manager) PlanSigned(envelope map[string]any, now time.Time) (map[string]any, error) {
	l, err := m.lock()
	if err != nil {
		return nil, NewUpgradeError("BUSY")
	}
	defer func() { _ = l.Release() }()

	if cur, err := m.Current(); err != nil {
		return nil, err
	} else if cur != nil {
		st, _ := cur["status"].(string)
		if !TerminalStatuses[st] {
			return nil, NewUpgradeError("BUSY")
		}
	}

	trust, err := m.Trust()
	if err != nil {
		return nil, err
	}
	release, err := trust.Release(envelope, m.cfg.Target, now)
	if err != nil {
		return nil, err
	}
	relHash, err := core.Digest(release)
	if err != nil {
		return nil, err
	}
	wsAbs, err := filepath.Abs(m.cfg.WorkspaceDir)
	if err != nil {
		return nil, err
	}
	ctrlAbs, err := filepath.Abs(m.cfg.ControlDir)
	if err != nil {
		return nil, err
	}
	ident := strings.ReplaceAll(uuid.NewString(), "-", "")
	nowISO := core.StampUTC(now)
	tx := map[string]any{
		"id":             ident,
		"component":      m.cfg.Target.Component,
		"from_version":   m.cfg.Target.Version,
		"target_version": release["version"],
		"release":        release,
		"release_hash":   relHash,
		"trust":          "signed",
		"status":         "planned",
		"created_at":     nowISO,
		"updated_at":     nowISO,
		"writes_opened":  false,
		"actor":          nil,
		"checkpoint":     nil,
		"error":          nil,
		"workspace":      wsAbs,
		"control":        ctrlAbs,
	}
	confirmHash, err := core.Digest(map[string]any{
		"id":             tx["id"],
		"component":      tx["component"],
		"from_version":   tx["from_version"],
		"target_version": tx["target_version"],
		"release_hash":   tx["release_hash"],
		"workspace":      tx["workspace"],
		"control":        tx["control"],
	})
	if err != nil {
		return nil, err
	}
	tx["confirmation"] = confirmHash
	if err := m.State.Put("envelope:"+ident, envelope); err != nil {
		return nil, err
	}
	if err := m.State.Put("active", ident); err != nil {
		return nil, err
	}
	if err := m.State.Put("transaction:"+ident, tx); err != nil {
		return nil, err
	}
	return tx, nil
}

// PackagePath returns the download/upload payload path for transaction id.
func (m *Manager) PackagePath(ident string) string {
	filename := "payload.zip"
	if m.cfg.Target.Form == "exe" {
		filename = "payload.exe"
	}
	return filepath.Join(m.cfg.Folder, "downloads", ident, filename)
}

func (m *Manager) updateTx(tx map[string]any, status string, extra map[string]any) (map[string]any, error) {
	clonedAny, err := deepCloneJSON(tx)
	if err != nil {
		return nil, err
	}
	next := clonedAny.(map[string]any)
	next["status"] = status
	next["updated_at"] = core.StampUTC(time.Time{})
	for k, v := range extra {
		next[k] = v
	}
	ident, _ := next["id"].(string)
	if err := m.State.Put("transaction:"+ident, next); err != nil {
		return nil, err
	}
	return next, nil
}

// UploadChunk appends a verified chunk (<= 4 MiB) to the transaction payload and verifies SHA-256 on completion.
func (m *Manager) UploadChunk(ident string, offset int64, data []byte) (map[string]any, error) {
	l, err := m.lock()
	if err != nil {
		return nil, NewUpgradeError("BUSY")
	}
	defer func() { _ = l.Release() }()

	txAny, ok, err := m.State.Get("transaction:" + ident)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, NewUpgradeError("BUSY")
	}
	tx := txAny.(map[string]any)
	st, _ := tx["status"].(string)
	if st != "planned" && st != "uploading" {
		return nil, NewUpgradeError("BUSY")
	}
	if len(data) > 4*1024*1024 {
		return nil, NewUpgradeError("PACKAGE")
	}
	rel := tx["release"].(map[string]any)
	pkg := rel["package"].(map[string]any)
	expectedSize, _ := asStrictInt(pkg["size"])
	expectedSHA, _ := pkg["sha256"].(string)

	pkgPath := m.PackagePath(ident)
	if err := os.MkdirAll(filepath.Dir(pkgPath), 0o700); err != nil {
		return nil, err
	}
	var currentSize int64
	if info, err := os.Stat(pkgPath); err == nil {
		currentSize = info.Size()
	}
	if offset != currentSize || currentSize+int64(len(data)) > int64(expectedSize) {
		return nil, NewUpgradeError("PACKAGE", "上传偏移与当前目标不一致")
	}
	f, err := os.OpenFile(pkgPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	newSize := currentSize + int64(len(data))
	done := newSize == int64(expectedSize)
	if done {
		gotSHA, err := FileSHA256(pkgPath)
		if err != nil || gotSHA != expectedSHA {
			_, _ = m.updateTx(tx, "failed", map[string]any{"error": "PACKAGE"})
			return nil, NewUpgradeError("PACKAGE")
		}
		return m.updateTx(tx, "verified", map[string]any{"downloaded": newSize})
	}
	return m.updateTx(tx, "uploading", map[string]any{"downloaded": newSize})
}

// Preflight validates workspace binding, release trust, package hash, source ZIP sanity, and checkpoint materials.
func (m *Manager) Preflight(ident string, executor bool, now time.Time) (map[string]any, error) {
	txAny, ok, err := m.State.Get("transaction:" + ident)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, NewUpgradeError("BUSY")
	}
	tx := txAny.(map[string]any)
	st, _ := tx["status"].(string)
	if TerminalStatuses[st] {
		return tx, nil
	}

	wsAbs, _ := filepath.Abs(m.cfg.WorkspaceDir)
	ctrlAbs, _ := filepath.Abs(m.cfg.ControlDir)
	if tx["workspace"] != wsAbs || tx["control"] != ctrlAbs {
		return nil, NewUpgradeError("RECOVERY", "计划所属工作区与当前目录不同，拒绝执行")
	}

	if tx["trust"] == "github-sha256" {
		if err := m.BindGitHub(tx); err != nil {
			return nil, err
		}
	} else {
		envAny, ok, err := m.State.Get("envelope:" + ident)
		if err != nil || !ok {
			return nil, NewUpgradeError("UNTRUSTED")
		}
		trust, err := m.Trust()
		if err != nil {
			return nil, err
		}
		if _, err := trust.Release(envAny.(map[string]any), m.cfg.Target, now); err != nil {
			return nil, err
		}
	}

	blockers := []string{}
	rel := tx["release"].(map[string]any)
	pkg := rel["package"].(map[string]any)
	expectedSize, _ := asStrictInt(pkg["size"])
	expectedSHA, _ := pkg["sha256"].(string)
	pkgPath := m.PackagePath(ident)
	info, statErr := os.Stat(pkgPath)
	if statErr != nil || info.IsDir() || info.Size() != int64(expectedSize) {
		blockers = append(blockers, "升级包尚未完整验证")
	} else if gotSHA, err := FileSHA256(pkgPath); err != nil || gotSHA != expectedSHA {
		blockers = append(blockers, "升级包尚未完整验证")
	}

	if m.cfg.Target.Form == "source" && statErr == nil && !info.IsDir() {
		zr, zErr := zip.OpenReader(pkgPath)
		if zErr != nil {
			blockers = append(blockers, "源码安装包不是有效 ZIP")
		} else {
			var expanded uint64
			for _, f := range zr.File {
				expanded += f.UncompressedSize64
			}
			_ = zr.Close()
			if expanded > 6*1024*1024*1024 {
				blockers = append(blockers, "解包规模超过允许上限")
			}
		}
	}

	if m.cfg.HasBlockers != nil {
		blockers = append(blockers, m.cfg.HasBlockers()...)
	}
	if m.cfg.Checkpoints != nil {
		if err := m.cfg.Checkpoints.CheckMaterials(); err != nil {
			blockers = append(blockers, err.Error())
		}
	}

	if m.cfg.Target.Component != "desktop" && !executor {
		return m.updateTx(tx, "awaiting_operator", map[string]any{
			"blockers":         blockers,
			"operator_command": fmt.Sprintf("stockai-server upgrade execute --id %s --component %s", ident, m.cfg.Target.Component),
		})
	}
	nextStatus := "waiting_confirmation"
	if len(blockers) > 0 {
		nextStatus = "preflight_blocked"
	}
	return m.updateTx(tx, nextStatus, map[string]any{"blockers": blockers})
}

// Execute runs the full transactional upgrade: preflight -> maintenance -> checkpoint -> prepare -> probe -> activate (or rollback).
func (m *Manager) Execute(ident, confirmation string, runner Runner, actor string, now time.Time) (map[string]any, error) {
	l, err := m.lock()
	if err != nil {
		return nil, NewUpgradeError("BUSY")
	}
	defer func() { _ = l.Release() }()

	txAny, ok, err := m.State.Get("transaction:" + ident)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, NewUpgradeError("CONFIRMATION")
	}
	tx := txAny.(map[string]any)
	if tx["confirmation"] != confirmation {
		return nil, NewUpgradeError("CONFIRMATION")
	}
	st, _ := tx["status"].(string)
	if TerminalStatuses[st] {
		return tx, nil
	}
	activeAny, _, _ := m.State.Get("active")
	if activeAny != ident || !isExecutableStatus(st) {
		return nil, NewUpgradeError("BUSY")
	}
	tx, err = m.Preflight(ident, true, now)
	if err != nil {
		return nil, err
	}
	if tx["status"] != "waiting_confirmation" {
		return nil, NewUpgradeError("RECOVERY", "升级预检尚有阻断项")
	}
	if err := m.SetMaintenance(true); err != nil {
		return nil, err
	}
	if actor == "" {
		actor = "operator"
	}
	tx, err = m.updateTx(tx, "backup", map[string]any{"actor": actor})
	if err != nil {
		return nil, err
	}

	var checkpoint map[string]any
	execErr := func() error {
		if m.cfg.Checkpoints != nil {
			cp, err := m.cfg.Checkpoints.Make(ident)
			if err != nil {
				return err
			}
			checkpoint = cp
		}
		var err error
		tx, err = m.updateTx(tx, "preparing", map[string]any{"checkpoint": checkpoint})
		if err != nil {
			return err
		}
		installed, err := runner.Prepare(tx, m.PackagePath(ident))
		if err != nil {
			return err
		}
		tx, err = m.updateTx(tx, "migrating", map[string]any{"installation": installed})
		if err != nil {
			return err
		}
		health, err := runner.Probe(tx, installed)
		if err != nil {
			return err
		}
		rel := tx["release"].(map[string]any)
		provides := rel["provides"].(map[string]any)
		if !healthMatches(health, tx["target_version"].(string), m.cfg.Target.Component, provides) {
			return NewUpgradeError("HEALTH", "新版本未通过完整健康检查或实际协议能力不符")
		}
		tx, err = m.updateTx(tx, "switching", map[string]any{"health": health})
		if err != nil {
			return err
		}
		if err := runner.Activate(tx, installed); err != nil {
			return err
		}
		tx, err = m.updateTx(tx, "succeeded", map[string]any{
			"writes_opened":  true,
			"actual_version": health.Version,
		})
		if err != nil {
			return err
		}
		if err := m.recordHistory(tx); err != nil {
			return err
		}
		return m.SetMaintenance(false)
	}()

	if execErr == nil {
		return tx, nil
	}

	code := "INSTALL_FAILED"
	var ue *UpgradeError
	if errors.As(execErr, &ue) {
		code = ue.Code
	}
	tx, _ = m.updateTx(tx, "rolling_back", map[string]any{"error": code})
	rbErr := func() error {
		if err := runner.StopNew(tx); err != nil {
			return err
		}
		if checkpoint != nil && m.cfg.Checkpoints != nil {
			if err := m.cfg.Checkpoints.Restore(checkpoint); err != nil {
				return err
			}
		}
		return runner.Rollback(tx)
	}()
	if rbErr != nil {
		tx, _ = m.updateTx(tx, "manual_recovery", map[string]any{
			"error":          code,
			"rollback_error": "RESTORE_FAILED",
		})
		_ = m.recordHistory(tx)
		return tx, nil
	}
	tx, _ = m.updateTx(tx, "rolled_back", map[string]any{"actual_version": tx["from_version"]})
	_ = m.recordHistory(tx)
	_ = m.SetMaintenance(false)
	return tx, nil
}

// Recover reconciles an interrupted mid-flight transaction on startup.
func (m *Manager) Recover(runner Runner) (map[string]any, error) {
	l, err := m.lock()
	if err != nil {
		return nil, NewUpgradeError("BUSY")
	}
	defer func() { _ = l.Release() }()

	tx, err := m.Current()
	if err != nil || tx == nil {
		return tx, err
	}
	st, _ := tx["status"].(string)
	if TerminalStatuses[st] || isPreExecutionStatus(st) {
		return tx, nil
	}
	if err := m.SetMaintenance(true); err != nil {
		return nil, err
	}
	if opened, _ := tx["writes_opened"].(bool); opened {
		return m.updateTx(tx, "manual_recovery", map[string]any{"error": "WRITES"})
	}
	if err := runner.StopNew(tx); err != nil {
		return m.updateTx(tx, "manual_recovery", map[string]any{"error": "RESTORE_FAILED"})
	}
	if cp, ok := tx["checkpoint"].(map[string]any); ok && cp != nil && m.cfg.Checkpoints != nil {
		if err := m.cfg.Checkpoints.Restore(cp); err != nil {
			return m.updateTx(tx, "manual_recovery", map[string]any{"error": "RESTORE_FAILED"})
		}
	}
	if err := runner.Rollback(tx); err != nil {
		return m.updateTx(tx, "manual_recovery", map[string]any{"error": "RESTORE_FAILED"})
	}
	tx, err = m.updateTx(tx, "rolled_back", map[string]any{
		"error":          "INTERRUPTED",
		"actual_version": tx["from_version"],
	})
	if err != nil {
		return nil, err
	}
	_ = m.recordHistory(tx)
	_ = m.SetMaintenance(false)
	return tx, nil
}

// Rollback reverts a non-opened transaction or enters manual_recovery if writes already opened.
func (m *Manager) Rollback(ident, confirmation string, runner Runner) (map[string]any, error) {
	txAny, ok, err := m.State.Get("transaction:" + ident)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, NewUpgradeError("CONFIRMATION")
	}
	tx := txAny.(map[string]any)
	if tx["confirmation"] != confirmation {
		return nil, NewUpgradeError("CONFIRMATION")
	}
	st, _ := tx["status"].(string)
	if st == "rolled_back" || st == "cancelled" {
		return tx, nil
	}
	if opened, _ := tx["writes_opened"].(bool); opened {
		_ = m.SetMaintenance(true)
		if m.cfg.Checkpoints != nil {
			_, _ = m.cfg.Checkpoints.Make(strings.ReplaceAll(uuid.NewString(), "-", ""))
		}
		_, _ = m.updateTx(tx, "manual_recovery", map[string]any{"error": "WRITES"})
		return nil, NewUpgradeError("WRITES")
	}
	l, err := m.lock()
	if err != nil {
		return nil, NewUpgradeError("BUSY")
	}
	defer func() { _ = l.Release() }()
	if err := m.SetMaintenance(true); err != nil {
		return nil, err
	}
	if cp, ok := tx["checkpoint"].(map[string]any); ok && cp != nil && m.cfg.Checkpoints != nil {
		if err := m.cfg.Checkpoints.Restore(cp); err != nil {
			return nil, err
		}
	}
	if err := runner.Rollback(tx); err != nil {
		return nil, err
	}
	tx, err = m.updateTx(tx, "rolled_back", map[string]any{"actual_version": tx["from_version"]})
	if err != nil {
		return nil, err
	}
	_ = m.recordHistory(tx)
	_ = m.SetMaintenance(false)
	return tx, nil
}

func (m *Manager) recordHistory(tx map[string]any) error {
	histAny, _, err := m.State.Get("history")
	if err != nil {
		return err
	}
	hist, _ := histAny.([]any)
	entry := map[string]any{}
	for _, k := range []string{"id", "component", "from_version", "target_version", "actual_version", "status", "release_hash", "created_at", "updated_at", "error", "writes_opened"} {
		entry[k] = tx[k]
	}
	hist = append(hist, entry)
	return m.State.Put("history", hist)
}

func isExecutableStatus(st string) bool {
	switch st {
	case "verified", "waiting_confirmation", "preflight_blocked", "awaiting_operator", "exit_requested":
		return true
	}
	return false
}

func isPreExecutionStatus(st string) bool {
	switch st {
	case "planned", "downloading", "uploading", "verified", "download_failed", "download_paused", "awaiting_operator", "preflight_blocked", "waiting_confirmation":
		return true
	}
	return false
}

func healthMatches(h HealthReport, targetVersion, component string, provides map[string]any) bool {
	if h.Version != targetVersion || h.Component != component {
		return false
	}
	if !h.Database || !h.Archives || !h.Control || !h.Frontend || !h.Protocol {
		return false
	}
	if len(h.Capabilities) != len(provides) {
		return false
	}
	for k, v := range provides {
		want, ok := asStrictInt(v)
		if !ok || h.Capabilities[k] != want {
			return false
		}
	}
	return true
}

// FileSHA256 streams a file and returns its lowercase hex SHA-256 digest.
func FileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
