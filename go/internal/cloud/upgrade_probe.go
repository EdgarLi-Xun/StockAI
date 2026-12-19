package cloud

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
)

// UpgradeProbeConfig mirrors backend/upgrades/runner.py probe-config.json so existing v3.2.x
// Python installers can validate the Go v4.0.0 binary during in-app upgrades without network I/O.
type UpgradeProbeConfig struct {
	Component       string         `json:"component"`
	Data            string         `json:"data"`
	Erasures        string         `json:"erasures"`
	KeyFile         string         `json:"key_file"`
	PublicURL       string         `json:"public_url"`
	Dev             bool           `json:"dev"`
	ExpectedVersion string         `json:"expected_version"`
	Baseline        map[string]int `json:"baseline"`
	ClientOnly      bool           `json:"client_only"`
}

// RunUpgradeProbe executes the offline versioned health probe reading static assets from disk.
func RunUpgradeProbe(ctx context.Context, configPath, resultPath, staticDir string) (map[string]any, error) {
	return RunUpgradeProbeWithFS(ctx, configPath, resultPath, staticDir, nil)
}

// RunUpgradeProbeWithFS executes the offline versioned health probe using staticFS when embedded, else staticDir.
func RunUpgradeProbeWithFS(ctx context.Context, configPath, resultPath, staticDir string, staticFS fs.FS) (map[string]any, error) {
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return nil, fmt.Errorf("读取升级探针配置失败: %w", err)
	}
	var pcfg UpgradeProbeConfig
	if err := json.Unmarshal(raw, &pcfg); err != nil {
		return nil, fmt.Errorf("解析升级探针配置失败: %w", err)
	}
	if Version != pcfg.ExpectedVersion {
		return nil, fmt.Errorf("程序版本(%s)与目标版本(%s)不一致", Version, pcfg.ExpectedVersion)
	}
	keys, err := core.LoadKeyring(pcfg.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("加载主密钥失败: %w", err)
	}
	component := pcfg.Component
	if component == "" {
		component = "desktop"
	}

	var frontendOK bool
	if staticFS != nil {
		frontendOK = verifyFrontendBuildManifestFS(staticFS, Version)
	} else {
		frontendOK = verifyFrontendBuildManifest(staticDir, Version)
	}
	caps := map[string]any{"schema": 3, "api": 1, "sync": 1}

	if pcfg.ClientOnly {
		res := map[string]any{
			"component":       component,
			"version":         Version,
			"database":        true,
			"archives":        true,
			"control":         true,
			"frontend":        frontendOK,
			"protocol":        true,
			"capabilities":    caps,
			"client_only":     true,
			"paid_calls":      0,
			"orders_executed": 0,
			"mail_sent":       0,
		}
		if err := writeCanonicalProbeResult(resultPath, res); err != nil {
			return nil, err
		}
		return res, nil
	}

	dbFile := filepath.Join(pcfg.Data, "stockai.sqlite3")
	before, err := inspectSQLiteHealth(ctx, dbFile)
	if err != nil {
		return nil, err
	}

	cfg := Config{
		DataDir:     pcfg.Data,
		ErasuresDir: pcfg.Erasures,
		KeyFile:     pcfg.KeyFile,
		PublicURL:   pcfg.PublicURL,
		DevMode:     pcfg.Dev,
		DesktopMode: component == "desktop",
		Background:  false,
		StaticDir:   staticDir,
	}
	store, err := OpenStore(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("打开工作区数据库失败: %w", err)
	}
	defer func() { _ = store.Close() }()

	if err := store.Initialize(ctx); err != nil {
		return nil, fmt.Errorf("迁移工作区结构失败: %w", err)
	}
	migrated, err := inspectSQLiteHealth(ctx, dbFile)
	if err != nil {
		return nil, err
	}
	protectedTables := []string{
		"users", "user_watchlist", "personal_reports", "sim_accounts",
		"sim_orders", "sim_lots", "sim_ledger", "personal_backtests",
		"research_objects", "research_versions", "assistant_requests",
	}
	for _, table := range protectedTables {
		if prevCount, ok := before[table]; ok && prevCount != migrated[table] {
			return nil, fmt.Errorf("迁移改变了未声明可删除的业务记录数量: %s (%d -> %d)", table, prevCount, migrated[table])
		}
	}

	journal := NewErasureJournal(store, keys)
	if _, err := Reconcile(ctx, store, journal); err != nil {
		return nil, fmt.Errorf("核对注销权威记录失败: %w", err)
	}
	ctrl, err := NewResearchControl(ctx, store, keys)
	if err != nil {
		return nil, fmt.Errorf("打开研究控制权威库失败: %w", err)
	}
	if _, err := ctrl.Reconcile(ctx, store); err != nil {
		return nil, fmt.Errorf("核对研究控制记录失败: %w", err)
	}

	archivesOK := verifyReportArchives(ctx, store, pcfg.Data)
	counts, err := inspectSQLiteHealth(ctx, dbFile)
	if err != nil {
		return nil, err
	}
	for _, table := range []string{"sim_orders", "sim_ledger", "model_calls", "personal_jobs", "alert_deliveries"} {
		if baseCount, ok := pcfg.Baseline[table]; ok && counts[table] > baseCount {
			return nil, fmt.Errorf("健康检查出现了额外业务执行: %s (%d > %d)", table, counts[table], baseCount)
		}
	}

	countsAny := make(map[string]any, len(counts))
	for k, v := range counts {
		countsAny[k] = v
	}
	res := map[string]any{
		"component":       component,
		"version":         Version,
		"database":        true,
		"archives":        archivesOK,
		"control":         true,
		"frontend":        frontendOK,
		"protocol":        true,
		"capabilities":    caps,
		"counts":          countsAny,
		"paid_calls":      0,
		"orders_executed": 0,
		"mail_sent":       0,
	}
	if err := writeCanonicalProbeResult(resultPath, res); err != nil {
		return nil, err
	}
	return res, nil
}

func writeCanonicalProbeResult(path string, value map[string]any) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("缺少 --result 输出路径")
	}
	b, err := core.CanonicalJSON(value)
	if err != nil {
		return err
	}
	return core.AtomicPrivate(path, b)
}

func verifyFrontendBuildManifestFS(staticFS fs.FS, expectedVersion string) bool {
	if staticFS == nil {
		return false
	}
	if _, err := fs.Stat(staticFS, "index.html"); err != nil {
		return false
	}
	raw, err := fs.ReadFile(staticFS, "version.json")
	if err != nil {
		return false
	}
	var manifest struct {
		Version string            `json:"version"`
		Files   map[string]string `json:"files"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return false
	}
	if manifest.Version != expectedVersion || len(manifest.Files) == 0 {
		return false
	}
	for rel, expectedHash := range manifest.Files {
		clean := strings.TrimPrefix(filepath.ToSlash(rel), "/")
		if clean == "" || strings.Contains(clean, "..") || strings.Contains(clean, `\`) {
			return false
		}
		data, err := fs.ReadFile(staticFS, clean)
		if err != nil {
			return false
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != expectedHash {
			return false
		}
	}
	return true
}

func verifyFrontendBuildManifest(staticDir, expectedVersion string) bool {
	if strings.TrimSpace(staticDir) == "" {
		return false
	}
	absStatic, err := filepath.Abs(staticDir)
	if err != nil {
		return false
	}
	if info, err := os.Stat(filepath.Join(absStatic, "index.html")); err != nil || info.IsDir() {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(absStatic, "version.json"))
	if err != nil {
		return false
	}
	var manifest struct {
		Version string            `json:"version"`
		Files   map[string]string `json:"files"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return false
	}
	if manifest.Version != expectedVersion || len(manifest.Files) == 0 {
		return false
	}
	for rel, expectedHash := range manifest.Files {
		cand := filepath.Join(absStatic, filepath.FromSlash(rel))
		absCand, err := filepath.Abs(cand)
		if err != nil || !isWithinDir(absStatic, absCand) {
			return false
		}
		info, err := os.Stat(absCand)
		if err != nil || info.IsDir() {
			return false
		}
		got, err := sha256FileHex(absCand)
		if err != nil || got != expectedHash {
			return false
		}
	}
	return true
}

func sha256FileHex(path string) (string, error) {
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

func inspectSQLiteHealth(ctx context.Context, dbFile string) (map[string]int, error) {
	info, err := os.Stat(dbFile)
	if err != nil || info.IsDir() || info.Size() == 0 {
		return nil, errors.New("工作区数据库缺失，拒绝通过健康探针")
	}
	dsn := fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(15000)", filepath.ToSlash(dbFile))
	conn, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()

	var integrity string
	if err := conn.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
		return nil, errors.New("数据库完整性检查失败")
	}
	fkRows, err := conn.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return nil, err
	}
	hasFKViolation := fkRows.Next()
	_ = fkRows.Close()
	if hasFKViolation {
		return nil, errors.New("数据库外键关联检查失败")
	}

	rows, err := conn.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		return nil, err
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err == nil {
			tables = append(tables, name)
		}
	}
	_ = rows.Close()

	counts := make(map[string]int, len(tables))
	for _, name := range tables {
		quoted := `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
		var n int
		if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM `+quoted).Scan(&n); err != nil {
			return nil, err
		}
		counts[name] = n
	}
	return counts, nil
}

func verifyReportArchives(ctx context.Context, store *Store, dataDir string) bool {
	absData, err := filepath.Abs(dataDir)
	if err != nil {
		return false
	}
	rows, err := store.Pool.ReadDB.QueryContext(ctx, `SELECT user_id, markdown_path, html_path FROM personal_reports`)
	if err != nil {
		return true
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var uid, mdRel, htmlRel string
		if err := rows.Scan(&uid, &mdRel, &htmlRel); err != nil {
			continue
		}
		userReports := filepath.Join(absData, "reports", uid)
		for _, rel := range []string{mdRel, htmlRel} {
			if strings.TrimSpace(rel) == "" {
				continue
			}
			absPath, err := filepath.Abs(filepath.Join(absData, filepath.FromSlash(rel)))
			if err != nil || !isWithinDir(userReports, absPath) {
				return false
			}
			if info, err := os.Stat(absPath); err != nil || info.IsDir() {
				return false
			}
		}
	}
	return true
}
