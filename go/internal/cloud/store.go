package cloud

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/EdgarLi-Xun/StockAI/go/internal/db"
)

// Version is the canonical StockAI Cloud / Desktop release version.
const Version = "4.1.2"

// StrategyVersion matches backend/config.py STRATEGY_VERSION.
const StrategyVersion = "stockai-ma-rsi-vol/1.0"

// Config configures a StockAI Cloud / Desktop workspace matching backend/cloud/config.py.
type Config struct {
	DataDir            string
	ErasuresDir        string
	KeyFile            string
	AgeRecipient       string
	PublicURL          string
	SMTPHost           string
	SMTPPort           int
	SMTPUser           string
	SMTPPassword       string
	SMTPFrom           string
	SMTPStartTLS       bool
	OllamaURL          string
	OllamaEnabled      bool
	Background         bool
	ModelTimeoutSec    int
	BackupHour         int
	DevMode            bool
	DesktopMode        bool
	DesktopInstance    string
	DesktopOrigins     []string
	DesktopLANNetworks []string
	StaticDir          string
	StaticFS           fs.FS
	ReleaseRootFile    string
	KnowledgeFile      string
	KnowledgeBytes     []byte
	CollectorMode      string
	PythonBin          string
}

// ConfigFromEnv loads cloud configuration from STOCKAI_* environment variables.
func ConfigFromEnv(rootDir string) Config {
	envOr := func(key, fallback string) string {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
		return fallback
	}
	port := 465
	if raw := strings.TrimSpace(os.Getenv("STOCKAI_CLOUD_SMTP_PORT")); raw != "" {
		var p int
		if _, err := fmt.Sscanf(raw, "%d", &p); err == nil && p > 0 {
			port = p
		}
	}
	timeout := 180
	if raw := strings.TrimSpace(os.Getenv("STOCKAI_CLOUD_MODEL_TIMEOUT")); raw != "" {
		var t int
		if _, err := fmt.Sscanf(raw, "%d", &t); err == nil && t >= 10 && t <= 600 {
			timeout = t
		}
	}
	return Config{
		DataDir:         envOr("STOCKAI_CLOUD_DATA_DIR", filepath.Join(rootDir, "cloud-data")),
		ErasuresDir:     envOr("STOCKAI_ERASURE_DIR", filepath.Join(rootDir, "cloud-erasures")),
		KeyFile:         envOr("STOCKAI_MASTER_KEY_FILE", filepath.Join(rootDir, "cloud-secrets", "keys.json")),
		PublicURL:       strings.TrimRight(envOr("STOCKAI_PUBLIC_URL", "https://stockai.example.com"), "/"),
		DevMode:         os.Getenv("STOCKAI_CLOUD_DEV") == "1",
		AgeRecipient:    strings.TrimSpace(os.Getenv("STOCKAI_BACKUP_RECIPIENT")),
		SMTPHost:        strings.TrimSpace(os.Getenv("STOCKAI_CLOUD_SMTP_HOST")),
		SMTPPort:        port,
		SMTPUser:        strings.TrimSpace(os.Getenv("STOCKAI_CLOUD_SMTP_USER")),
		SMTPPassword:    os.Getenv("STOCKAI_CLOUD_SMTP_PASSWORD"),
		SMTPFrom:        strings.TrimSpace(os.Getenv("STOCKAI_CLOUD_SMTP_FROM")),
		SMTPStartTLS:    os.Getenv("STOCKAI_CLOUD_SMTP_STARTTLS") == "1",
		OllamaURL:       strings.TrimRight(envOr("STOCKAI_CLOUD_OLLAMA_URL", "http://127.0.0.1:11434"), "/"),
		OllamaEnabled:   os.Getenv("STOCKAI_CLOUD_OLLAMA_ENABLED") == "1",
		Background:      os.Getenv("STOCKAI_CLOUD_NO_BACKGROUND") != "1",
		ModelTimeoutSec: timeout,
		BackupHour:      2,
		StaticDir:       envOr("STOCKAI_PUBLIC_STATIC_DIR", filepath.Join(rootDir, "frontend", "dist-public")),
		ReleaseRootFile: envOr("STOCKAI_RELEASE_ROOT", filepath.Join(rootDir, "config", "release-root.json")),
		KnowledgeFile:   envOr("STOCKAI_KNOWLEDGE_FILE", filepath.Join(rootDir, "config", "assistant-knowledge.json")),
		CollectorMode:   envOr("STOCKAI_COLLECTOR_MODE", "auto"),
		PythonBin:       os.Getenv("STOCKAI_PYTHON_BIN"),
	}
}

// SessionCookieName returns the session cookie name matching backend/cloud/config.py.
func (c Config) SessionCookieName() string {
	if c.DesktopMode {
		inst := c.DesktopInstance
		if len(inst) > 12 {
			inst = inst[:12]
		}
		return "stockai_desktop_" + inst + "_session"
	}
	if c.DevMode {
		return "stockai_dev_session"
	}
	return "__Host-stockai_session"
}

// CSRFCookieName returns the CSRF cookie name matching backend/cloud/config.py.
func (c Config) CSRFCookieName() string {
	if c.DesktopMode {
		inst := c.DesktopInstance
		if len(inst) > 12 {
			inst = inst[:12]
		}
		return "stockai_desktop_" + inst + "_csrf"
	}
	if c.DevMode {
		return "stockai_dev_csrf"
	}
	return "__Host-stockai_csrf"
}

// Validate checks URL, path isolation, timeout, and LAN subnet rules matching backend/cloud/config.py.
func (c Config) Validate() error {
	pub := strings.TrimRight(c.PublicURL, "/")
	if pub == "" {
		return errors.New("公开站点 URL 必须为固定站点根地址")
	}
	u, err := url.Parse(pub)
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") || u.Hostname() == "" {
		return errors.New("公开站点 URL 必须为固定站点根地址")
	}
	host := strings.ToLower(u.Hostname())
	if u.Scheme != "https" && !(c.DevMode && u.Scheme == "http" && (host == "127.0.0.1" || host == "localhost" || host == "testserver")) {
		return errors.New("公网入口必须使用 HTTPS；仅显式开发模式允许本机 HTTP")
	}
	if c.DesktopMode {
		if !c.DevMode || u.Scheme != "http" || host != "127.0.0.1" || c.DesktopInstance == "" || !isASCIIAlnum(c.DesktopInstance) {
			return errors.New("桌面服务必须使用明确的本机主入口和独立实例")
		}
	}
	if len(c.DesktopLANNetworks) > 0 {
		if !c.DesktopMode {
			return errors.New("附加本机访问地址仅适用于桌面服务")
		}
		if _, err := ValidateLANNetworks(c.DesktopLANNetworks); err != nil {
			return err
		}
	}
	dataAbs, _ := filepath.Abs(c.DataDir)
	erasureAbs, _ := filepath.Abs(c.ErasuresDir)
	keyAbs, _ := filepath.Abs(c.KeyFile)
	if erasureAbs == dataAbs || isWithinDir(dataAbs, erasureAbs) || isWithinDir(dataAbs, keyAbs) {
		return errors.New("注销记录与凭据主密钥必须保存在研究数据目录之外")
	}
	if c.ModelTimeoutSec > 0 && (c.ModelTimeoutSec < 10 || c.ModelTimeoutSec > 600) {
		return errors.New("模型超时须为10至600秒")
	}
	return nil
}

// ValidateLANNetworks checks 1..16 private RFC1918 IPv4 CIDR prefixes.
func ValidateLANNetworks(values []string) ([]string, error) {
	if len(values) < 1 || len(values) > 16 {
		return nil, errors.New("请填写 1 至 16 个私有 IPv4 网段")
	}
	privateNets := []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
	}
	seen := map[string]struct{}{}
	out := make([]string, 0, len(values))
	for _, raw := range values {
		pfx, err := netip.ParsePrefix(strings.TrimSpace(raw))
		if err != nil || !pfx.Addr().Is4() {
			return nil, errors.New("请使用完整的 IPv4 网段，例如 192.168.1.0/24")
		}
		pfx = pfx.Masked()
		okPriv := false
		for _, pn := range privateNets {
			if pn.Contains(pfx.Addr()) && pfx.Bits() >= pn.Bits() {
				okPriv = true
				break
			}
		}
		if !okPriv {
			return nil, errors.New("局域网只允许私有 IPv4 网段")
		}
		s := pfx.String()
		if _, dup := seen[s]; !dup {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out, nil
}

func isASCIIAlnum(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return false
		}
	}
	return true
}

// Store wraps the SQLite pool and workspace-level locks for Cloud / Desktop mode.
type Store struct {
	Cfg       Config
	Pool      *db.Pool
	SiteID    string
	PublishMu sync.Mutex

	cfgMu              sync.RWMutex
	readinessCacheMu   sync.Mutex
	readinessCache     map[string]map[string]any
	readinessWriteMu   sync.Mutex
	upgradeClientsMu   sync.Mutex
	upgradeClients     map[string]clientDirtyState
	activeCancelsMu    sync.Mutex
	activeCancels      map[string]context.CancelFunc
	researchControlRef *ResearchControl
}

type clientDirtyState struct {
	Dirty   bool
	Expires int64
}

// DBPath returns the canonical path to stockai.sqlite3 inside Cfg.DataDir.
func (c Config) DBPath() string {
	return filepath.Join(c.DataDir, "stockai.sqlite3")
}

// OpenStore opens the SQLite pool for cfg and loads site_id if cloud_meta is already initialized.
func OpenStore(ctx context.Context, cfg Config) (*Store, error) {
	if cfg.OllamaURL == "" {
		cfg.OllamaURL = "http://127.0.0.1:11434"
	}
	if cfg.ModelTimeoutSec == 0 {
		cfg.ModelTimeoutSec = 180
	}
	if cfg.SMTPPort == 0 {
		cfg.SMTPPort = 465
	}
	opts := db.DefaultCloudPoolOptions()
	opts.DevMode = cfg.DevMode
	pool, err := db.OpenPool(cfg.DBPath(), opts)
	if err != nil {
		return nil, err
	}
	s := &Store{
		Cfg:            cfg,
		Pool:           pool,
		readinessCache: map[string]map[string]any{},
		upgradeClients: map[string]clientDirtyState{},
		activeCancels:  map[string]context.CancelFunc{},
	}
	_ = s.loadSiteID(ctx)
	return s, nil
}

// Initialize creates or upgrades the full cloud/desktop/research/sync schema and ensures SiteID is loaded.
func (s *Store) Initialize(ctx context.Context) error {
	if err := s.Pool.InitCloud(ctx); err != nil {
		return err
	}
	return s.loadSiteID(ctx)
}

func (s *Store) loadSiteID(ctx context.Context) error {
	var siteID string
	err := s.Pool.ReadDB.QueryRowContext(ctx, `SELECT value FROM cloud_meta WHERE key='site_id'`).Scan(&siteID)
	if err != nil {
		return err
	}
	s.SiteID = siteID
	return nil
}

// ActiveUser returns (role, true) if uid exists, is active, and verified_at is set.
func (s *Store) ActiveUser(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, uid string) (string, bool) {
	var role string
	err := q.QueryRowContext(ctx, `SELECT role FROM users WHERE id=? AND status='active' AND verified_at IS NOT NULL`, uid).Scan(&role)
	if err != nil {
		return "", false
	}
	return role, true
}

// IsMaintenance returns true when cloud_meta.maintenance != '0'.
func (s *Store) IsMaintenance(ctx context.Context) bool {
	var val string
	if err := s.Pool.ReadDB.QueryRowContext(ctx, `SELECT value FROM cloud_meta WHERE key='maintenance'`).Scan(&val); err != nil {
		return false
	}
	return val != "0"
}

// RegisterCancel binds a cancel func for an in-flight job or assistant request.
func (s *Store) RegisterCancel(id string, cancel context.CancelFunc) {
	s.activeCancelsMu.Lock()
	s.activeCancels[id] = cancel
	s.activeCancelsMu.Unlock()
}

// UnregisterCancel removes a completed job cancel func.
func (s *Store) UnregisterCancel(id string) {
	s.activeCancelsMu.Lock()
	delete(s.activeCancels, id)
	s.activeCancelsMu.Unlock()
}

// CancelJob invokes the cancel func of an in-flight job if active.
func (s *Store) CancelJob(id string) {
	s.activeCancelsMu.Lock()
	fn := s.activeCancels[id]
	s.activeCancelsMu.Unlock()
	if fn != nil {
		fn()
	}
}

// Close closes the underlying SQLite read/write pools.
func (s *Store) Close() error {
	if s.Pool == nil {
		return nil
	}
	err := s.Pool.Close()
	s.Pool = nil
	return err
}

// Reopen reopens the SQLite pool after an offline directory swap.
func (s *Store) Reopen(ctx context.Context) error {
	if s.Pool != nil {
		_ = s.Pool.Close()
		s.Pool = nil
	}
	opts := db.DefaultCloudPoolOptions()
	opts.DevMode = s.Cfg.DevMode
	pool, err := db.OpenPool(s.Cfg.DBPath(), opts)
	if err != nil {
		return err
	}
	s.Pool = pool
	return s.loadSiteID(ctx)
}

// Audit appends an entry to admin_actions matching backend/cloud/store.py Store.audit().
func (s *Store) Audit(ctx context.Context, actorID, action, targetID string) error {
	return s.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO admin_actions(actor_id,action,target_id,ts) VALUES(?,?,?,?)`,
			actorID, action, targetID, core.StampUTC(core.NowShanghai()),
		)
		return err
	})
}

// AuthError mirrors backend/cloud/auth.py AuthError for structured HTTP error codes.
type AuthError struct {
	Code    string
	Message string
	Status  int
}

func (e *AuthError) Error() string {
	return e.Message
}

func NewAuthError(code, msg string, status int) *AuthError {
	if status == 0 {
		status = 400
	}
	return &AuthError{Code: code, Message: msg, Status: status}
}

func isNoRows(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}
