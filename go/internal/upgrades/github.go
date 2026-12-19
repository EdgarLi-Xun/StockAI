package upgrades

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/google/uuid"
)

// DefaultGitHubSource is the canonical public GitHub Releases endpoint for desktop EXE discovery.
const DefaultGitHubSource = "https://api.github.com/repos/EdgarLi-Xun/StockAI/releases"

const maxPackageBytes int64 = 2 * 1024 * 1024 * 1024

var (
	githubAssetHosts = map[string]bool{
		"github.com":                        true,
		"release-assets.githubusercontent.com": true,
		"objects.githubusercontent.com":     true,
		"github-releases.githubusercontent.com": true,
	}
	ghAPIRepoRe    = regexp.MustCompile(`^/repos/([A-Za-z0-9][A-Za-z0-9-]*)/([A-Za-z0-9_][A-Za-z0-9_.-]*)/releases/?$`)
	ghWebRepoRe    = regexp.MustCompile(`^/([A-Za-z0-9][A-Za-z0-9-]*)/([A-Za-z0-9_][A-Za-z0-9_.-]*?)(?:\.git)?(?:/releases)?/?$`)
	ghDownloadRe   = regexp.MustCompile(`^/[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_][A-Za-z0-9_.-]*/releases/download/[^/]+/StockAI-[A-Za-z0-9._-]+$`)
	gnuChecksumRe  = regexp.MustCompile(`^([0-9a-f]{64})  ([A-Za-z0-9][A-Za-z0-9._-]{0,180})$`)
	downloadMu     sync.Mutex
	downloadCancel = map[string]context.CancelFunc{}
)

// ParseRepository extracts "owner/repo" from an official GitHub API or web URL.
func ParseRepository(source string) string {
	u, err := url.Parse(strings.TrimSpace(source))
	if err != nil || u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	var m []string
	switch host {
	case "api.github.com":
		m = ghAPIRepoRe.FindStringSubmatch(u.Path)
	case "github.com":
		m = ghWebRepoRe.FindStringSubmatch(u.Path)
	default:
		return ""
	}
	if len(m) != 3 {
		return ""
	}
	return m[1] + "/" + m[2]
}

// GitHubAssetURL constructs the canonical download URL for a release asset.
func GitHubAssetURL(repo, version, name string) string {
	return fmt.Sprintf("https://github.com/%s/releases/download/%s/%s", repo, url.PathEscape("v"+version), url.PathEscape(name))
}

// IsAllowedGitHubAssetURL restricts HTTPS downloads strictly to official GitHub release hosts.
func IsAllowedGitHubAssetURL(raw string, allowLoopbackForTest bool) bool {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Fragment != "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if allowLoopbackForTest && (host == "127.0.0.1" || host == "localhost") {
		return true
	}
	if u.Scheme != "https" || (u.Port() != "" && u.Port() != "443") {
		return false
	}
	if host == "github.com" {
		return u.RawQuery == "" && ghDownloadRe.MatchString(u.Path)
	}
	if githubAssetHosts[host] {
		return strings.HasPrefix(u.Path, "/") && !strings.Contains(u.Path, "..") && !strings.Contains(u.Path, `\`) && len(raw) < 2048
	}
	return false
}

// ParseGNUChecksum parses a single ASCII LF GNU sha256sum line matching expectedName exactly.
func ParseGNUChecksum(raw []byte, expectedName string) (string, error) {
	if len(raw) == 0 || len(raw) > 256 {
		return "", NewUpgradeError("PACKAGE")
	}
	for _, b := range raw {
		if b > 0x7f || b == '\r' {
			return "", NewUpgradeError("PACKAGE")
		}
	}
	text := string(raw)
	if strings.Count(text, "\n") > 1 {
		return "", NewUpgradeError("PACKAGE")
	}
	line := strings.TrimSuffix(text, "\n")
	m := gnuChecksumRe.FindStringSubmatch(line)
	if m == nil || m[2] != expectedName {
		return "", NewUpgradeError("PACKAGE", "校验文件与发行包名称不一致")
	}
	return m[1], nil
}

func assetSuffix(target Target) string {
	switch target.Component {
	case "desktop":
		if target.Form == "exe" {
			return "Setup.exe"
		}
		if target.Form == "source" {
			return "Windows.zip"
		}
	case "web":
		if target.Form == "source" {
			return "Public.zip"
		}
	case "hub":
		if target.Form == "source" {
			return "Hub.zip"
		}
	}
	return ""
}

func isX64Arch(arch string) bool {
	a := strings.ToLower(arch)
	return a == "amd64" || a == "x64" || a == "x86_64"
}

func (m *Manager) sourceID(settings map[string]any) string {
	ch, _ := settings["channel"].(string)
	d, _ := core.Digest(map[string]any{
		"source":  m.source(),
		"channel": ch,
		"target":  m.cfg.Target,
	})
	return d
}

func (m *Manager) source() string {
	if m.cfg.Source != "" {
		return m.cfg.Source
	}
	return DefaultGitHubSource
}

func (m *Manager) httpClient() *http.Client {
	if m.cfg.HTTPClient != nil {
		return m.cfg.HTTPClient
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (m *Manager) apiBase() string {
	if m.cfg.GitHubAPIBase != "" {
		return strings.TrimRight(m.cfg.GitHubAPIBase, "/")
	}
	return "https://api.github.com"
}

func (m *Manager) allowLoopbackDownload() bool {
	return m.cfg.AllowLoopbackForTest
}

func (m *Manager) settingsMap() map[string]any {
	raw, _, _ := m.State.Get("settings")
	s, _ := raw.(map[string]any)
	if s == nil {
		s = map[string]any{}
	}
	ch, _ := s["channel"].(string)
	if ch != "stable" && ch != "preview" {
		ch = "stable"
		if v, err := ParseVersion(m.cfg.Target.Version); err == nil && len(v.Pre) > 0 {
			ch = "preview"
		}
	}
	autoCheck := true
	if v, ok := s["automatic_check"].(bool); ok {
		autoCheck = v
	} else if v, ok := s["auto_check"].(bool); ok {
		autoCheck = v
	}
	autoDL := false
	if v, ok := s["automatic_download"].(bool); ok {
		autoDL = v
	}
	return map[string]any{
		"channel":            ch,
		"automatic_check":    autoCheck,
		"automatic_download": autoDL,
	}
}

// CheckUpdates queries the configured GitHub Releases endpoint (or returns SOURCE_UNCONFIGURED).
func (m *Manager) CheckUpdates(ctx context.Context, automatic bool, now time.Time) (map[string]any, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	settings := m.settingsMap()
	srcID := m.sourceID(settings)
	beforeAny, _, _ := m.State.Get("check")
	before, _ := beforeAny.(map[string]any)
	if before == nil || before["source_id"] != srcID {
		before = map[string]any{}
	}
	if automatic {
		if auto, _ := settings["automatic_check"].(bool); !auto {
			return before, nil
		}
		if before["status"] == "check_failed" {
			if nr, ok := before["next_retry"].(string); ok && nr != "" {
				if t, err := time.Parse(time.RFC3339Nano, nr); err == nil && now.Before(t) {
					return before, nil
				}
			}
		} else if la, ok := before["last_attempt"].(string); ok && la != "" {
			if t, err := time.Parse(time.RFC3339Nano, la); err == nil && now.Before(t.Add(24*time.Hour)) {
				return before, nil
			}
		}
	}

	record := cloneMap(before)
	record["status"] = "checking"
	record["last_attempt"] = core.StampUTC(now)
	record["source_id"] = srcID
	record["release"] = nil
	_ = m.State.Put("check", record)

	fail := func(code string) (map[string]any, error) {
		record["status"] = "check_failed"
		record["error"] = code
		record["next_retry"] = core.StampUTC(now.Add(30 * time.Minute))
		_ = m.State.Put("check", record)
		return record, nil
	}

	repo := ParseRepository(m.source())
	if repo == "" {
		return fail("SOURCE_UNCONFIGURED")
	}
	ch, _ := settings["channel"].(string)
	selected, err := m.fetchLatestGitHub(ctx, repo, ch)
	if err != nil {
		var ue *UpgradeError
		if errors.As(err, &ue) {
			return fail(ue.Code)
		}
		return fail("NETWORK")
	}
	status := "download_unavailable"
	if selected != nil {
		curVer, _ := ParseVersion(m.cfg.Target.Version)
		relVer, _ := ParseVersion(selected["version"].(string))
		if relVer.Compare(curVer) > 0 {
			status = "download_available"
		} else {
			status = "download_current"
		}
	}
	record["status"] = status
	record["last_success"] = core.StampUTC(now)
	record["error"] = nil
	record["next_retry"] = nil
	record["release"] = selected
	if err := m.State.Put("check", record); err != nil {
		return nil, err
	}
	return record, nil
}

func (m *Manager) fetchLatestGitHub(ctx context.Context, repo, channel string) (map[string]any, error) {
	suffix := assetSuffix(m.cfg.Target)
	if suffix == "" || !isX64Arch(m.cfg.Target.Architecture) {
		return nil, nil
	}
	client := m.httpClient()
	var bestVer Version
	var bestItem map[string]any
	hasBest := false

	for page := 1; page <= 5; page++ {
		apiURL := fmt.Sprintf("%s/repos/%s/releases?per_page=100&page=%d", m.apiBase(), repo, page)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
		if err != nil {
			return nil, NewUpgradeError("NETWORK")
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "StockAI/"+m.cfg.Target.Version)
		req.Header.Set("X-GitHub-Api-Version", "2026-03-10")
		resp, err := client.Do(req)
		if err != nil {
			return nil, NewUpgradeError("NETWORK")
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden {
			return nil, NewUpgradeError("RATE_LIMITED")
		}
		if resp.StatusCode != http.StatusOK || readErr != nil {
			return nil, NewUpgradeError("NETWORK")
		}
		var entries []map[string]any
		if err := json.Unmarshal(body, &entries); err != nil || len(entries) > 100 {
			return nil, NewUpgradeError("GITHUB_METADATA")
		}
		for _, item := range entries {
			draft, okD := item["draft"].(bool)
			pre, okP := item["prerelease"].(bool)
			if !okD || !okP {
				return nil, NewUpgradeError("GITHUB_METADATA")
			}
			if draft {
				continue
			}
			tag, ok := item["tag_name"].(string)
			if !ok || tag == "" {
				return nil, NewUpgradeError("GITHUB_METADATA")
			}
			rawVer := strings.TrimPrefix(strings.TrimPrefix(tag, "v"), "V")
			ver, err := ParseVersion(rawVer)
			if err != nil {
				continue
			}
			relChannel := "stable"
			if pre || len(ver.Pre) > 0 {
				relChannel = "preview"
			}
			if relChannel != channel {
				continue
			}
			assetsAny, ok := item["assets"].([]any)
			if !ok {
				return nil, NewUpgradeError("GITHUB_METADATA")
			}
			wantName := fmt.Sprintf("StockAI-%s-%s", rawVer, suffix)
			var matchedSize int64
			for _, aAny := range assetsAny {
				a, ok := aAny.(map[string]any)
				if !ok {
					continue
				}
				name, _ := a["name"].(string)
				state, _ := a["state"].(string)
				sz, okSz := asStrictInt64(a["size"])
				if name == wantName && state == "uploaded" && okSz && sz > 0 {
					matchedSize = sz
					break
				}
			}
			if matchedSize <= 0 {
				continue
			}
			if !hasBest || ver.Compare(bestVer) > 0 {
				hasBest = true
				bestVer = ver
				bestItem = map[string]any{
					"component":          m.cfg.Target.Component,
					"version":            rawVer,
					"channel":            relChannel,
					"published":          item["published_at"],
					"release_url":        fmt.Sprintf("https://github.com/%s/releases/tag/%s", repo, url.PathEscape(tag)),
					"download_url":       GitHubAssetURL(repo, rawVer, wantName),
					"asset_name":         wantName,
					"size":               matchedSize,
					"signature_verified": false,
				}
			}
		}
		if len(entries) < 100 {
			return bestItem, nil
		}
	}
	return nil, NewUpgradeError("GITHUB_INCOMPLETE", "发行记录分页尚未读取完整，未判断为最新")
}

// PrepareLocal binds the discovered GitHub desktop release to its published .sha256 checksum.
func (m *Manager) PrepareLocal(ctx context.Context, now time.Time) (map[string]any, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	l, err := m.lock()
	if err != nil {
		return nil, NewUpgradeError("BUSY")
	}
	defer func() { _ = l.Release() }()

	if cur, err := m.Current(); err != nil {
		return nil, err
	} else if cur != nil {
		if st, _ := cur["status"].(string); !TerminalStatuses[st] {
			return cur, nil
		}
	}
	if m.cfg.Target.Component != "desktop" || m.cfg.Target.Form != "exe" || !isX64Arch(m.cfg.Target.Architecture) {
		return nil, NewUpgradeError("TARGET", "只有本机桌面程序可以从 GitHub 下载安装")
	}
	repo := ParseRepository(m.source())
	if repo == "" {
		return nil, NewUpgradeError("TARGET")
	}
	checkAny, _, _ := m.State.Get("check")
	check, _ := checkAny.(map[string]any)
	found, _ := check["release"].(map[string]any)
	sigVer, hasSig := found["signature_verified"].(bool)
	if check["status"] != "download_available" || !hasSig || sigVer {
		return nil, NewUpgradeError("UNTRUSTED", "当前没有可安装的 GitHub 发行包")
	}
	settings := m.settingsMap()
	verStr, _ := found["version"].(string)
	assetName, _ := found["asset_name"].(string)
	size, okSz := asStrictInt64(found["size"])
	if found["component"] != "desktop" || found["channel"] != settings["channel"] || verStr == "" || assetName != fmt.Sprintf("StockAI-%s-Setup.exe", verStr) || !okSz || size <= 0 || size > maxPackageBytes {
		return nil, NewUpgradeError("TARGET")
	}
	curVer, _ := ParseVersion(m.cfg.Target.Version)
	newVer, err := ParseVersion(verStr)
	if err != nil {
		return nil, NewUpgradeError("TARGET")
	}
	if newVer.Compare(curVer) <= 0 {
		return nil, NewUpgradeError("DOWNGRADE")
	}
	expectedURL := GitHubAssetURL(repo, verStr, assetName)
	if found["download_url"] != expectedURL {
		return nil, NewUpgradeError("TARGET")
	}
	shaURL := GitHubAssetURL(repo, verStr, assetName+".sha256")
	if m.cfg.GitHubDownloadBase != "" {
		shaURL = fmt.Sprintf("%s/v%s/%s.sha256", strings.TrimRight(m.cfg.GitHubDownloadBase, "/"), url.PathEscape(verStr), url.PathEscape(assetName))
	}
	shaRaw, err := m.fetchSmallBytes(ctx, shaURL, 256)
	if err != nil {
		return nil, err
	}
	checksum, err := ParseGNUChecksum(shaRaw, assetName)
	if err != nil {
		return nil, err
	}
	caps := map[string]any{}
	for k, v := range m.cfg.Target.Capabilities {
		caps[k] = v
	}
	release := map[string]any{
		"component":    "desktop",
		"version":      verStr,
		"channel":      found["channel"],
		"platform":     "windows",
		"architecture": "x64",
		"form":         "exe",
		"asset_name":   assetName,
		"provides":     caps,
		"package": map[string]any{
			"size":   size,
			"sha256": checksum,
			"url":    expectedURL,
		},
	}
	relHash, err := core.Digest(release)
	if err != nil {
		return nil, err
	}
	wsAbs, _ := filepath.Abs(m.cfg.WorkspaceDir)
	ctrlAbs, _ := filepath.Abs(m.cfg.ControlDir)
	ident := strings.ReplaceAll(uuid.NewString(), "-", "")
	nowISO := core.StampUTC(now)
	tx := map[string]any{
		"id":             ident,
		"component":      m.cfg.Target.Component,
		"from_version":   m.cfg.Target.Version,
		"target_version": verStr,
		"release":        release,
		"release_hash":   relHash,
		"trust":          "github-sha256",
		"checksum":       checksum,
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
	if err := m.State.Put("active", ident); err != nil {
		return nil, err
	}
	if err := m.State.Put("transaction:"+ident, tx); err != nil {
		return nil, err
	}
	return tx, nil
}

// BindGitHub re-validates a github-sha256 transaction against strict repository URL and checksum invariants.
func (m *Manager) BindGitHub(tx map[string]any) error {
	repo := ParseRepository(m.source())
	rel, _ := tx["release"].(map[string]any)
	pkg, _ := rel["package"].(map[string]any)
	verStr, _ := rel["version"].(string)
	assetName, _ := rel["asset_name"].(string)
	if m.cfg.Target.Component != "desktop" || m.cfg.Target.Form != "exe" || repo == "" {
		return NewUpgradeError("TARGET")
	}
	if tx["trust"] != "github-sha256" || rel["component"] != "desktop" || rel["form"] != "exe" {
		return NewUpgradeError("UNTRUSTED")
	}
	if verStr == "" || assetName != fmt.Sprintf("StockAI-%s-Setup.exe", verStr) {
		return NewUpgradeError("TARGET")
	}
	curVer, _ := ParseVersion(m.cfg.Target.Version)
	newVer, err := ParseVersion(verStr)
	if err != nil {
		return NewUpgradeError("TARGET")
	}
	if newVer.Compare(curVer) <= 0 {
		return NewUpgradeError("DOWNGRADE")
	}
	sha, _ := pkg["sha256"].(string)
	if pkg["url"] != GitHubAssetURL(repo, verStr, assetName) || sha != tx["checksum"] || !hex64Re.MatchString(sha) {
		return NewUpgradeError("PACKAGE")
	}
	size, okSz := asStrictInt64(pkg["size"])
	if !okSz || size <= 0 || size > maxPackageBytes {
		return NewUpgradeError("PACKAGE")
	}
	return nil
}

// RequestCancelDownload cancels an active streaming download or pauses a stuck downloading state.
func (m *Manager) RequestCancelDownload(ident string) map[string]any {
	downloadMu.Lock()
	cancel := downloadCancel[ident]
	downloadMu.Unlock()
	if cancel != nil {
		cancel()
	}
	_ = m.State.Put("cancel:"+ident, true)
	txAny, ok, _ := m.State.Get("transaction:" + ident)
	if ok {
		tx, _ := txAny.(map[string]any)
		if tx["status"] == "downloading" && cancel == nil {
			updated, _ := m.updateTx(tx, "download_paused", map[string]any{
				"error":      "CANCELLED",
				"next_retry": core.StampUTC(time.Now().UTC().Add(30 * time.Minute)),
			})
			return updated
		}
	}
	return nil
}

// DownloadPackage streams and SHA-256 verifies a planned upgrade package while reporting progress.
func (m *Manager) DownloadPackage(ctx context.Context, ident string) (map[string]any, error) {
	dlCtx, cancel := context.WithCancel(ctx)
	downloadMu.Lock()
	downloadCancel[ident] = cancel
	downloadMu.Unlock()
	defer func() {
		downloadMu.Lock()
		delete(downloadCancel, ident)
		downloadMu.Unlock()
		cancel()
	}()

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
	if st != "planned" && st != "downloading" && st != "download_paused" && st != "download_failed" {
		return nil, NewUpgradeError("BUSY")
	}
	if tx["trust"] == "github-sha256" {
		if err := m.BindGitHub(tx); err != nil {
			return nil, err
		}
	}
	rel := tx["release"].(map[string]any)
	pkg := rel["package"].(map[string]any)
	expectedSize, _ := asStrictInt64(pkg["size"])
	expectedSHA, _ := pkg["sha256"].(string)
	dlURL, _ := pkg["url"].(string)
	if m.cfg.GitHubDownloadBase != "" && tx["trust"] == "github-sha256" {
		verStr, _ := rel["version"].(string)
		assetName, _ := rel["asset_name"].(string)
		dlURL = fmt.Sprintf("%s/v%s/%s", strings.TrimRight(m.cfg.GitHubDownloadBase, "/"), url.PathEscape(verStr), url.PathEscape(assetName))
	}
	if !IsAllowedGitHubAssetURL(dlURL, m.allowLoopbackDownload()) {
		return nil, NewUpgradeError("PACKAGE", "下载地址不在受信任的 GitHub 发行域名内")
	}

	_ = m.State.Put("cancel:"+ident, false)
	tx, err = m.updateTx(tx, "downloading", map[string]any{
		"downloaded": int64(0),
		"total":      expectedSize,
		"error":      nil,
		"next_retry": nil,
	})
	if err != nil {
		return nil, err
	}

	failDL := func(code, msg string) (map[string]any, error) {
		nextSt := "download_failed"
		if code == "CANCELLED" {
			nextSt = "download_paused"
		}
		_, _ = m.updateTx(tx, nextSt, map[string]any{
			"error":      code,
			"next_retry": core.StampUTC(time.Now().UTC().Add(30 * time.Minute)),
		})
		return nil, NewUpgradeError(code, msg)
	}

	baseClient := m.httpClient()
	client := &http.Client{
		Transport: baseClient.Transport,
		Timeout:   15 * time.Minute,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 6 {
				return errors.New("too many redirects")
			}
			if !IsAllowedGitHubAssetURL(req.URL.String(), m.allowLoopbackDownload()) {
				return NewUpgradeError("PACKAGE", "下载跳转目标不在受信任域名内")
			}
			return nil
		},
	}

	req, err := http.NewRequestWithContext(dlCtx, http.MethodGet, dlURL, nil)
	if err != nil {
		return failDL("NETWORK", "下载请求构造失败")
	}
	req.Header.Set("User-Agent", "StockAI/"+m.cfg.Target.Version)
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(dlCtx.Err(), context.Canceled) {
			return failDL("CANCELLED", "下载已暂停")
		}
		return failDL("NETWORK", "下载未完成，当前程序未改变")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return failDL("NETWORK", "发行包下载返回异常状态")
	}

	targetPath := m.PackagePath(ident)
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o700); err != nil {
		return failDL("NETWORK", "无法创建下载暂存目录")
	}
	tmpPath := targetPath + ".part"
	out, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return failDL("NETWORK", "无法写入下载暂存文件")
	}
	h := sha256.New()
	buf := make([]byte, 256*1024)
	var written int64
	lastReport := time.Now()
	for {
		if dlCtx.Err() != nil {
			_ = out.Close()
			_ = os.Remove(tmpPath)
			return failDL("CANCELLED", "下载已暂停")
		}
		n, rErr := resp.Body.Read(buf)
		if n > 0 {
			written += int64(n)
			if written > expectedSize {
				_ = out.Close()
				_ = os.Remove(tmpPath)
				return failDL("PACKAGE", "下载体积超过发行清单声明")
			}
			if _, wErr := out.Write(buf[:n]); wErr != nil {
				_ = out.Close()
				_ = os.Remove(tmpPath)
				return failDL("NETWORK", "写入安装包失败")
			}
			_, _ = h.Write(buf[:n])
			if time.Since(lastReport) >= 500*time.Millisecond {
				tx, _ = m.updateTx(tx, "downloading", map[string]any{"downloaded": written, "total": expectedSize})
				lastReport = time.Now()
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				break
			}
			_ = out.Close()
			_ = os.Remove(tmpPath)
			if errors.Is(dlCtx.Err(), context.Canceled) {
				return failDL("CANCELLED", "下载已暂停")
			}
			return failDL("NETWORK", "下载连接中断，当前程序未改变")
		}
	}
	_ = out.Sync()
	_ = out.Close()
	gotSHA := hex.EncodeToString(h.Sum(nil))
	if written != expectedSize || gotSHA != expectedSHA {
		_ = os.Remove(tmpPath)
		return failDL("PACKAGE", "安装包大小或 SHA-256 校验未通过")
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		_ = os.Remove(tmpPath)
		return failDL("NETWORK", "保存已校验安装包失败")
	}
	return m.updateTx(tx, "verified", map[string]any{"downloaded": written, "total": expectedSize})
}

func (m *Manager) fetchSmallBytes(ctx context.Context, rawURL string, maxBytes int64) ([]byte, error) {
	if !IsAllowedGitHubAssetURL(rawURL, m.allowLoopbackDownload()) {
		return nil, NewUpgradeError("PACKAGE")
	}
	baseClient := m.httpClient()
	client := &http.Client{
		Transport: baseClient.Transport,
		Timeout:   20 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 6 || !IsAllowedGitHubAssetURL(req.URL.String(), m.allowLoopbackDownload()) {
				return NewUpgradeError("PACKAGE")
			}
			return nil
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, NewUpgradeError("NETWORK")
	}
	req.Header.Set("User-Agent", "StockAI/"+m.cfg.Target.Version)
	resp, err := client.Do(req)
	if err != nil {
		return nil, NewUpgradeError("NETWORK")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, NewUpgradeError("NETWORK")
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil || int64(len(raw)) > maxBytes {
		return nil, NewUpgradeError("PACKAGE")
	}
	return raw, nil
}

// CleanupCache removes expired (>30 days) upgrade downloads, installations, and checkpoints
// not belonging to the active transaction.
func (m *Manager) CleanupCache(execute bool, now time.Time) (map[string]any, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	activeID, _, _ := m.State.Get("active")
	activeStr, _ := activeID.(string)
	cutoff := now.Add(-30 * 24 * time.Hour)

	var removed []string
	var freedBytes int64
	scanDir := func(sub string) {
		dir := filepath.Join(m.cfg.Folder, sub)
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			name := e.Name()
			txID := strings.TrimSuffix(name, ".age")
			if activeStr != "" && txID == activeStr {
				continue
			}
			info, err := e.Info()
			if err != nil || info.ModTime().After(cutoff) {
				continue
			}
			full := filepath.Join(dir, name)
			var size int64
			if e.IsDir() {
				_ = filepath.Walk(full, func(_ string, fi os.FileInfo, wErr error) error {
					if wErr == nil && fi != nil && !fi.IsDir() {
						size += fi.Size()
					}
					return nil
				})
			} else {
				size = info.Size()
			}
			removed = append(removed, sub+"/"+name)
			freedBytes += size
			if execute {
				_ = os.RemoveAll(full)
			}
		}
	}
	scanDir("downloads")
	scanDir("installations")
	scanDir("checkpoints")
	if removed == nil {
		removed = []string{}
	}
	status := "preview"
	if execute {
		status = "completed"
	}
	res := map[string]any{
		"status":         status,
		"checked_at":     core.StampUTC(now),
		"retention_days": 30,
		"files":          removed,
		"bytes":          freedBytes,
		"cleaned":        execute,
	}
	if execute {
		_ = m.State.Put("cache-cleanup", res)
	}
	return res, nil
}

// MarkTransactionSucceeded finalizes a desktop upgrade transaction after helper verification.
func (m *Manager) MarkTransactionSucceeded(ident, actualVersion string) (map[string]any, error) {
	txAny, ok, err := m.State.Get("transaction:" + ident)
	if err != nil || !ok {
		return nil, NewUpgradeError("BUSY")
	}
	tx := txAny.(map[string]any)
	next, err := m.updateTx(tx, "succeeded", map[string]any{
		"writes_opened":  true,
		"actual_version": actualVersion,
	})
	if err != nil {
		return nil, err
	}
	_ = m.recordHistory(next)
	_ = m.SetMaintenance(false)
	return next, nil
}

// MarkTransactionFailed marks a pre-cutover upgrade transaction as failed and clears maintenance.
func (m *Manager) MarkTransactionFailed(ident, code string) {
	txAny, ok, err := m.State.Get("transaction:" + ident)
	if err != nil || !ok {
		return
	}
	tx := txAny.(map[string]any)
	next, _ := m.updateTx(tx, "failed", map[string]any{"error": code, "actual_version": m.cfg.Target.Version})
	if next != nil {
		_ = m.recordHistory(next)
	}
	_ = m.SetMaintenance(false)
}

func cloneMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func asStrictInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case int32:
		return int64(x), true
	case uint64:
		return int64(x), true
	case float64:
		if float64(int64(x)) == x {
			return int64(x), true
		}
		return 0, false
	case json.Number:
		n, err := x.Int64()
		return n, err == nil
	default:
		return 0, false
	}
}
