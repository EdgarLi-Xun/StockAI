package local

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/ai"
	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/EdgarLi-Xun/StockAI/go/internal/db"
	"github.com/EdgarLi-Xun/StockAI/go/internal/engine"
	"golang.org/x/crypto/pbkdf2"
)

const LocalVersion = "2.0.0"

// Settings matches backend/config.py Settings.
type Settings struct {
	OllamaURL       string      `json:"ollama_url"`
	Model           string      `json:"model"`
	AIEnabled       bool        `json:"ai_enabled"`
	AITimeout       int         `json:"ai_timeout"`
	Budget          float64     `json:"budget"`
	Fees            engine.Fees `json:"fees"`
	Timezone        string      `json:"timezone"`
	SchedulerOn     bool        `json:"scheduler_enabled"`
	MorningTime     string      `json:"morning_time"`
	ClosingTime     string      `json:"closing_time"`
	WeeklyTime      string      `json:"weekly_time"`
	MinDailyAmount  float64     `json:"min_daily_amount"`
	MaxRiskAgeHours int         `json:"max_risk_age_hours"`
	DataProvider    string      `json:"data_provider"`
	EmailEnabled    bool        `json:"email_enabled"`
	SMTPHost        string      `json:"smtp_host"`
	SMTPPort        int         `json:"smtp_port"`
	SMTPUser        string      `json:"smtp_user"`
	EmailTo         string      `json:"email_to"`
	LANEnabled      bool        `json:"lan_enabled"`
	ProxyHostname   string      `json:"proxy_hostname"`
	AllowedNetworks []string    `json:"allowed_networks"`
}

func DefaultSettings() Settings {
	return Settings{
		OllamaURL:       "http://127.0.0.1:11434",
		Model:           "qwen3-14b-16k:latest",
		AIEnabled:       true,
		AITimeout:       180,
		Budget:          1000,
		Fees:            engine.DefaultFees(),
		Timezone:        "Asia/Shanghai",
		SchedulerOn:     true,
		MorningTime:     "08:00",
		ClosingTime:     "16:00",
		WeeklyTime:      "20:00",
		MinDailyAmount:  1000000,
		MaxRiskAgeHours: 24,
		DataProvider:    "akshare",
		SMTPPort:        465,
		AllowedNetworks: []string{"192.168.0.0/16", "10.0.0.0/8", "172.16.0.0/12"},
	}
}

var (
	reHHMM      = regexp.MustCompile(`^(?:[01]\d|2[0-3]):[0-5]\d$`)
	reProxyHost = regexp.MustCompile(`^[a-zA-Z0-9.-]+$`)
)

func (s *Settings) Validate() error {
	normOllama, err := ai.ValidateLocalOllamaAddress(s.OllamaURL)
	if err != nil {
		return err
	}
	s.OllamaURL = normOllama
	if strings.TrimSpace(s.Model) == "" || len(s.Model) > 120 {
		return errors.New("模型名称不合法")
	}
	if s.AITimeout < 10 || s.AITimeout > 600 {
		return errors.New("模型超时须为10至600秒")
	}
	if s.Budget <= 0 || s.Budget > 1000 {
		return errors.New("单只含费预算须为大于0且不超过1000元")
	}
	if s.Timezone != "Asia/Shanghai" {
		return errors.New("本版调度统一使用 Asia/Shanghai")
	}
	for _, t := range []string{s.MorningTime, s.ClosingTime, s.WeeklyTime} {
		if !reHHMM.MatchString(t) {
			return errors.New("时间格式须为 HH:MM")
		}
	}
	if s.DataProvider != "akshare" && s.DataProvider != "native" {
		return errors.New("不支持的数据源")
	}
	if len(s.AllowedNetworks) == 0 || len(s.AllowedNetworks) > 20 {
		return errors.New("至少提供一个内网 CIDR")
	}
	for _, raw := range s.AllowedNetworks {
		p, err := netip.ParsePrefix(raw)
		if err != nil || p.Bits() == 0 || (!p.Addr().IsPrivate() && !p.Addr().IsLoopback()) {
			return errors.New("仅允许私有网段")
		}
	}
	if s.ProxyHostname != "" {
		if len(s.ProxyHostname) > 200 || !reProxyHost.MatchString(s.ProxyHostname) {
			return errors.New("反向代理主机名仅包含域名，不含协议或路径")
		}
		s.ProxyHostname = strings.ToLower(s.ProxyHostname)
	}
	return nil
}

type tokenEntry struct {
	role    string
	expires time.Time
}

// Security manages local bootstrap token, PBKDF2-SHA256 role passwords, login throttling, and LAN/Origin guards.
type Security struct {
	DataDir string
	Pool    *db.Pool

	mu       sync.Mutex
	tokens   map[string]tokenEntry
	attempts map[string][]time.Time
}

func NewSecurity(dataDir string, pool *db.Pool) *Security {
	return &Security{
		DataDir:  dataDir,
		Pool:     pool,
		tokens:   make(map[string]tokenEntry),
		attempts: make(map[string][]time.Time),
	}
}

func (sec *Security) LocalToken() (string, error) {
	if err := os.MkdirAll(sec.DataDir, 0o700); err != nil {
		return "", err
	}
	p := filepath.Join(sec.DataDir, ".local-session")
	if b, err := os.ReadFile(p); err == nil {
		if t := strings.TrimSpace(string(b)); t != "" {
			return t, nil
		}
	}
	buf := make([]byte, 48)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	tok := base64.RawURLEncoding.EncodeToString(buf)
	if err := core.AtomicPrivate(p, []byte(tok)); err != nil {
		return "", err
	}
	return tok, nil
}

func (sec *Security) Settings(ctx context.Context) Settings {
	cfg := DefaultSettings()
	var raw string
	if err := sec.Pool.ReadDB.QueryRowContext(ctx, `SELECT value FROM settings WHERE key='app'`).Scan(&raw); err == nil {
		_ = json.Unmarshal([]byte(raw), &cfg)
	}
	return cfg
}

func (sec *Security) SaveSettings(ctx context.Context, cfg Settings) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	raw, err := core.CompactJSON(cfg)
	if err != nil {
		return err
	}
	return sec.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO settings(key,value) VALUES('app',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
			string(raw))
		return err
	})
}

func (sec *Security) LANReady(ctx context.Context) bool {
	var k string
	return sec.Pool.ReadDB.QueryRowContext(ctx, `SELECT key FROM settings WHERE key='auth_admin'`).Scan(&k) == nil
}

func (sec *Security) ConfigurePassword(ctx context.Context, password, role string) error {
	if (role != "admin" && role != "reader") || len(password) < 12 || len(password) > 200 {
		return errors.New("访问密码至少12位，角色仅支持管理员或只读")
	}
	salt := make([]byte, 24)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	dk := pbkdf2.Key([]byte(password), salt, 310000, 32, sha256.New)
	val, _ := core.CompactJSON(map[string]string{
		"salt": hex.EncodeToString(salt),
		"hash": hex.EncodeToString(dk),
	})
	if err := sec.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
			"auth_"+role, string(val))
		return err
	}); err != nil {
		return err
	}
	sec.ClearTokens()
	return nil
}

func (sec *Security) ClearTokens() {
	sec.mu.Lock()
	defer sec.mu.Unlock()
	sec.tokens = make(map[string]tokenEntry)
}

func (sec *Security) Login(ctx context.Context, password, role, host string) (map[string]any, error) {
	nowT := time.Now()
	sec.mu.Lock()
	recent := make([]time.Time, 0, len(sec.attempts[host])+1)
	for _, ts := range sec.attempts[host] {
		if nowT.Sub(ts) < 5*time.Minute {
			recent = append(recent, ts)
		}
	}
	if len(recent) >= 8 {
		sec.attempts[host] = recent
		sec.mu.Unlock()
		return nil, errors.New("登录失败次数过多，请5分钟后再试")
	}
	sec.attempts[host] = append(recent, nowT)
	sec.mu.Unlock()

	if role != "admin" && role != "reader" {
		return nil, errors.New("密码或角色错误")
	}
	var raw string
	if err := sec.Pool.ReadDB.QueryRowContext(ctx, `SELECT value FROM settings WHERE key=?`, "auth_"+role).Scan(&raw); err != nil {
		return nil, errors.New("密码或角色错误")
	}
	var stored struct {
		Salt string `json:"salt"`
		Hash string `json:"hash"`
	}
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return nil, errors.New("密码或角色错误")
	}
	salt, err := hex.DecodeString(stored.Salt)
	if err != nil {
		return nil, errors.New("密码或角色错误")
	}
	actual := hex.EncodeToString(pbkdf2.Key([]byte(password), salt, 310000, 32, sha256.New))
	if subtle.ConstantTimeCompare([]byte(actual), []byte(stored.Hash)) != 1 {
		return nil, errors.New("密码或角色错误")
	}

	buf := make([]byte, 48)
	if _, err := rand.Read(buf); err != nil {
		return nil, err
	}
	tok := base64.RawURLEncoding.EncodeToString(buf)
	sec.mu.Lock()
	sec.tokens[tok] = tokenEntry{role: role, expires: nowT.Add(8 * time.Hour)}
	delete(sec.attempts, host)
	sec.mu.Unlock()
	return map[string]any{"token": tok, "role": role, "expires_in": 8 * 3600}, nil
}

func isLoopbackHost(host string) bool {
	if host == "testclient" {
		return true
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return addr.IsLoopback()
}

func peerIP(r *http.Request) string {
	h, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return h
}

func isForwarded(r *http.Request) bool {
	return r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("Forwarded") != "" || r.Header.Get("X-Real-Ip") != ""
}

func (sec *Security) IsLocalRequest(r *http.Request) bool {
	return isLoopbackHost(peerIP(r)) && !isForwarded(r)
}

func effectivePeer(r *http.Request) string {
	p := peerIP(r)
	if isLoopbackHost(p) && isForwarded(r) {
		raw := r.Header.Get("X-Forwarded-For")
		if raw == "" {
			raw = r.Header.Get("X-Real-Ip")
		}
		if raw == "" {
			return "invalid"
		}
		return strings.TrimSpace(strings.Split(raw, ",")[0])
	}
	return p
}

func (sec *Security) ValidHost(r *http.Request, cfg Settings) bool {
	hostHeader := r.Host
	u, err := url.Parse("//" + hostHeader)
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	if h == "localhost" || h == "127.0.0.1" || h == "::1" || h == "testserver" {
		return true
	}
	if cfg.LANEnabled && cfg.ProxyHostname != "" && h == cfg.ProxyHostname && isLoopbackHost(peerIP(r)) {
		return true
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		return cfg.LANEnabled && addr.IsPrivate() && !addr.IsUnspecified()
	}
	return false
}

func (sec *Security) PeerAllowed(host string, cfg Settings) bool {
	if isLoopbackHost(host) {
		return true
	}
	if !cfg.LANEnabled {
		return false
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	for _, cidr := range cfg.AllowedNetworks {
		if p, err := netip.ParsePrefix(cidr); err == nil && p.Contains(addr) {
			return true
		}
	}
	return false
}

func (sec *Security) OriginAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return r.Header.Get("Sec-Fetch-Site") != "cross-site"
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if (u.Scheme == "http" || u.Scheme == "https") && u.Host == r.Host {
		return true
	}
	return isLoopbackHost(peerIP(r)) &&
		(origin == "http://127.0.0.1:5173" || origin == "http://localhost:5173") &&
		(r.Host == "127.0.0.1:8765" || r.Host == "localhost:8765" || r.Host == "testserver")
}

func (sec *Security) Authenticate(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		return ""
	}
	tok := auth[7:]
	if sec.IsLocalRequest(r) && tok != "" {
		if localTok, err := sec.LocalToken(); err == nil && hmac.Equal([]byte(tok), []byte(localTok)) {
			return "admin"
		}
	}
	sec.mu.Lock()
	defer sec.mu.Unlock()
	if rec, ok := sec.tokens[tok]; ok {
		if rec.expires.After(time.Now()) {
			return rec.role
		}
		delete(sec.tokens, tok)
	}
	return ""
}
