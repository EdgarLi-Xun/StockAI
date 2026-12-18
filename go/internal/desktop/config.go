package desktop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"filippo.io/age"
	"github.com/EdgarLi-Xun/StockAI/go/internal/ai"
	"github.com/EdgarLi-Xun/StockAI/go/internal/cloud"
	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
)

const DefaultOllamaURL = "http://127.0.0.1:11434"

// WorkspacePath resolves the persistent StockAI desktop workspace directory,
// matching desktop/host.py workspace_path(): %LOCALAPPDATA%\StockAI\workspace.
func WorkspacePath(explicit string) (string, error) {
	if strings.TrimSpace(explicit) != "" {
		return filepath.Abs(explicit)
	}
	if localAppData := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); localAppData != "" {
		return filepath.Join(localAppData, "StockAI", "workspace"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "windows" {
		return filepath.Join(home, "AppData", "Local", "StockAI", "workspace"), nil
	}
	return filepath.Join(home, ".local", "share", "StockAI", "workspace"), nil
}

// InstanceID computes the 24-hex deterministic desktop instance ID from the normalized workspace path,
// matching desktop/host.py instance_id().
func InstanceID(home string) string {
	abs, err := filepath.Abs(home)
	if err != nil {
		abs = home
	}
	norm := filepath.Clean(abs)
	if runtime.GOOS == "windows" {
		norm = strings.ToLower(norm)
	}
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:])[:24]
}

// ChoosePort picks the first bindable port starting from preferred (up to +29), matching desktop/host.py.
func ChoosePort(preferred int) (int, error) {
	if preferred < 1024 || preferred > 65505 {
		preferred = 8765
	}
	limit := preferred + 30
	if limit > 65536 {
		limit = 65536
	}
	for port := preferred; port < limit; port++ {
		ln, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			continue
		}
		_ = ln.Close()
		return port, nil
	}
	return 0, errors.New("本机服务端口均被占用，请关闭不使用的 StockAI 实例后重试")
}

// LocalOrigins returns concrete trusted origins for the local desktop HTTP server (never wildcards).
func LocalOrigins(port int, lanEnabled bool) []string {
	if !lanEnabled {
		return []string{fmt.Sprintf("http://localhost:%d", port)}
	}
	privateNets := []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
	}
	addrSet := map[string]bool{"127.0.0.1": true}
	if ifaces, err := net.InterfaceAddrs(); err == nil {
		for _, ifa := range ifaces {
			ipNet, ok := ifa.(*net.IPNet)
			if !ok {
				continue
			}
			v4 := ipNet.IP.To4()
			if v4 == nil {
				continue
			}
			addr, ok := netip.AddrFromSlice(v4)
			if !ok {
				continue
			}
			for _, pn := range privateNets {
				if pn.Contains(addr) {
					addrSet[addr.String()] = true
					break
				}
			}
		}
	}
	ips := make([]string, 0, len(addrSet))
	for ip := range addrSet {
		ips = append(ips, ip)
	}
	sort.Strings(ips)
	origins := make([]string, 0, len(ips)+1)
	origins = append(origins, fmt.Sprintf("http://localhost:%d", port))
	for _, ip := range ips {
		origins = append(origins, fmt.Sprintf("http://%s:%d", ip, port))
	}
	return origins
}

// ReadLAN reads desktop-lan.json from controlDir.
func ReadLAN(controlDir string) []string {
	raw, err := os.ReadFile(filepath.Join(controlDir, "desktop-lan.json"))
	if err != nil {
		return nil
	}
	var vals []string
	if err := json.Unmarshal(raw, &vals); err != nil || len(vals) == 0 {
		return nil
	}
	validated, err := cloud.ValidateLANNetworks(vals)
	if err != nil {
		return nil
	}
	return validated
}

// ReadOllamaURL reads desktop-ollama.json (or .txt) from controlDir, falling back to DefaultOllamaURL.
func ReadOllamaURL(controlDir string) string {
	if raw, err := os.ReadFile(filepath.Join(controlDir, "desktop-ollama.json")); err == nil {
		var m map[string]any
		if json.Unmarshal(raw, &m) == nil {
			if u, ok := m["url"].(string); ok {
				if cleaned, err := ai.ValidateLocalOllamaAddress(u); err == nil {
					return cleaned
				}
			}
		}
		var s string
		if json.Unmarshal(raw, &s) == nil {
			if cleaned, err := ai.ValidateLocalOllamaAddress(s); err == nil {
				return cleaned
			}
		}
	}
	if raw, err := os.ReadFile(filepath.Join(controlDir, "desktop-ollama.txt")); err == nil {
		if cleaned, err := ai.ValidateLocalOllamaAddress(strings.TrimSpace(string(raw))); err == nil {
			return cleaned
		}
	}
	return DefaultOllamaURL
}

// EnsureBackupIdentity ensures secrets/backup-identity.txt exists using native Go age X25519 keygen,
// and returns the age1... public recipient string.
func EnsureBackupIdentity(home string) (string, error) {
	idPath := filepath.Join(home, "secrets", "backup-identity.txt")
	if raw, err := os.ReadFile(idPath); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(line, "# public key:") {
				rec := strings.TrimSpace(strings.TrimPrefix(line, "# public key:"))
				if strings.HasPrefix(rec, "age1") {
					return rec, nil
				}
			}
		}
		// Fallback: parse identity line directly.
		ids, err := age.ParseIdentities(strings.NewReader(string(raw)))
		if err == nil && len(ids) > 0 {
			if xid, ok := ids[0].(*age.X25519Identity); ok {
				return xid.Recipient().String(), nil
			}
		}
	}
	id, err := age.GenerateX25519Identity()
	if err != nil {
		return "", err
	}
	rec := id.Recipient().String()
	content := fmt.Sprintf("# created: %s\n# public key: %s\n%s\n", time.Now().UTC().Format(time.RFC3339), rec, id.String())
	if err := core.AtomicPrivate(idPath, []byte(content)); err != nil {
		return "", err
	}
	return rec, nil
}

// BootstrapDesktopWorkspace initializes keys.json, backup-identity.txt, authority.sqlite3, and stockai.sqlite3
// on first launch of a fresh desktop workspace, then returns a ready cloud.Config.
func BootstrapDesktopWorkspace(ctx context.Context, home string, port int, background bool, staticDir, knowledgeFile, releaseRoot string) (cloud.Config, error) {
	if err := os.MkdirAll(home, 0o700); err != nil {
		return cloud.Config{}, err
	}
	dataDir := filepath.Join(home, "data")
	controlDir := filepath.Join(home, "control")
	keyFile := filepath.Join(home, "secrets", "keys.json")

	recipient, err := EnsureBackupIdentity(home)
	if err != nil {
		return cloud.Config{}, err
	}
	var keys *core.Keyring
	if _, err := os.Stat(keyFile); errors.Is(err, os.ErrNotExist) {
		keys, err = core.CreateKeyring(keyFile)
	} else {
		keys, err = core.LoadKeyring(keyFile)
	}
	if err != nil {
		return cloud.Config{}, err
	}

	lanNets := ReadLAN(controlDir)
	cfg := cloud.Config{
		DataDir:            dataDir,
		ErasuresDir:        controlDir,
		KeyFile:            keyFile,
		AgeRecipient:       recipient,
		PublicURL:          fmt.Sprintf("http://127.0.0.1:%d", port),
		DevMode:            true,
		DesktopMode:        true,
		DesktopInstance:    InstanceID(home),
		DesktopOrigins:     LocalOrigins(port, len(lanNets) > 0),
		DesktopLANNetworks: lanNets,
		Background:         background,
		OllamaURL:          ReadOllamaURL(controlDir),
		OllamaEnabled:      true,
		ModelTimeoutSec:    180,
		BackupHour:         2,
		StaticDir:          staticDir,
		KnowledgeFile:      knowledgeFile,
		ReleaseRootFile:    releaseRoot,
		CollectorMode:      "auto",
	}

	// Only run first-time DB/authority bootstrap when files are absent; StartRuntime handles normal boot.
	_, dbErr := os.Stat(cfg.DBPath())
	_, authErr := os.Stat(filepath.Join(controlDir, "authority.sqlite3"))
	if errors.Is(dbErr, os.ErrNotExist) || errors.Is(authErr, os.ErrNotExist) {
		store, err := cloud.OpenStore(ctx, cfg)
		if err != nil {
			return cloud.Config{}, err
		}
		if err := store.Initialize(ctx); err != nil {
			_ = store.Close()
			return cloud.Config{}, err
		}
		journal := cloud.NewErasureJournal(store, keys)
		if _, err := os.Stat(journal.Path); errors.Is(err, os.ErrNotExist) {
			if err := journal.Create(); err != nil {
				_ = store.Close()
				return cloud.Config{}, err
			}
		}
		_ = store.Close()
	}
	return cfg, nil
}

// RemoteOrigin validates an HTTPS remote site root URL matching desktop/remote.py origin().
func RemoteOrigin(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", errors.New("远程站点需填写 HTTPS 根地址，例如 https://stockai.example.com")
	}
	host := strings.ToLower(u.Hostname())
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	port := u.Port()
	if port != "" && port != "443" {
		return "https://" + host + ":" + port, nil
	}
	return "https://" + host, nil
}

// RemoteProfileID returns the deterministic 32-hex remote profile ID matching desktop/remote.py profile_id().
func RemoteProfileID(rawURL, account string) (string, error) {
	orig, err := RemoteOrigin(rawURL)
	if err != nil {
		return "", err
	}
	key := orig + "\n" + strings.ToLower(strings.TrimSpace(account))
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])[:32], nil
}

// DesktopModeConfig persists local vs remote launch preference in <home>/desktop-mode.json.
type DesktopModeConfig struct {
	Mode    string `json:"mode"`
	URL     string `json:"url,omitempty"`
	Account string `json:"account,omitempty"`
}

// ReadDesktopMode reads <home>/desktop-mode.json (defaults to local mode).
func ReadDesktopMode(home string) DesktopModeConfig {
	raw, err := os.ReadFile(filepath.Join(home, "desktop-mode.json"))
	if err != nil {
		return DesktopModeConfig{Mode: "local"}
	}
	var cfg DesktopModeConfig
	if json.Unmarshal(raw, &cfg) != nil || (cfg.Mode != "local" && cfg.Mode != "remote") {
		return DesktopModeConfig{Mode: "local"}
	}
	return cfg
}

// SaveDesktopMode writes <home>/desktop-mode.json atomically.
func SaveDesktopMode(home string, cfg DesktopModeConfig) error {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return core.AtomicPrivate(filepath.Join(home, "desktop-mode.json"), raw)
}

// HealthCheck probes http://127.0.0.1:<port>/api/health with a short timeout.
func HealthCheck(port int) map[string]any {
	c := &http.Client{
		Timeout:   500 * time.Millisecond,
		Transport: &http.Transport{Proxy: nil},
	}
	resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/api/health", port))
	if err != nil {
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	if json.NewDecoder(resp.Body).Decode(&out) != nil {
		return nil
	}
	return out
}
