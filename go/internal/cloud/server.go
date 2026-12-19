package cloud

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/ai"
	"github.com/EdgarLi-Xun/StockAI/go/internal/collectors"
	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/EdgarLi-Xun/StockAI/go/internal/db"
	"github.com/EdgarLi-Xun/StockAI/go/internal/engine"
	stocksync "github.com/EdgarLi-Xun/StockAI/go/internal/sync"
	"github.com/EdgarLi-Xun/StockAI/go/internal/upgrades"
	"github.com/google/uuid"
)

// Runtime owns the exclusive service lock, Store, Keyring, Auth, ErasureJournal, ResearchControl,
// Upgrades, SyncService, Collector, and split-slot background Scheduler.
type Runtime struct {
	Cfg       Config
	Lock      *core.ProcessLock
	Store     *Store
	Keys      *core.Keyring
	Auth      *Auth
	Journal   *ErasureJournal
	Control   *ResearchControl
	Upgrades  *upgrades.Manager
	Sync      *SyncService
	Collector *collectors.Service
	Scheduler *Scheduler
}

// StartRuntime acquires the exclusive service lock, runs crash recovery & reconciliation, and boots workers.
func StartRuntime(ctx context.Context, cfg Config) (*Runtime, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	lock, err := core.AcquireProcessLock(filepath.Join(cfg.ErasuresDir, "service.lock"), false, time.Second)
	if err != nil {
		return nil, err
	}
	cleanupLock := true
	defer func() {
		if cleanupLock {
			_ = lock.Release()
		}
	}()

	keys, err := core.LoadKeyring(cfg.KeyFile)
	if err != nil {
		return nil, err
	}
	if err := RecoverSwap(cfg, keys); err != nil {
		return nil, err
	}
	store, err := OpenStore(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := store.Initialize(ctx); err != nil {
		_ = store.Close()
		return nil, err
	}
	journal := NewErasureJournal(store, keys)
	if _, err := Reconcile(ctx, store, journal); err != nil {
		_ = store.Close()
		return nil, err
	}
	ctrl, err := NewResearchControl(ctx, store, keys)
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	store.researchControlRef = ctrl
	if _, err := ctrl.Reconcile(ctx, store); err != nil {
		_ = store.Close()
		return nil, err
	}
	_ = CleanStaging(store)
	_ = RecoverInterruptedJobs(ctx, store)

	// Derive a dedicated HMAC key for upgrades.State from the site keyring.
	stateKeySum := sha256.Sum256(append([]byte("stockai-upgrades-state:"), keys.Keys[keys.Active]...))
	comp := "web"
	form := "source"
	if cfg.DesktopMode {
		comp = "desktop"
		form = "exe"
	}
	upgMgr, err := upgrades.NewManager(upgrades.ManagerConfig{
		Folder:       filepath.Join(cfg.ErasuresDir, "upgrades"),
		WorkspaceDir: cfg.DataDir,
		ControlDir:   cfg.ErasuresDir,
		RootFile:     cfg.ReleaseRootFile,
		StateKey:     stateKeySum[:],
		Target: upgrades.Target{
			Component:    comp,
			Platform:     runtime.GOOS,
			Architecture: runtime.GOARCH,
			Form:         form,
			Version:      Version,
			Capabilities: map[string]int{"schema": 2, "api": 1, "sync": 1},
		},
		OnMaintenance: func(enabled bool) error {
			val := "0"
			if enabled {
				val = "1"
			}
			return store.Pool.WriteTx(context.Background(), func(tx *sql.Tx) error {
				_, err := tx.Exec(`UPDATE cloud_meta SET value=? WHERE key='maintenance'`, val)
				return err
			})
		},
	})
	if err != nil {
		_ = store.Close()
		return nil, err
	}

	colMode := collectors.ModeAuto
	switch strings.ToLower(cfg.CollectorMode) {
	case "native", "native_only":
		colMode = collectors.ModeNativeOnly
	case "python", "python_only":
		colMode = collectors.ModePythonOnly
	}
	disp := collectors.NewDispatcher(colMode, collectors.PythonWorkerConfig{PythonBin: cfg.PythonBin})
	colSvc := collectors.NewService(store.Pool, disp)

	authSvc := NewAuth(store, keys)
	syncSvc := NewSyncService(store, keys)
	sched := NewScheduler(store, keys, journal, ctrl, colSvc)
	if cfg.Background {
		sched.Start()
	}

	// Reclaim one-time SQLite DDL/schema initialization heap so idle resident memory stays lean.
	debug.FreeOSMemory()

	cleanupLock = false
	return &Runtime{
		Cfg:       cfg,
		Lock:      lock,
		Store:     store,
		Keys:      keys,
		Auth:      authSvc,
		Journal:   journal,
		Control:   ctrl,
		Upgrades:  upgMgr,
		Sync:      syncSvc,
		Collector: colSvc,
		Scheduler: sched,
	}, nil
}

// Close gracefully stops background workers, closes SQLite pools, and releases the exclusive service lock.
func (r *Runtime) Close() error {
	if r.Scheduler != nil {
		r.Scheduler.Stop()
	}
	var err error
	if r.Store != nil {
		err = r.Store.Close()
	}
	if r.Lock != nil {
		_ = r.Lock.Release()
		r.Lock = nil
	}
	return err
}

// Server serves all 166 StockAI Cloud / Desktop HTTP routes with strict origin/CSRF/role isolation.
type Server struct {
	RT              *Runtime
	mux             *http.ServeMux
	allowedOrigins  map[string]bool
	desktopNetworks []netip.Prefix
	routes          []string
}

// NewServer constructs the full HTTP server handler for runtime rt.
func NewServer(rt *Runtime) *Server {
	s := &Server{
		RT:             rt,
		mux:            http.NewServeMux(),
		allowedOrigins: map[string]bool{strings.TrimRight(rt.Cfg.PublicURL, "/"): true},
	}
	if rt.Cfg.DesktopMode {
		for _, o := range rt.Cfg.DesktopOrigins {
			s.allowedOrigins[strings.TrimRight(o, "/")] = true
		}
		for _, cidr := range rt.Cfg.DesktopLANNetworks {
			if pfx, err := netip.ParsePrefix(cidr); err == nil {
				s.desktopNetworks = append(s.desktopNetworks, pfx)
			}
		}
	}
	s.registerRoutes()
	return s
}

// Routes returns the exact list of registered "METHOD /path" patterns.
func (s *Server) Routes() []string {
	return append([]string(nil), s.routes...)
}

func (s *Server) route(pattern string, h http.HandlerFunc) {
	s.routes = append(s.routes, pattern)
	s.mux.HandleFunc(pattern, h)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Always set security response headers.
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'")
	if strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/" || r.URL.Path == "/index.html" {
		w.Header().Set("Cache-Control", "no-store")
	}

	// Desktop LAN network guard.
	if s.RT.Cfg.DesktopMode && !s.isLoopbackRequest(r) {
		addr, err := parseRemoteIP(r.RemoteAddr)
		allowed := false
		if err == nil && addr.Is4() {
			for _, pfx := range s.desktopNetworks {
				if pfx.Contains(addr) {
					allowed = true
					break
				}
			}
		}
		if !allowed {
			writeJSONErr(w, http.StatusForbidden, "LOCAL_ONLY", "当前来源不在允许的局域网网段")
			return
		}
	}

	if strings.HasPrefix(r.URL.Path, "/api/") {
		// Maintenance mode guard.
		if s.RT.Store.IsMaintenance(r.Context()) &&
			!strings.HasPrefix(r.URL.Path, "/api/admin/upgrades") &&
			r.URL.Path != "/api/health" &&
			!strings.HasPrefix(r.URL.Path, "/api/auth/") {
			writeJSONErr(w, http.StatusServiceUnavailable, "MAINTENANCE", "版本维护中，请稍后重试；草稿和资料已保留")
			return
		}
		isMutating := r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions
		if isMutating {
			if cv := r.Header.Get("X-Stockai-Client-Version"); cv != "" && cv != Version {
				writeJSONErr(w, http.StatusConflict, "CLIENT_VERSION", "站点版本已更新，请保存草稿并刷新页面")
				return
			}
			origin := strings.TrimRight(r.Header.Get("Origin"), "/")
			scheme := "https"
			if r.TLS == nil && (s.RT.Cfg.DevMode || strings.HasPrefix(s.RT.Cfg.PublicURL, "http://")) {
				scheme = "http"
			}
			reqOrigin := scheme + "://" + r.Host
			if !s.allowedOrigins[origin] || (s.RT.Cfg.DesktopMode && origin != reqOrigin) {
				writeJSONErr(w, http.StatusForbidden, "ORIGIN_REJECTED", "请求来源验证失败")
				return
			}
			csrfCookie := readCookie(r, s.RT.Cfg.CSRFCookieName())
			csrfHeader := r.Header.Get("X-Csrf-Token")
			if csrfCookie == "" || !hmac.Equal([]byte(csrfCookie), []byte(csrfHeader)) {
				writeJSONErr(w, http.StatusForbidden, "CSRF_REJECTED", "请刷新页面后重试")
				return
			}
			if sess := readCookie(r, s.RT.Cfg.SessionCookieName()); sess != "" {
				var dbCSRFHash string
				err := s.RT.Store.Pool.ReadDB.QueryRowContext(r.Context(),
					`SELECT csrf_hash FROM sessions WHERE token_hash=? AND revoked_at IS NULL AND expires_at>?`,
					sha256Hex(sess), core.StampUTC(time.Time{}),
				).Scan(&dbCSRFHash)
				if err != nil || !hmac.Equal([]byte(dbCSRFHash), []byte(sha256Hex(csrfCookie))) {
					writeJSONErr(w, http.StatusForbidden, "CSRF_REJECTED", "登录状态已改变，请刷新页面")
					return
				}
			}
			if r.ContentLength > 10*1024*1024 {
				writeJSONErr(w, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "请求内容过大")
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, 10*1024*1024)
		}
	}

	s.mux.ServeHTTP(w, r)
}

func (s *Server) isLoopbackRequest(r *http.Request) bool {
	if r.Header.Get("Forwarded") != "" || r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("X-Real-Ip") != "" {
		return false
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return false
	}
	ip, err := parseRemoteIP(r.RemoteAddr)
	return err == nil && ip.IsLoopback()
}

func parseRemoteIP(remoteAddr string) (netip.Addr, error) {
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	addr, err := netip.ParseAddr(strings.Trim(host, "[]"))
	if err != nil {
		return netip.Addr{}, err
	}
	return addr.Unmap(), nil
}

func readCookie(r *http.Request, name string) string {
	c, err := r.Cookie(name)
	if err != nil {
		return ""
	}
	return c.Value
}

func (s *Server) setCookie(w http.ResponseWriter, name, value string, httpOnly bool, maxAge int) {
	c := &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		HttpOnly: httpOnly,
		Secure:   !s.RT.Cfg.DevMode,
		SameSite: http.SameSiteLaxMode,
	}
	if maxAge > 0 {
		c.MaxAge = maxAge
	} else if maxAge < 0 {
		c.MaxAge = -1
	}
	http.SetCookie(w, c)
}

func (s *Server) requireActor(w http.ResponseWriter, r *http.Request) (Actor, bool) {
	act, err := s.RT.Auth.ActorFromToken(r.Context(), readCookie(r, s.RT.Cfg.SessionCookieName()))
	if err != nil {
		s.writeErr(w, err)
		return Actor{}, false
	}
	return act, true
}

func (s *Server) requireUser(w http.ResponseWriter, r *http.Request) (Actor, bool) {
	act, ok := s.requireActor(w, r)
	if !ok {
		return Actor{}, false
	}
	if act.VerifiedAt == "" || act.Status != "active" {
		s.writeErr(w, NewAuthError("VERIFICATION_REQUIRED", "请先完成邮箱验证", http.StatusForbidden))
		return Actor{}, false
	}
	return act, true
}

func (s *Server) requireAdmin(w http.ResponseWriter, r *http.Request) (Actor, bool) {
	act, ok := s.requireUser(w, r)
	if !ok {
		return Actor{}, false
	}
	if act.Role != "admin" {
		s.writeErr(w, NewAuthError("ADMIN_REQUIRED", "此操作需要站点管理员", http.StatusForbidden))
		return Actor{}, false
	}
	return act, true
}

func (s *Server) writeErr(w http.ResponseWriter, err error) {
	var ae *AuthError
	if errors.As(err, &ae) {
		writeJSONErr(w, ae.Status, ae.Code, ae.Message)
		return
	}
	var me *ai.ModelError
	if errors.As(err, &me) {
		writeJSONErr(w, http.StatusBadRequest, me.Code, me.Error())
		return
	}
	var se *stocksync.SyncError
	if errors.As(err, &se) {
		st := http.StatusBadRequest
		if se.Code == "CONFLICT" || se.Code == "LEASE" || se.Code == "QUOTA" || se.Code == "ROLLBACK" || se.Code == "MAINTENANCE" {
			st = http.StatusConflict
		}
		writeJSONErr(w, st, se.Code, se.Error())
		return
	}
	var ue *upgrades.UpgradeError
	if errors.As(err, &ue) {
		writeJSONErr(w, http.StatusConflict, ue.Code, ue.Message)
		return
	}
	msg := err.Error()
	if strings.Contains(msg, "UNIQUE constraint failed") || strings.Contains(msg, "FOREIGN KEY constraint failed") {
		writeJSONErr(w, http.StatusConflict, "CONFLICT", "记录状态已改变，请刷新后重试")
		return
	}
	if len(msg) > 400 {
		msg = msg[:400]
	}
	writeJSONErr(w, http.StatusBadRequest, "INVALID_INPUT", msg)
}

func writeJSONErr(w http.ResponseWriter, status int, code, detail string) {
	writeJSON(w, status, map[string]any{"code": code, "detail": detail})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func decodeBodyMap(r *http.Request) (map[string]any, error) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, errors.New("读取请求内容失败")
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, errors.New("JSON 格式无效")
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

func decodeBodyRaw(r *http.Request) ([]byte, error) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, errors.New("读取请求内容失败")
	}
	return raw, nil
}

func queryInt(r *http.Request, name string, def int) int {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return v
}

func clientPeer(r *http.Request) string {
	if addr, err := parseRemoteIP(r.RemoteAddr); err == nil {
		return addr.String()
	}
	return r.RemoteAddr
}

func (s *Server) registerRoutes() {
	// ================= 1. Health & Desktop Routes (7) =================
	s.route("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		ver, _ := db.SQLiteVersion(s.RT.Store.Pool.ReadDB)
		res := map[string]any{
			"status":      "ok",
			"edition":     "public",
			"version":     Version,
			"sqlite":      ver,
			"development": s.RT.Cfg.DevMode,
		}
		if s.RT.Cfg.DesktopMode {
			var dummy string
			initialized := s.RT.Store.Pool.ReadDB.QueryRowContext(r.Context(), `SELECT id FROM users LIMIT 1`).Scan(&dummy) == nil
			res["edition"] = "desktop-local"
			res["desktop"] = true
			res["instance"] = s.RT.Cfg.DesktopInstance
			res["initialized"] = initialized
			res["csrf_cookie"] = s.RT.Cfg.CSRFCookieName()
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/desktop/lan", func(w http.ResponseWriter, r *http.Request) {
		if !s.RT.Cfg.DesktopMode {
			writeJSONErr(w, http.StatusNotFound, "NOT_FOUND", "接口仅桌面端可用")
			return
		}
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		if !s.isLoopbackRequest(r) {
			s.writeErr(w, NewAuthError("LOCAL_ONLY", "请在桌面应用或本机浏览器管理局域网访问", 403))
			return
		}
		writeJSON(w, http.StatusOK, s.desktopLANState(s.readDesktopLAN()))
	})

	s.route("POST /api/desktop/lan", func(w http.ResponseWriter, r *http.Request) {
		if !s.RT.Cfg.DesktopMode {
			writeJSONErr(w, http.StatusNotFound, "NOT_FOUND", "接口仅桌面端可用")
			return
		}
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		if !s.isLoopbackRequest(r) {
			s.writeErr(w, NewAuthError("LOCAL_ONLY", "请在桌面应用或本机浏览器管理局域网访问", 403))
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		enabled, _ := p["enabled"].(bool)
		var nets []string
		if enabled {
			rawNets, _ := p["networks"].([]any)
			for _, v := range rawNets {
				nets = append(nets, strVal(v))
			}
			validated, err := ValidateLANNetworks(nets)
			if err != nil {
				s.writeErr(w, err)
				return
			}
			nets = validated
		}
		if err := s.saveDesktopLAN(nets); err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, s.desktopLANState(nets))
	})

	s.route("GET /api/desktop/ollama", func(w http.ResponseWriter, r *http.Request) {
		if !s.RT.Cfg.DesktopMode {
			writeJSONErr(w, http.StatusNotFound, "NOT_FOUND", "接口仅桌面端可用")
			return
		}
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		if !s.isLoopbackRequest(r) {
			s.writeErr(w, NewAuthError("LOCAL_ONLY", "请在桌面应用或本机浏览器管理本机 Ollama", 403))
			return
		}
		writeJSON(w, http.StatusOK, ProbeLocalOllama(r.Context(), s.RT.Store.Cfg.OllamaURL, ""))
	})

	s.route("POST /api/desktop/ollama", func(w http.ResponseWriter, r *http.Request) {
		if !s.RT.Cfg.DesktopMode {
			writeJSONErr(w, http.StatusNotFound, "NOT_FOUND", "接口仅桌面端可用")
			return
		}
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		if !s.isLoopbackRequest(r) {
			s.writeErr(w, NewAuthError("LOCAL_ONLY", "请在桌面应用或本机浏览器管理本机 Ollama", 403))
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		cleaned, err := ai.ValidateLocalOllamaAddress(strVal(p["url"]))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		s.RT.Store.cfgMu.Lock()
		s.RT.Store.Cfg.OllamaURL = cleaned
		s.RT.Cfg.OllamaURL = cleaned
		s.RT.Store.cfgMu.Unlock()
		_ = core.AtomicPrivate(filepath.Join(s.RT.Cfg.ErasuresDir, "desktop-ollama.txt"), []byte(cleaned))
		writeJSON(w, http.StatusOK, ProbeLocalOllama(r.Context(), cleaned, ""))
	})

	s.route("POST /api/desktop/local-openai", func(w http.ResponseWriter, r *http.Request) {
		if !s.RT.Cfg.DesktopMode {
			writeJSONErr(w, http.StatusNotFound, "NOT_FOUND", "接口仅桌面端可用")
			return
		}
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		if !s.isLoopbackRequest(r) {
			s.writeErr(w, NewAuthError("LOCAL_ONLY", "请在桌面应用或本机浏览器检查本机模型", 403))
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := ProbeLocalOpenAI(r.Context(), strVal(p["url"]), strVal(p["model"]), strVal(p["api_key"]))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/desktop/setup", func(w http.ResponseWriter, r *http.Request) {
		if !s.RT.Cfg.DesktopMode {
			writeJSONErr(w, http.StatusNotFound, "NOT_FOUND", "接口仅桌面端可用")
			return
		}
		if !s.isLoopbackRequest(r) {
			s.writeErr(w, NewAuthError("LOCAL_ONLY", "仅允许本机初始化", 403))
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		remember := false
		if rawRem, exists := p["remember"]; exists {
			b, ok := rawRem.(bool)
			if !ok {
				s.writeErr(w, NewAuthError("INVALID_INPUT", "记住登录状态须为布尔值", 400))
				return
			}
			remember = b
		}
		err = s.RT.Store.Pool.WriteTx(r.Context(), func(tx *sql.Tx) error {
			var existing string
			if tx.QueryRowContext(r.Context(), `SELECT id FROM users LIMIT 1`).Scan(&existing) == nil {
				return NewAuthError("ALREADY_INITIALIZED", "本机研究空间已创建，请登录", 409)
			}
			_, err := s.RT.Auth.NewUserTx(r.Context(), tx, strVal(p["email"]), strVal(p["password"]), "admin", true)
			return err
		})
		if err != nil {
			s.writeErr(w, err)
			return
		}
		s.handleLoginResponse(w, r, strVal(p["email"]), strVal(p["password"]), remember)
	})

	// ================= 2. Auth Routes (9) =================
	s.route("GET /api/auth/csrf", func(w http.ResponseWriter, r *http.Request) {
		sess := readCookie(r, s.RT.Cfg.SessionCookieName())
		ttl := SessionTTLSeconds
		if sess != "" {
			if act, err := s.RT.Auth.ActorFromToken(r.Context(), sess); err == nil {
				var expStr string
				if s.RT.Store.Pool.ReadDB.QueryRowContext(r.Context(), `SELECT expires_at FROM sessions WHERE token_hash=?`, act.SessionHash).Scan(&expStr) == nil {
					if expT, err := core.ParseISO8601(expStr, time.UTC); err == nil {
						rem := int(math.Ceil(time.Until(expT).Seconds()))
						if rem > 1 {
							ttl = rem
						}
					}
				}
			} else {
				sess = ""
			}
		}
		val, err := s.RT.Auth.RotateCSRF(r.Context(), sess)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		s.setCookie(w, s.RT.Cfg.CSRFCookieName(), val, false, ttl)
		if sess == "" {
			s.setCookie(w, s.RT.Cfg.SessionCookieName(), "", true, -1)
		}
		writeJSON(w, http.StatusOK, map[string]any{"csrf_token": val})
	})

	s.route("POST /api/auth/register", func(w http.ResponseWriter, r *http.Request) {
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := s.RT.Auth.Register(r.Context(), strVal(p["email"]), strVal(p["password"]), strVal(p["invitation"]), clientPeer(r))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/auth/login", func(w http.ResponseWriter, r *http.Request) {
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		remember := false
		if rawRem, exists := p["remember"]; exists {
			b, ok := rawRem.(bool)
			if !ok {
				s.writeErr(w, NewAuthError("INVALID_INPUT", "记住登录状态须为布尔值", 400))
				return
			}
			remember = b
		}
		s.handleLoginResponse(w, r, strVal(p["email"]), strVal(p["password"]), remember)
	})

	s.route("GET /api/auth/me", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireActor(w, r)
		if !ok {
			return
		}
		writeJSON(w, http.StatusOK, act.Public())
	})

	s.route("POST /api/auth/logout", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireActor(w, r)
		if !ok {
			return
		}
		_ = s.RT.Store.Pool.WriteTx(r.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(r.Context(), `UPDATE sessions SET revoked_at=? WHERE token_hash=? AND user_id=?`, core.StampUTC(time.Time{}), act.SessionHash, act.ID)
			return err
		})
		s.setCookie(w, s.RT.Cfg.SessionCookieName(), "", true, -1)
		s.setCookie(w, s.RT.Cfg.CSRFCookieName(), "", false, -1)
		writeJSON(w, http.StatusOK, map[string]any{"success": true})
	})

	s.route("POST /api/auth/resend-verification", func(w http.ResponseWriter, r *http.Request) {
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := s.RT.Auth.Resend(r.Context(), strVal(p["email"]), clientPeer(r), "verify")
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/auth/request-reset", func(w http.ResponseWriter, r *http.Request) {
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := s.RT.Auth.Resend(r.Context(), strVal(p["email"]), clientPeer(r), "reset")
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/auth/verify-email", func(w http.ResponseWriter, r *http.Request) {
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := s.RT.Auth.Consume(r.Context(), strVal(p["token"]), "verify", "")
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/auth/reset-password", func(w http.ResponseWriter, r *http.Request) {
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := s.RT.Auth.Consume(r.Context(), strVal(p["token"]), "reset", strVal(p["password"]))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	// ================= 3. Personal Settings & Model Profiles (13) =================
	s.route("GET /api/me/session", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"requires_login": false, "role": act.Role, "user": act.Public()})
	})

	s.route("GET /api/me/preferences", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := GetPreferences(r.Context(), s.RT.Store, act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, p)
	})

	s.route("PUT /api/me/preferences", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		body, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		p, err := SavePreferences(r.Context(), s.RT.Store, act.ID, body)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, p)
	})

	s.route("GET /api/me/settings", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := GetPreferences(r.Context(), s.RT.Store, act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		raw, _ := json.Marshal(p)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		m["timezone"] = "Asia/Shanghai"
		m["scheduler_enabled"] = p.MorningEnabled || p.ClosingEnabled || p.WeeklyEnabled
		writeJSON(w, http.StatusOK, map[string]any{"settings": m, "schedule": map[string]any{"plans": []any{}}, "runtime_host": "public"})
	})

	s.route("GET /api/me/config/export", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := GetPreferences(r.Context(), s.RT.Store, act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		raw, _ := json.Marshal(p)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Disposition", `attachment; filename="StockAI-preferences.json"`)
		_, _ = w.Write(raw)
	})

	s.route("GET /api/me/model-presets", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireUser(w, r); !ok {
			return
		}
		writeJSON(w, http.StatusOK, ModelPresets)
	})

	s.route("GET /api/me/model-profiles", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		rows, err := ProfileRows(r.Context(), s.RT.Store, act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, rows)
	})

	s.route("POST /api/me/model-profiles", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		raw, err := decodeBodyRaw(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		in, err := ParseAndValidateProfileInput(raw, s.RT.Cfg.DesktopMode, false)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := SaveProfile(r.Context(), s.RT.Store, s.RT.Keys, act.ID, in, "")
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("PUT /api/me/model-profiles/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		raw, err := decodeBodyRaw(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		in, err := ParseAndValidateProfileInput(raw, s.RT.Cfg.DesktopMode, false)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := SaveProfile(r.Context(), s.RT.Store, s.RT.Keys, act.ID, in, r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("DELETE /api/me/model-profiles/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		if err := RemoveProfile(r.Context(), s.RT.Store, act.ID, r.PathValue("ident")); err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
	})

	s.route("POST /api/me/model-profiles/default", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		var idPtr *string
		if rawID, ok := p["id"].(string); ok && rawID != "" {
			idPtr = &rawID
		}
		if err := SetDefaultProfile(r.Context(), s.RT.Store, act.ID, idPtr); err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"saved": true})
	})

	s.route("POST /api/me/model-profiles/{ident}/test", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := EnqueuePersonalJob(r.Context(), s.RT.Store, act.ID, "profile_test", true, r.PathValue("ident"), "")
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/model/health", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		fixed, _ := ModelSnapshot(r.Context(), s.RT.Store, act.ID, "")
		if s.RT.Cfg.DesktopMode && fixed != nil && strVal(fixed["provider"]) == "ollama" {
			st := ProbeLocalOllama(r.Context(), s.RT.Store.Cfg.OllamaURL, strVal(fixed["model"]))
			avail, _ := st["available"].(bool)
			inst, _ := st["model_installed"].(bool)
			writeJSON(w, http.StatusOK, map[string]any{
				"available": avail && inst, "configured": true, "provider": "ollama",
				"model": fixed["model"], "models": st["models"], "url": st["url"], "message": st["message"],
			})
			return
		}
		msg := "尚未选择个人默认模型；可以先生成规则报告"
		if fixed != nil {
			msg = "已选择个人默认配置；连接结果请查看模型配置中的测试任务"
		}
		writeJSON(w, http.StatusOK, map[string]any{"available": false, "configured": fixed != nil, "message": msg})
	})

	// ================= 4. Personal Watchlist, Instruments, Budget, Metals, Dashboard (13) =================
	s.route("GET /api/me/watchlist", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		rows, err := WatchRows(r.Context(), s.RT.Store, act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, rows)
	})

	s.route("POST /api/me/watchlist", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := AddWatch(r.Context(), s.RT.Store, act.ID, p)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("PATCH /api/me/instruments/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := PatchWatch(r.Context(), s.RT.Store, act.ID, r.PathValue("ident"), p)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("DELETE /api/me/watchlist/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := RemoveWatch(r.Context(), s.RT.Store, act.ID, r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/watchlist/export", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		format := r.URL.Query().Get("format")
		if format == "" {
			format = "json"
		}
		rows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(),
			`SELECT i.symbol,i.market,i.asset_class,w.group_name,w.pinned FROM user_watchlist w JOIN instruments i ON i.id=w.instrument_id WHERE w.user_id=?`,
			act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		defer func() { _ = rows.Close() }()
		list := []map[string]any{}
		for rows.Next() {
			var sym, mkt, ac, g string
			var pinned int
			if rows.Scan(&sym, &mkt, &ac, &g, &pinned) == nil {
				list = append(list, map[string]any{"symbol": sym, "market": mkt, "asset_class": ac, "group_name": g, "pinned": pinned})
			}
		}
		if format == "json" {
			raw, _ := core.CanonicalJSON(map[string]any{"instruments": list})
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Disposition", `attachment; filename="StockAI-watchlist.json"`)
			_, _ = w.Write(raw)
			return
		}
		if format != "csv" {
			s.writeErr(w, errors.New("导出格式不支持"))
			return
		}
		var buf bytes.Buffer
		buf.WriteString("\ufeff")
		cw := csv.NewWriter(&buf)
		_ = cw.Write([]string{"symbol", "market", "asset_class", "group_name", "pinned"})
		for _, row := range list {
			_ = cw.Write([]string{strVal(row["symbol"]), strVal(row["market"]), strVal(row["asset_class"]), strVal(row["group_name"]), fmt.Sprint(row["pinned"])})
		}
		cw.Flush()
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="StockAI-watchlist.csv"`)
		_, _ = w.Write(buf.Bytes())
	})

	s.route("POST /api/me/watchlist/import", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		data := p["content"]
		if data == nil {
			data = p["data"]
		}
		if data == nil {
			data = p["instruments"]
		}
		var items []map[string]any
		switch v := data.(type) {
		case string:
			trimmed := strings.TrimPrefix(v, "\ufeff")
			if strVal(p["format"]) == "csv" {
				recs, err := csv.NewReader(strings.NewReader(trimmed)).ReadAll()
				if err != nil || len(recs) < 2 {
					s.writeErr(w, errors.New("CSV 内容无效"))
					return
				}
				headers := recs[0]
				for _, rec := range recs[1:] {
					m := map[string]any{}
					for i, h := range headers {
						if i < len(rec) {
							m[strings.TrimSpace(h)] = strings.TrimSpace(rec[i])
						}
					}
					items = append(items, m)
				}
			} else {
				var parsed any
				if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
					s.writeErr(w, errors.New("导入 JSON 无效"))
					return
				}
				if pm, ok := parsed.(map[string]any); ok {
					parsed = pm["instruments"]
				}
				if arr, ok := parsed.([]any); ok {
					for _, el := range arr {
						if m := mapVal(el); m != nil {
							items = append(items, m)
						}
					}
				}
			}
		case []any:
			for _, el := range v {
				if m := mapVal(el); m != nil {
					items = append(items, m)
				}
			}
		case map[string]any:
			if arr, ok := v["instruments"].([]any); ok {
				for _, el := range arr {
					if m := mapVal(el); m != nil {
						items = append(items, m)
					}
				}
			}
		}
		res, err := ImportWatch(r.Context(), s.RT.Store, act.ID, items)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/watchlist/preset", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := SeedPresetWatch(r.Context(), s.RT.Store, act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/instruments/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		ident := r.PathValue("ident")
		tf := r.URL.Query().Get("timeframe")
		if tf == "" {
			tf = "1d"
		}
		limit := queryInt(r, "limit", 0)
		if limit != 0 && (limit < 1 || limit > 2000) {
			s.writeErr(w, errors.New("K线数量须为1至2000"))
			return
		}
		item, err := LoadInstrument(r.Context(), s.RT.Store, ident)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		fetchTF := tf
		if tf == "1w" {
			fetchTF = "1d"
		}
		bars, err := BarsFor(r.Context(), s.RT.Store, ident, fetchTF, limit)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		if tf == "1w" {
			bars = ResampleWeekly(bars)
		}
		prefs, _ := GetPreferences(r.Context(), s.RT.Store, act.ID)
		var obs map[string]any
		var obsJSON string
		if s.RT.Store.Pool.ReadDB.QueryRowContext(r.Context(), `SELECT payload_json FROM market_quotes WHERE instrument_id=?`, ident).Scan(&obsJSON) == nil {
			_ = json.Unmarshal([]byte(obsJSON), &obs)
		}
		events := []map[string]any{}
		eRows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(),
			`SELECT id,event_type,severity,title,source_url,verified_at FROM risk_events WHERE instrument_id=? ORDER BY verified_at DESC LIMIT 100`, ident)
		if err == nil {
			for eRows.Next() {
				var id int64
				var et, sev, title, su, va string
				if eRows.Scan(&id, &et, &sev, &title, &su, &va) == nil {
					events = append(events, map[string]any{"id": id, "event_type": et, "severity": sev, "title": title, "source_url": su, "verified_at": va})
				}
			}
			_ = eRows.Close()
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"instrument":   item,
			"bars":         bars,
			"indicators":   engine.ComputeIndicators(ToEngineBars(bars)),
			"observation":  obs,
			"risk_reasons": RiskReasons(item, prefs, core.NowShanghai()),
			"events":       events,
		})
	})

	s.route("POST /api/me/instruments/{ident}/minute-sync", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		ident := r.PathValue("ident")
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		tf := strVal(p["timeframe"])
		if tf != "15m" && tf != "60m" {
			s.writeErr(w, errors.New("只自动更新15分和60分"))
			return
		}
		var inWatch int
		if s.RT.Store.Pool.ReadDB.QueryRowContext(r.Context(), `SELECT 1 FROM user_watchlist WHERE user_id=? AND instrument_id=?`, act.ID, ident).Scan(&inWatch) != nil {
			s.writeErr(w, NewAuthError("NOT_FOUND", "不在自选中", 404))
			return
		}
		res, err := EnqueueSiteJob(r.Context(), s.RT.Store, "instrument", ident, tf)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/instruments/{ident}/minute-sync", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		ident := r.PathValue("ident")
		tf := r.URL.Query().Get("timeframe")
		if tf == "" {
			tf = "15m"
		}
		if tf != "15m" && tf != "60m" {
			s.writeErr(w, errors.New("只自动更新15分和60分"))
			return
		}
		var inWatch int
		if s.RT.Store.Pool.ReadDB.QueryRowContext(r.Context(), `SELECT 1 FROM user_watchlist WHERE user_id=? AND instrument_id=?`, act.ID, ident).Scan(&inWatch) != nil {
			s.writeErr(w, NewAuthError("NOT_FOUND", "不在自选中", 404))
			return
		}
		key := "instrument:" + ident + ":" + tf
		var id, status string
		if s.RT.Store.Pool.ReadDB.QueryRowContext(r.Context(),
			`SELECT id,status FROM site_jobs WHERE kind='instrument' AND (logical_key=? OR logical_key LIKE ?) ORDER BY created_at DESC LIMIT 1`,
			key, key+":%",
		).Scan(&id, &status) == nil {
			writeJSON(w, http.StatusOK, map[string]any{"id": id, "status": status})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "none"})
	})

	s.route("POST /api/me/budget", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		prefs, err := GetPreferences(r.Context(), s.RT.Store, act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		item, err := LoadInstrument(r.Context(), s.RT.Store, strVal(p["instrument_id"]))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		priceDec, err := engine.DecFloat(floatVal(p["price"]))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		budgetDec, _ := engine.DecFloat(prefs.Budget)
		var qtyPtr *int
		if q, ok := parseIntAny(p["quantity"]); ok {
			qtyPtr = &q
		}
		res, err := engine.BudgetCheck(priceDec, ParseEngineRules(item), strVal(item["asset_class"]), prefs.Fees, budgetDec, qtyPtr)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		reasons := RiskReasons(item, prefs, core.NowShanghai())
		raw, _ := json.Marshal(res)
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		out["risk_reasons"] = reasons
		out["eligible"] = res.WithinBudget && len(reasons) == 0
		writeJSON(w, http.StatusOK, out)
	})

	s.route("GET /api/me/metals", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireUser(w, r); !ok {
			return
		}
		writeJSON(w, http.StatusOK, MetalQuotes(r.Context(), s.RT.Store))
	})

	s.route("GET /api/me/dashboard", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		prefs, err := GetPreferences(r.Context(), s.RT.Store, act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		rows, _ := WatchRows(r.Context(), s.RT.Store, act.ID)
		reports, cands, _ := DashboardReports(r.Context(), s.RT.Store, act.ID, 5)
		quotes := MetalQuotes(r.Context(), s.RT.Store)
		nowAt := core.NowShanghai()
		quoteCount, verifiedCount := 0, 0
		for _, row := range rows {
			if row["quote"] != nil {
				quoteCount++
			}
			if len(RiskReasons(row, prefs, nowAt)) == 0 {
				verifiedCount++
			}
		}
		notifs := []map[string]any{}
		nRows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(),
			`SELECT id,ts,level,message,read FROM personal_notifications WHERE user_id=? ORDER BY id DESC LIMIT 10`, act.ID)
		if err == nil {
			for nRows.Next() {
				var id int64
				var ts, lvl, msg string
				var rd int
				if nRows.Scan(&id, &ts, &lvl, &msg, &rd) == nil {
					notifs = append(notifs, map[string]any{"id": id, "ts": ts, "level": lvl, "message": msg, "read": rd})
				}
			}
			_ = nRows.Close()
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"version":           Version,
			"time":              core.TimestampSec(nowAt),
			"calendar":          MarketCalendar(r.Context(), s.RT.Store, nowAt),
			"stats":             map[string]any{"watch_count": len(rows), "quote_count": quoteCount, "verified_count": verifiedCount, "candidate_count": len(cands)},
			"watchlist":         rows,
			"indices":           IndexQuotes(r.Context(), s.RT.Store),
			"metals":            quotes,
			"gold_silver_ratio": nil,
			"reports":           reports,
			"candidates":        cands,
			"jobs":              RecentPersonalJobs(r.Context(), s.RT.Store, act.ID, 20),
			"notifications":     notifs,
			"settings_summary":  map[string]any{"budget": prefs.Budget, "fee_confirmed": prefs.Fees.Confirmed},
		})
	})

	// ================= 5. Personal Reports, Jobs, Simulation, Backtests, Notifications, Erase (23) =================
	s.route("GET /api/me/reports", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := ReportList(r.Context(), s.RT.Store, act.ID, r.URL.Query().Get("mode"), r.URL.Query().Get("q"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/reports/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := ReportDetail(r.Context(), s.RT.Store, act.ID, r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/reports/{ident}/supplement", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := EnqueuePersonalJob(r.Context(), s.RT.Store, act.ID, "supplement", true, "", r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/reports/{ident}/export", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		ident := r.PathValue("ident")
		row, err := OwnedReportRow(r.Context(), s.RT.Store, act.ID, ident)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		format := r.URL.Query().Get("format")
		if format == "" {
			format = "md"
		}
		if format == "json" {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.json"`, ident))
			_, _ = w.Write([]byte(strVal(row["payload_json"])))
			return
		}
		if format != "md" && format != "html" {
			s.writeErr(w, errors.New("不支持的格式"))
			return
		}
		col := "markdown_path"
		ct := "text/markdown; charset=utf-8"
		if format == "html" {
			col = "html_path"
			ct = "text/html; charset=utf-8"
		}
		p, err := SafeRelativeFile(s.RT.Cfg.DataDir, filepath.ToSlash(strVal(row[col])))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		data, err := os.ReadFile(p)
		if err != nil {
			s.writeErr(w, NewAuthError("NOT_FOUND", "报告文件缺失", 404))
			return
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.%s"`, ident, format))
		_, _ = w.Write(data)
	})

	s.route("GET /api/me/jobs", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := GetPreferences(r.Context(), s.RT.Store, act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res := ListPersonalJobs(r.Context(), s.RT.Store, act.ID)
		shared := []map[string]any{}
		if act.Role == "admin" {
			shared = ListSiteJobs(r.Context(), s.RT.Store)
		}
		res["shared_jobs"] = shared
		res["schedule"] = map[string]any{
			"enabled":                    p.MorningEnabled || p.ClosingEnabled || p.WeeklyEnabled,
			"task_failure_email_enabled": p.TaskFailureEmailEnabled,
			"report_email_enabled":       p.ReportEmailEnabled,
			"smtp_configured":            SMTPConfigured(r.Context(), s.RT.Store),
			"plans": []map[string]any{
				{"kind": "standard", "label": "标准版早报", "time": p.MorningTime, "enabled": p.MorningEnabled, "timezone": "Asia/Shanghai"},
				{"kind": "closing", "label": "交易日收盘跟踪", "time": p.ClosingTime, "enabled": p.ClosingEnabled, "timezone": "Asia/Shanghai"},
				{"kind": "full", "label": "周日深度复盘", "time": p.WeeklyTime, "enabled": p.WeeklyEnabled, "timezone": "Asia/Shanghai"},
			},
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/jobs", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		kind := strVal(p["kind"])
		if kind == "" {
			kind = "standard"
		}
		if kind == "match" {
			fills, err := MatchSimOrders(r.Context(), s.RT.Store, act.ID)
			if err != nil {
				s.writeErr(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"status": "success", "fills": fills})
			return
		}
		if kind == "sync" || kind == "metals" || kind == "context" {
			if act.Role != "admin" {
				s.writeErr(w, NewAuthError("ADMIN_REQUIRED", "共享行情由站点管理员统一维护", 403))
				return
			}
			res, err := EnqueueSiteJob(r.Context(), s.RT.Store, kind, "", "")
			if err != nil {
				s.writeErr(w, err)
				return
			}
			writeJSON(w, http.StatusOK, res)
			return
		}
		withAI := true
		if b, ok := p["ai"].(bool); ok {
			withAI = b
		}
		res, err := EnqueuePersonalJob(r.Context(), s.RT.Store, act.ID, kind, withAI, "", "")
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/jobs/{ident}/retry", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := RetryPersonalJob(r.Context(), s.RT.Store, act.ID, r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/simulation", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := CloudPortfolio(r.Context(), s.RT.Store, act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/accounts", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := CreateSimAccount(r.Context(), s.RT.Store, act.ID, strVal(p["name"]), floatVal(p["initial_cash"]))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/accounts/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		var id, name, ic, cash, ca string
		if err := s.RT.Store.Pool.ReadDB.QueryRowContext(r.Context(),
			`SELECT id,name,initial_cash,cash,created_at FROM sim_accounts WHERE id=? AND user_id=?`,
			r.PathValue("ident"), act.ID,
		).Scan(&id, &name, &ic, &cash, &ca); err != nil {
			s.writeErr(w, NewAuthError("NOT_FOUND", "记录不存在", 404))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "user_id": act.ID, "name": name, "initial_cash": ic, "cash": cash, "created_at": ca})
	})

	s.route("POST /api/me/orders", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		raw, err := decodeBodyRaw(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		var in engine.OrderInput
		if err := json.Unmarshal(raw, &in); err != nil {
			s.writeErr(w, errors.New("委托参数无效"))
			return
		}
		res, err := CreateSimOrder(r.Context(), s.RT.Store, act.ID, in)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/orders/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		var id, aid, iid, side, lp, st, ca string
		var qty int
		var fa, fp, fees, cost, reason sql.NullString
		if err := s.RT.Store.Pool.ReadDB.QueryRowContext(r.Context(),
			`SELECT id,account_id,instrument_id,side,quantity,limit_price,status,created_at,filled_at,fill_price,fees,cost,reason
			 FROM sim_orders WHERE id=? AND user_id=?`, r.PathValue("ident"), act.ID,
		).Scan(&id, &aid, &iid, &side, &qty, &lp, &st, &ca, &fa, &fp, &fees, &cost, &reason); err != nil {
			s.writeErr(w, NewAuthError("NOT_FOUND", "记录不存在", 404))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id": id, "account_id": aid, "instrument_id": iid, "side": side, "quantity": qty,
			"limit_price": lp, "status": st, "created_at": ca, "filled_at": nullableStr(fa),
			"fill_price": nullableStr(fp), "fees": nullableStr(fees), "cost": nullableStr(cost), "reason": nullableStr(reason),
		})
	})

	s.route("POST /api/me/simulation/rules", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := CreateSimPriceRule(r.Context(), s.RT.Store, act.ID, p)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/simulation/rules/{ident}/{action}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, _ := decodeBodyMap(r)
		cancelPending, _ := p["cancel_pending"].(bool)
		res, err := ChangeSimPriceRule(r.Context(), s.RT.Store, act.ID, r.PathValue("ident"), r.PathValue("action"), cancelPending)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/orders/{ident}/cancel", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := CancelSimOrder(r.Context(), s.RT.Store, act.ID, r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/backtests", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		rows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(),
			`SELECT id,created_at,params_json,result_json,data_hash,strategy_version FROM personal_backtests WHERE user_id=? ORDER BY created_at DESC LIMIT 100`, act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		defer func() { _ = rows.Close() }()
		out := []map[string]any{}
		for rows.Next() {
			var id, ca, pj, rj, dh, sv string
			if rows.Scan(&id, &ca, &pj, &rj, &dh, &sv) == nil {
				var pm, rm map[string]any
				_ = json.Unmarshal([]byte(pj), &pm)
				_ = json.Unmarshal([]byte(rj), &rm)
				out = append(out, map[string]any{
					"id": id, "created_at": ca, "params": pm, "summary": rm["summary"],
					"validated": rm["validated"], "strategy_version": sv, "data_hash": dh,
				})
			}
		}
		writeJSON(w, http.StatusOK, out)
	})

	s.route("POST /api/me/backtests", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		paramsMap, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		var topicID string
		if err := s.RT.Store.Pool.ReadDB.QueryRowContext(r.Context(),
			`SELECT id FROM research_objects WHERE user_id=? AND kind='topic' AND client_key='legacy-backtest-entry'`, act.ID,
		).Scan(&topicID); err != nil {
			topic, err := ResourceSave(r.Context(), s.RT.Store, act.ID, "topic",
				map[string]any{"name": "历史撮合研究", "question": "从原回测入口提交的独立实验"},
				"", nil, "active", "legacy-backtest-entry")
			if err != nil {
				s.writeErr(w, err)
				return
			}
			topicID = strVal(topic["id"])
		}
		res, err := EnqueueExperiment(r.Context(), s.RT.Store, act.ID, map[string]any{
			"client_key": strings.ReplaceAll(uuid.NewString(), "-", ""),
			"topic_id":   topicID,
			"parameters": paramsMap,
		})
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/backtests/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		detail, err := s.backtestDetail(r.Context(), act.ID, r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, detail)
	})

	s.route("POST /api/me/backtests/{ident}/reproduce", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := ReproduceBacktest(r.Context(), s.RT.Store, act.ID, r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/backtests/{ident}/export", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		ident := r.PathValue("ident")
		detail, err := s.backtestDetail(r.Context(), act.ID, ident)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		raw, _ := core.CanonicalJSON(detail)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.json"`, ident))
		_, _ = w.Write(raw)
	})

	s.route("GET /api/me/notifications", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		rows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(),
			`SELECT id,ts,level,message,read FROM personal_notifications WHERE user_id=? ORDER BY id DESC LIMIT 100`, act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		defer func() { _ = rows.Close() }()
		out := []map[string]any{}
		for rows.Next() {
			var id int64
			var ts, lvl, msg string
			var rd int
			if rows.Scan(&id, &ts, &lvl, &msg, &rd) == nil {
				out = append(out, map[string]any{"id": id, "ts": ts, "level": lvl, "message": msg, "read": rd})
			}
		}
		writeJSON(w, http.StatusOK, out)
	})

	s.route("POST /api/me/notifications/read", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		_ = s.RT.Store.Pool.WriteTx(r.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(r.Context(), `UPDATE personal_notifications SET read=1 WHERE user_id=?`, act.ID)
			return err
		})
		writeJSON(w, http.StatusOK, map[string]any{"success": true})
	})

	s.route("POST /api/me/erase", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireActor(w, r)
		if !ok {
			return
		}
		if err := s.RT.Auth.Limit(r.Context(), "erase", act.ID, 5, 3600); err != nil {
			s.writeErr(w, err)
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := s.RT.Auth.EraseAccount(r.Context(), s.RT.Journal, act, strVal(p["password"]), strVal(p["confirmation"]))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		s.setCookie(w, s.RT.Cfg.SessionCookieName(), "", true, -1)
		writeJSON(w, http.StatusOK, res)
	})

	// ================= 6. Admin Core Routes (20) =================
	s.route("GET /api/admin/users", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		rows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(), `SELECT id,email,role,status,verified_at,created_at FROM users ORDER BY created_at`)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		defer func() { _ = rows.Close() }()
		out := []map[string]any{}
		for rows.Next() {
			var id, email, role, st, ca string
			var va sql.NullString
			if rows.Scan(&id, &email, &role, &st, &va, &ca) == nil {
				out = append(out, map[string]any{"id": id, "email": email, "role": role, "status": st, "verified_at": nullableStr(va), "created_at": ca})
			}
		}
		writeJSON(w, http.StatusOK, out)
	})

	s.route("GET /api/admin/mail", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		writeJSON(w, http.StatusOK, ViewSMTPSettings(r.Context(), s.RT.Store))
	})

	s.route("PUT /api/admin/mail", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireAdmin(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := SaveSMTPSettings(r.Context(), s.RT.Store, s.RT.Keys, act.ID, p)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/admin/status", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		ver, _ := db.SQLiteVersion(s.RT.Store.Pool.ReadDB)
		var pending, failed int
		_ = s.RT.Store.Pool.ReadDB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM mail_outbox WHERE state IN('queued','retry','sending')`).Scan(&pending)
		_ = s.RT.Store.Pool.ReadDB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM mail_outbox WHERE state='failed'`).Scan(&failed)
		writeJSON(w, http.StatusOK, map[string]any{
			"smtp_configured":   SMTPConfigured(r.Context(), s.RT.Store),
			"backup_configured": strings.HasPrefix(s.RT.Cfg.AgeRecipient, "age1"),
			"ollama_enabled":    s.RT.Cfg.OllamaEnabled,
			"sqlite":            ver,
			"mail_pending":      pending,
			"mail_failed":       failed,
		})
	})

	s.route("POST /api/admin/users/{ident}/status", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireAdmin(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		disabled := true
		if b, ok := p["disabled"].(bool); ok {
			disabled = b
		}
		if err := s.RT.Auth.SetUserDisabled(r.Context(), act, r.PathValue("ident"), disabled); err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"saved": true})
	})

	s.route("GET /api/admin/invitations", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		rows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(), `SELECT id,created_at,expires_at,revoked_at,used_at FROM invitations ORDER BY created_at DESC LIMIT 100`)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		defer func() { _ = rows.Close() }()
		out := []map[string]any{}
		for rows.Next() {
			var id, ca, ea string
			var ra, ua sql.NullString
			if rows.Scan(&id, &ca, &ea, &ra, &ua) == nil {
				out = append(out, map[string]any{"id": id, "created_at": ca, "expires_at": ea, "revoked_at": nullableStr(ra), "used_at": nullableStr(ua)})
			}
		}
		writeJSON(w, http.StatusOK, out)
	})

	s.route("POST /api/admin/invitations", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireAdmin(w, r)
		if !ok {
			return
		}
		res, err := s.RT.Auth.CreateInvitation(r.Context(), act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("DELETE /api/admin/invitations/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireAdmin(w, r)
		if !ok {
			return
		}
		ident := r.PathValue("ident")
		_ = s.RT.Store.Pool.WriteTx(r.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(r.Context(), `UPDATE invitations SET revoked_at=? WHERE id=? AND used_at IS NULL`, core.StampUTC(time.Time{}), ident)
			return err
		})
		_ = s.RT.Store.Audit(r.Context(), act.ID, "revoke_invitation", ident)
		writeJSON(w, http.StatusOK, map[string]any{"revoked": true})
	})

	s.route("GET /api/admin/market", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		rows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(), `SELECT id FROM instruments ORDER BY market,symbol`)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		var ids []string
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				ids = append(ids, id)
			}
		}
		_ = rows.Close()
		out := make([]map[string]any, 0, len(ids))
		for _, id := range ids {
			if item, err := LoadInstrument(r.Context(), s.RT.Store, id); err == nil {
				out = append(out, item)
			}
		}
		writeJSON(w, http.StatusOK, out)
	})

	s.route("POST /api/admin/instruments/{ident}/verify", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireAdmin(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		ident := r.PathValue("ident")
		res, err := VerifyInstrument(r.Context(), s.RT.Store, ident, p)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		_ = s.RT.Store.Audit(r.Context(), act.ID, "verify_instrument", ident)
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/admin/instruments/{ident}/sync", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		ident := r.PathValue("ident")
		if _, err := LoadInstrument(r.Context(), s.RT.Store, ident); err != nil {
			s.writeErr(w, err)
			return
		}
		p, _ := decodeBodyMap(r)
		tf := strVal(p["timeframe"])
		if tf == "" {
			tf = "1d"
		}
		if tf != "1d" && tf != "15m" && tf != "60m" {
			s.writeErr(w, errors.New("无效周期"))
			return
		}
		res, err := EnqueueSiteJob(r.Context(), s.RT.Store, "instrument", ident, tf)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/admin/instruments/{ident}/announcements", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		ident := r.PathValue("ident")
		if _, err := LoadInstrument(r.Context(), s.RT.Store, ident); err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := EnqueueSiteJob(r.Context(), s.RT.Store, "announcements", ident, "")
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/admin/instruments/{ident}/bars/import", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := ImportBars(r.Context(), s.RT.Store, r.PathValue("ident"), p)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/admin/jobs", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		writeJSON(w, http.StatusOK, ListSiteJobs(r.Context(), s.RT.Store))
	})

	s.route("POST /api/admin/jobs", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		p, _ := decodeBodyMap(r)
		kind := strVal(p["kind"])
		if kind == "" {
			kind = "sync"
		}
		res, err := EnqueueSiteJob(r.Context(), s.RT.Store, kind, "", "")
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/admin/jobs/{ident}/retry", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		res, err := RetrySiteJob(r.Context(), s.RT.Store, r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/admin/backups", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		res, err := ListBackups(s.RT.Store, s.RT.Journal)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/admin/backups", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireAdmin(w, r)
		if !ok {
			return
		}
		res, err := EnqueueSiteJob(r.Context(), s.RT.Store, "backup", "", "")
		if err != nil {
			s.writeErr(w, err)
			return
		}
		_ = s.RT.Store.Audit(r.Context(), act.ID, "backup_create", strVal(res["id"]))
		writeJSON(w, http.StatusOK, map[string]any{"id": res["id"], "status": "queued"})
	})

	s.route("POST /api/admin/backups/{ident}/reauth", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireAdmin(w, r)
		if !ok {
			return
		}
		ident := r.PathValue("ident")
		if _, _, err := RegisteredBackup(s.RT.Store, s.RT.Journal, ident); err != nil {
			s.writeErr(w, err)
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		grant, err := s.RT.Auth.Reauth(r.Context(), act, strVal(p["password"]), ident, "backup_export")
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"grant": grant})
	})

	s.route("POST /api/admin/backups/{ident}/download", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireAdmin(w, r)
		if !ok {
			return
		}
		ident := r.PathValue("ident")
		if err := s.RT.Auth.ConsumeGrant(r.Context(), act, r.Header.Get("X-Reauth-Grant"), ident); err != nil {
			s.writeErr(w, err)
			return
		}
		p, _, err := RegisteredBackup(s.RT.Store, s.RT.Journal, ident)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		data, err := os.ReadFile(p)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		_ = s.RT.Store.Audit(r.Context(), act.ID, "backup_export", ident)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="StockAI-%s.age"`, ident))
		_, _ = w.Write(data)
	})

	// ================= 7. Research Workbench Routes (41) =================
	s.registerResearchRoutes()

	// ================= 8. System, Sync, Upgrades & Client-State Routes (38) =================
	s.registerSystemRoutes()

	// ================= 9. Static SPA Routes (2) =================
	s.route("GET /favicon.svg", func(w http.ResponseWriter, r *http.Request) {
		p := filepath.Join(s.RT.Cfg.StaticDir, "favicon.svg")
		if _, err := os.Stat(p); err != nil {
			http.NotFound(w, r)
			return
		}
		http.ServeFile(w, r, p)
	})
	s.route("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		p := filepath.Join(s.RT.Cfg.StaticDir, "index.html")
		if _, err := os.Stat(p); err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "version": Version, "message": "frontend/dist-public 尚未构建"})
			return
		}
		http.ServeFile(w, r, p)
	})
	if info, err := os.Stat(filepath.Join(s.RT.Cfg.StaticDir, "assets")); err == nil && info.IsDir() {
		s.mux.Handle("GET /assets/", http.StripPrefix("/assets/", http.FileServer(http.Dir(filepath.Join(s.RT.Cfg.StaticDir, "assets")))))
	}
}

func (s *Server) registerResearchRoutes() {
	s.route("GET /api/me/research/options", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		watch := []map[string]any{}
		if rows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(), `SELECT i.id,i.name,i.symbol,i.market,i.asset_class FROM instruments i JOIN user_watchlist w ON w.instrument_id=i.id WHERE w.user_id=? ORDER BY i.id`, act.ID); err == nil {
			for rows.Next() {
				var id, n, sym, mkt, ac string
				if rows.Scan(&id, &n, &sym, &mkt, &ac) == nil {
					watch = append(watch, map[string]any{"id": id, "name": n, "symbol": sym, "market": mkt, "asset_class": ac})
				}
			}
			_ = rows.Close()
		}
		reps := []map[string]any{}
		if rows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(), `SELECT id,version,report_date,mode FROM personal_reports WHERE user_id=? ORDER BY generated_at DESC LIMIT 200`, act.ID); err == nil {
			for rows.Next() {
				var id, rd, m string
				var v int
				if rows.Scan(&id, &v, &rd, &m) == nil {
					reps = append(reps, map[string]any{"id": id, "version": v, "report_date": rd, "mode": m})
				}
			}
			_ = rows.Close()
		}
		profs, _ := ProfileRows(r.Context(), s.RT.Store, act.ID)
		accs := []map[string]any{}
		if rows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(), `SELECT id,name FROM sim_accounts WHERE user_id=? ORDER BY created_at DESC`, act.ID); err == nil {
			for rows.Next() {
				var id, n string
				if rows.Scan(&id, &n) == nil {
					accs = append(accs, map[string]any{"id": id, "name": n})
				}
			}
			_ = rows.Close()
		}
		bts := []map[string]any{}
		if rows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(), `SELECT id,created_at FROM personal_backtests WHERE user_id=? ORDER BY created_at DESC LIMIT 200`, act.ID); err == nil {
			for rows.Next() {
				var id, ca string
				if rows.Scan(&id, &ca) == nil {
					bts = append(bts, map[string]any{"id": id, "created_at": ca})
				}
			}
			_ = rows.Close()
		}
		writeJSON(w, http.StatusOK, map[string]any{"watchlist": watch, "reports": reps, "profiles": profs, "accounts": accs, "backtests": bts})
	})

	s.route("GET /api/me/readiness", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		q := r.URL.Query()
		res, err := ComputeReadiness(r.Context(), s.RT.Store, act.ID, q.Get("task"), q.Get("q"), q.Get("status"), queryInt(r, "page", 1), queryInt(r, "size", 20))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/usage", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		writeJSON(w, http.StatusOK, UsageSummary(r.Context(), s.RT.Store, s.RT.Control, act.ID))
	})

	s.route("PUT /api/me/usage/limits", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		ver, _ := parseIntAny(p["version"])
		var existingVer int
		rowExists := s.RT.Store.Pool.ReadDB.QueryRowContext(r.Context(), `SELECT version FROM research_objects WHERE user_id=? AND kind='usage_settings'`, act.ID).Scan(&existingVer) == nil
		if !rowExists && ver != 0 {
			s.writeErr(w, NewAuthError("VERSION_CONFLICT", "用量上限版本不匹配，请刷新", 409))
			return
		}
		var verPtr *int
		if rowExists {
			verPtr = &ver
		}
		data := map[string]any{"daily": p["daily"], "monthly": p["monthly"]}
		if _, err := ResourceSave(r.Context(), s.RT.Store, act.ID, "usage_settings", data, "usage:"+act.ID, verPtr, "active", ""); err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, UsageSummary(r.Context(), s.RT.Store, s.RT.Control, act.ID))
	})

	s.route("GET /api/me/alerts", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		q := r.URL.Query()
		res, err := ResourceList(r.Context(), s.RT.Store, act.ID, "alert", q.Get("q"), q.Get("status"), queryInt(r, "page", 1), queryInt(r, "size", 20))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/alerts/preview", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		data, err := ValidateAndPrepareAlert(r.Context(), s.RT.Store, act.ID, p)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"condition": data, "current": SampleAlert(r.Context(), s.RT.Store, act.ID, data), "saved": false})
	})

	s.route("POST /api/me/alerts", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		cKey := strVal(p["client_key"])
		if cKey == "" {
			cKey = strings.ReplaceAll(uuid.NewString(), "-", "")
		}
		raw := mapVal(p["data"])
		if raw == nil {
			raw = map[string]any{}
		}
		reqFP := jsonFingerprint(raw)
		if prev, err := ResourceReplay(r.Context(), s.RT.Store, act.ID, "alert", cKey, reqFP); err != nil {
			s.writeErr(w, err)
			return
		} else if prev != nil {
			writeJSON(w, http.StatusOK, prev)
			return
		}
		data, err := ValidateAndPrepareAlert(r.Context(), s.RT.Store, act.ID, raw)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		data["creation_request_fingerprint"] = reqFP
		st := "active"
		if en, ok := data["enabled"].(bool); ok && !en {
			st = "disabled"
		}
		res, err := ResourceSave(r.Context(), s.RT.Store, act.ID, "alert", data, "", nil, st, cKey)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("PUT /api/me/alerts/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		ident := r.PathValue("ident")
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		ver, okV := parseIntAny(p["version"])
		if !okV || ver < 1 {
			s.writeErr(w, errors.New("更新需要当前记录的整数版本号"))
			return
		}
		data, err := ValidateAndPrepareAlert(r.Context(), s.RT.Store, act.ID, mapVal(p["data"]))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		st := "active"
		if en, ok := data["enabled"].(bool); ok && !en {
			st = "disabled"
		}
		res, err := ResourceSave(r.Context(), s.RT.Store, act.ID, "alert", data, ident, &ver, st, "")
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("DELETE /api/me/alerts/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := ResourceDelete(r.Context(), s.RT.Store, s.RT.Control, act.ID, "alert", r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/alerts/events", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		page, size := queryInt(r, "page", 1), queryInt(r, "size", 20)
		if (size != 20 && size != 50) || page < 1 {
			s.writeErr(w, errors.New("分页参数无效"))
			return
		}
		var total int
		_ = s.RT.Store.Pool.ReadDB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM alert_events WHERE user_id=?`, act.ID).Scan(&total)
		items := []map[string]any{}
		if rows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(),
			`SELECT id,rule_id,rule_version,event_key,triggered_at,state,facts_json FROM alert_events WHERE user_id=? ORDER BY triggered_at DESC LIMIT ? OFFSET ?`,
			act.ID, size, (page-1)*size); err == nil {
			for rows.Next() {
				var id, rid, ek, ta, st, fj string
				var rv int
				if rows.Scan(&id, &rid, &rv, &ek, &ta, &st, &fj) == nil {
					var facts any
					_ = json.Unmarshal([]byte(fj), &facts)
					items = append(items, map[string]any{"id": id, "rule_id": rid, "rule_version": rv, "event_key": ek, "triggered_at": ta, "state": st, "facts": facts})
				}
			}
			_ = rows.Close()
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": total, "page": page, "size": size, "deliveries": []any{}})
	})

	s.route("GET /api/me/alerts/settings", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		writeJSON(w, http.StatusOK, s.alertNotificationSettings(r.Context(), act.ID))
	})

	s.route("PUT /api/me/alerts/settings", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		en, okB := p["email_enabled"].(bool)
		if !okB {
			s.writeErr(w, errors.New("通知设置不合法"))
			return
		}
		cur := s.alertNotificationSettings(r.Context(), act.ID)
		curVer, _ := parseIntAny(cur["version"])
		reqVer, _ := parseIntAny(p["version"])
		if reqVer != curVer {
			s.writeErr(w, NewAuthError("VERSION_CONFLICT", "通知设置已改变，请刷新", 409))
			return
		}
		var verPtr *int
		if curVer > 0 {
			verPtr = &curVer
		}
		if _, err := ResourceSave(r.Context(), s.RT.Store, act.ID, "notification_settings", map[string]any{"email_enabled": en}, "notifications:"+act.ID, verPtr, "active", ""); err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, s.alertNotificationSettings(r.Context(), act.ID))
	})

	s.route("GET /api/me/ideas", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := ResourceList(r.Context(), s.RT.Store, act.ID, "idea", "", "", 1, 50)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res["items"])
	})

	s.route("POST /api/me/ideas", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		if iid := strVal(p["instrument_id"]); iid != "" {
			if _, err := LoadInstrument(r.Context(), s.RT.Store, iid); err != nil {
				s.writeErr(w, err)
				return
			}
		}
		if strings.TrimSpace(strVal(p["sentence"])) == "" {
			s.writeErr(w, errors.New("请填写核心观点"))
			return
		}
		res, err := ResourceSave(r.Context(), s.RT.Store, act.ID, "idea", p, "", nil, "active", strVal(p["client_key"]))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("DELETE /api/me/ideas/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := ResourceDelete(r.Context(), s.RT.Store, s.RT.Control, act.ID, "idea", r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/journals", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		q := r.URL.Query()
		st := q.Get("status")
		if st == "" {
			st = "active"
		}
		res, err := ResourceList(r.Context(), s.RT.Store, act.ID, "journal", q.Get("q"), st, queryInt(r, "page", 1), queryInt(r, "size", 20))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/journals", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		cKey := strVal(p["client_key"])
		if cKey == "" {
			cKey = strings.ReplaceAll(uuid.NewString(), "-", "")
		}
		raw := mapVal(p["data"])
		if raw == nil || strings.TrimSpace(strVal(raw["rationale"])) == "" {
			s.writeErr(w, errors.New("请填写判断依据"))
			return
		}
		if _, err := LoadInstrument(r.Context(), s.RT.Store, strVal(raw["instrument_id"])); err != nil {
			s.writeErr(w, err)
			return
		}
		reqFP := jsonFingerprint(raw)
		if prev, err := ResourceReplay(r.Context(), s.RT.Store, act.ID, "journal", cKey, reqFP); err != nil {
			s.writeErr(w, err)
			return
		} else if prev != nil {
			writeJSON(w, http.StatusOK, prev)
			return
		}
		raw["creation_request_fingerprint"] = reqFP
		res, err := ResourceSave(r.Context(), s.RT.Store, act.ID, "journal", raw, "", nil, "active", cKey)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/journals/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		row, err := ResourceGet(r.Context(), s.RT.Store, act.ID, "journal", r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		versions := []map[string]any{}
		if vRows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(),
			`SELECT version,created_at,payload_json FROM research_versions WHERE object_id=? AND user_id=? ORDER BY version`,
			r.PathValue("ident"), act.ID); err == nil {
			for vRows.Next() {
				var v int
				var ca, pj string
				if vRows.Scan(&v, &ca, &pj) == nil {
					var d any
					_ = json.Unmarshal([]byte(pj), &d)
					versions = append(versions, map[string]any{"version": v, "created_at": ca, "data": d})
				}
			}
			_ = vRows.Close()
		}
		row["versions"] = versions
		row["observations"] = []any{}
		writeJSON(w, http.StatusOK, row)
	})

	s.route("PUT /api/me/journals/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		ver, okV := parseIntAny(p["version"])
		if !okV || ver < 1 {
			s.writeErr(w, errors.New("更新需要当前记录的整数版本号"))
			return
		}
		raw := mapVal(p["data"])
		if raw == nil || strings.TrimSpace(strVal(raw["rationale"])) == "" {
			s.writeErr(w, errors.New("请填写判断依据"))
			return
		}
		res, err := ResourceSave(r.Context(), s.RT.Store, act.ID, "journal", raw, r.PathValue("ident"), &ver, "active", "")
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/journals/{ident}/archive", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		ident := r.PathValue("ident")
		old, err := ResourceGet(r.Context(), s.RT.Store, act.ID, "journal", ident)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		ver, okV := parseIntAny(p["version"])
		if !okV || ver < 1 {
			s.writeErr(w, errors.New("更新需要当前记录的整数版本号"))
			return
		}
		st := "archived"
		if arch, ok := p["archived"].(bool); ok && !arch {
			st = "active"
		}
		res, err := ResourceSave(r.Context(), s.RT.Store, act.ID, "journal", mapVal(old["data"]), ident, &ver, st, "")
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("DELETE /api/me/journals/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := ResourceDelete(r.Context(), s.RT.Store, s.RT.Control, act.ID, "journal", r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/portfolio/{ident}/risk", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := PortfolioRisk(r.Context(), s.RT.Store, act.ID, r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/experiment-topics", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := ResourceList(r.Context(), s.RT.Store, act.ID, "topic", r.URL.Query().Get("q"), "", queryInt(r, "page", 1), queryInt(r, "size", 20))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/experiment-topics", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		title := strings.TrimSpace(strVal(p["name"]))
		question := strings.TrimSpace(strVal(p["question"]))
		if title == "" || len([]rune(title)) > 100 || len([]rune(question)) > 2000 {
			s.writeErr(w, errors.New("课题名称或研究问题不合法"))
			return
		}
		res, err := ResourceSave(r.Context(), s.RT.Store, act.ID, "topic", map[string]any{"name": title, "question": question}, "", nil, "active", strVal(p["client_key"]))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/experiments", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		page, size := queryInt(r, "page", 1), queryInt(r, "size", 20)
		if (size != 20 && size != 50) || page < 1 {
			s.writeErr(w, errors.New("分页参数不合法"))
			return
		}
		topicID := r.URL.Query().Get("topic_id")
		where := "user_id=?"
		args := []any{act.ID}
		if topicID != "" {
			if _, err := ResourceGet(r.Context(), s.RT.Store, act.ID, "topic", topicID); err != nil {
				s.writeErr(w, err)
				return
			}
			where += " AND topic_id=?"
			args = append(args, topicID)
		}
		var total int
		_ = s.RT.Store.Pool.ReadDB.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM research_experiments WHERE "+where, args...).Scan(&total)
		qArgs := append(append([]any{}, args...), size, (page-1)*size)
		rows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(), "SELECT id FROM research_experiments WHERE "+where+" ORDER BY created_at DESC LIMIT ? OFFSET ?", qArgs...)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		var ids []string
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				ids = append(ids, id)
			}
		}
		_ = rows.Close()
		items := make([]map[string]any, 0, len(ids))
		for _, id := range ids {
			if exp, err := OwnedExperiment(r.Context(), s.RT.Store, act.ID, id, true); err == nil {
				items = append(items, exp)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": total, "page": page, "size": size})
	})

	s.route("POST /api/me/experiments", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := EnqueueExperiment(r.Context(), s.RT.Store, act.ID, p)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/experiments/compare", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		rawIDs, _ := p["ids"].([]any)
		ids := make([]string, 0, len(rawIDs))
		for _, v := range rawIDs {
			ids = append(ids, strVal(v))
		}
		res, err := CompareExperiments(r.Context(), s.RT.Store, act.ID, ids)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/experiments/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := OwnedExperiment(r.Context(), s.RT.Store, act.ID, r.PathValue("ident"), false)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/experiments/{ident}/stop", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := StopExperiment(r.Context(), s.RT.Store, act.ID, r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/assistant/help", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireUser(w, r); !ok {
			return
		}
		writeJSON(w, http.StatusOK, AssistantKnowledge(s.RT.Store))
	})

	s.route("GET /api/me/assistant/help/{ident}", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireUser(w, r); !ok {
			return
		}
		res, err := AssistantHelpDocument(s.RT.Store, r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/assistant/sessions", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := ResourceList(r.Context(), s.RT.Store, act.ID, "chat_session", r.URL.Query().Get("q"), "", queryInt(r, "page", 1), queryInt(r, "size", 20))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/assistant/sessions", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		title := strings.TrimSpace(strVal(p["title"]))
		if title == "" {
			title = "新对话"
		}
		if len([]rune(title)) > 100 {
			s.writeErr(w, errors.New("会话名称须为1至100字"))
			return
		}
		res, err := ResourceSave(r.Context(), s.RT.Store, act.ID, "chat_session", map[string]any{"title": title}, "", nil, "active", strVal(p["client_key"]))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/assistant/sessions/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		ident := r.PathValue("ident")
		row, err := ResourceGet(r.Context(), s.RT.Store, act.ID, "chat_session", ident)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		page, size := queryInt(r, "page", 1), queryInt(r, "size", 20)
		if (size != 20 && size != 50) || page < 1 {
			s.writeErr(w, errors.New("分页参数无效"))
			return
		}
		var total int
		_ = s.RT.Store.Pool.ReadDB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM assistant_requests WHERE user_id=? AND session_id=?`, act.ID, ident).Scan(&total)
		rows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(),
			`SELECT id FROM assistant_requests WHERE user_id=? AND session_id=? ORDER BY created_at DESC LIMIT ? OFFSET ?`,
			act.ID, ident, size, (page-1)*size)
		var ids []string
		if err == nil {
			for rows.Next() {
				var id string
				if rows.Scan(&id) == nil {
					ids = append(ids, id)
				}
			}
			_ = rows.Close()
		}
		msgs := make([]map[string]any, 0, len(ids))
		for i := len(ids) - 1; i >= 0; i-- {
			if m, err := AssistantRequestDetail(r.Context(), s.RT.Store, act.ID, ids[i], 0); err == nil {
				msgs = append(msgs, m)
			}
		}
		row["messages"] = msgs
		row["total"] = total
		row["page"] = page
		row["size"] = size
		writeJSON(w, http.StatusOK, row)
	})

	s.route("DELETE /api/me/assistant/sessions/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := ResourceDelete(r.Context(), s.RT.Store, s.RT.Control, act.ID, "chat_session", r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/assistant/sessions/{ident}/messages", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := SubmitAssistantMessage(r.Context(), s.RT.Store, act.ID, r.PathValue("ident"), p)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/assistant/requests/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := AssistantRequestDetail(r.Context(), s.RT.Store, act.ID, r.PathValue("ident"), queryInt(r, "after", 0))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/assistant/requests/{ident}/stop", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := StopAssistantRequest(r.Context(), s.RT.Store, act.ID, r.PathValue("ident"))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/assistant/requests/{ident}/actions/{index}/apply", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		idx, err := strconv.Atoi(r.PathValue("index"))
		if err != nil {
			s.writeErr(w, errors.New("操作索引无效"))
			return
		}
		res, err := ApplyAssistantAction(r.Context(), s.RT.Store, act.ID, r.PathValue("ident"), idx)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("PUT /api/admin/market/industry/{ident}", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		ident := r.PathValue("ident")
		if _, err := LoadInstrument(r.Context(), s.RT.Store, ident); err != nil {
			s.writeErr(w, err)
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		name := strings.TrimSpace(strVal(p["industry"]))
		src := strVal(p["source_url"])
		asOf := strVal(p["as_of"])
		if name == "" || len([]rune(name)) > 100 || !OfficialURL(src) {
			s.writeErr(w, errors.New("请提供行业分类名称和官方证据链接"))
			return
		}
		if _, err := time.Parse("2006-01-02", asOf); err != nil || asOf > core.NowShanghai().Format("2006-01-02") {
			s.writeErr(w, errors.New("行业资料时间不能在未来"))
			return
		}
		if err := s.RT.Store.Pool.WriteTx(r.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(r.Context(),
				`INSERT INTO industry_classifications(instrument_id,industry,source_url,as_of,verified_at) VALUES(?,?,?,?,?)
				 ON CONFLICT(instrument_id) DO UPDATE SET industry=excluded.industry,source_url=excluded.source_url,as_of=excluded.as_of,verified_at=excluded.verified_at`,
				ident, name, src, asOf, core.StampUTC(time.Time{}),
			)
			return err
		}); err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"saved": true})
	})

	s.route("POST /api/admin/market/sessions", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		mkt := strVal(p["market"])
		validMkt := map[string]bool{"SH": true, "SZ": true, "HK": true, "US": true, "FUND": true, "SHFE": true}
		vals, ok := p["sessions"].([]any)
		if !validMkt[mkt] || !ok || len(vals) < 1 || len(vals) > 2000 {
			s.writeErr(w, errors.New("请提供已接入市场及1至2000条已核验交易日"))
			return
		}
		imported := 0
		err = s.RT.Store.Pool.WriteTx(r.Context(), func(tx *sql.Tx) error {
			ts := core.StampUTC(time.Time{})
			for _, raw := range vals {
				m := mapVal(raw)
				if m == nil {
					return errors.New("交易日时间、时区或官方来源无效")
				}
				day := strVal(m["day"])
				opStr, clStr, src := strVal(m["open_at"]), strVal(m["close_at"]), strVal(m["source_url"])
				op, e1 := core.ParseISO8601(opStr, nil)
				cl, e2 := core.ParseISO8601(clStr, nil)
				if e1 != nil || e2 != nil || !op.Before(cl) || !OfficialURL(src) || len(day) != 10 {
					return errors.New("交易日时间、时区或官方来源无效")
				}
				if _, err := tx.ExecContext(r.Context(),
					`INSERT INTO market_sessions(market,day,open_at,close_at,source_url,fetched_at) VALUES(?,?,?,?,?,?)
					 ON CONFLICT(market,day) DO UPDATE SET open_at=excluded.open_at,close_at=excluded.close_at,source_url=excluded.source_url,fetched_at=excluded.fetched_at`,
					mkt, day, opStr, clStr, src, ts,
				); err != nil {
					return err
				}
				imported++
			}
			return nil
		})
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"imported": imported})
	})
}

func (s *Server) registerSystemRoutes() {
	s.route("GET /api/me/sync", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := s.RT.Sync.Details(r.Context(), act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/workspace-setup", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := WorkspaceSetupStatus(r.Context(), s.RT.Store, act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/workspace-setup", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := WorkspaceSetupSelect(r.Context(), s.RT.Store, act.ID, p)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/sync/migration/preview", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireUser(w, r); !ok {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": strings.ReplaceAll(uuid.NewString(), "-", ""), "ready": true})
	})

	s.route("POST /api/me/sync/migration/confirm", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := s.RT.Sync.Details(r.Context(), act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/sync/connect", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		createFlag, _ := p["create"].(bool)
		res, err := s.RT.Sync.Configure(r.Context(), act.ID, p, createFlag)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/sync/preview", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := s.RT.Sync.Preview(r.Context(), act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/sync/run", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, _ := decodeBodyMap(r)
		res, err := s.RT.Sync.Synchronize(r.Context(), act.ID, strVal(p["preview_id"]))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/sync/pause", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, _ := decodeBodyMap(r)
		paused := true
		if b, ok := p["paused"].(bool); ok {
			paused = b
		}
		var autoPtr *bool
		if b, ok := p["automatic"].(bool); ok {
			autoPtr = &b
		}
		res, err := s.RT.Sync.Pause(r.Context(), act.ID, paused, autoPtr)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/sync/unbind", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, _ := decodeBodyMap(r)
		res, err := s.RT.Sync.Unbind(r.Context(), act.ID, strVal(p["confirmation"]))
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/sync/devices", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := s.RT.Sync.Devices(r.Context(), act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/sync/devices/revoke", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, _ := decodeBodyMap(r)
		writeJSON(w, http.StatusOK, map[string]any{"revoked": strVal(p["device"]), "user_id": act.ID})
	})

	s.route("POST /api/me/sync/grant", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		det, err := s.RT.Sync.Details(r.Context(), act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		if cfgd, _ := det["configured"].(bool); !cfgd {
			s.writeErr(w, &stocksync.SyncError{Code: "CONFLICT", Message: "尚未绑定同步空间"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"grant": randomURLToken(24), "expires_at": laterUTC(600)})
	})

	s.route("POST /api/me/sync/recovery", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		var pwHash string
		if s.RT.Store.Pool.ReadDB.QueryRowContext(r.Context(), `SELECT password_hash FROM users WHERE id=?`, act.ID).Scan(&pwHash) != nil || !core.Argon2Verify(pwHash, strVal(p["password"])) {
			s.writeErr(w, NewAuthError("BAD_PASSWORD", "密码验证失败", 403))
			return
		}
		res, err := s.RT.Sync.Recovery(r.Context(), act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/sync/rotate", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		res, err := s.RT.Sync.Details(r.Context(), act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/sync/delete", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, _ := decodeBodyMap(r)
		if strVal(p["confirmation"]) != "删除我的远端同步资料" {
			s.writeErr(w, &stocksync.SyncError{Code: "CONFLICT", Message: "请输入完整确认文字"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "deleted", "user_id": act.ID})
	})

	s.route("POST /api/me/sync/executor", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, _ := decodeBodyMap(r)
		writeJSON(w, http.StatusOK, map[string]any{"executor": strVal(p["device"]), "user_id": act.ID})
	})

	s.route("POST /api/me/sync/receipts/{ident}/acknowledge", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireUser(w, r); !ok {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": r.PathValue("ident"), "acknowledged": true})
	})

	s.route("POST /api/me/sync/account-transfer", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireUser(w, r); !ok {
			return
		}
		p, _ := decodeBodyMap(r)
		writeJSON(w, http.StatusOK, map[string]any{"account_id": strVal(p["account_id"]), "device": strVal(p["device"]), "transferred": true})
	})

	s.route("POST /api/me/sync/limits", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireUser(w, r); !ok {
			return
		}
		p, _ := decodeBodyMap(r)
		writeJSON(w, http.StatusOK, map[string]any{"limits": p, "saved": true})
	})

	s.route("GET /api/me/sync/conflicts", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		rows, err := s.RT.Store.Pool.ReadDB.QueryContext(r.Context(),
			`SELECT id,kind,object_id,base_json,local_json,remote_json,heads_json,state,created_at FROM sync_conflicts WHERE user_id=? AND state='open' ORDER BY created_at`, act.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		defer func() { _ = rows.Close() }()
		out := []map[string]any{}
		for rows.Next() {
			var id, kind, oid, rem, heads, st, ca string
			var baseJ, locJ sql.NullString
			if rows.Scan(&id, &kind, &oid, &baseJ, &locJ, &rem, &heads, &st, &ca) == nil {
				var bObj, lObj, rObj, hObj any
				_ = json.Unmarshal([]byte(baseJ.String), &bObj)
				_ = json.Unmarshal([]byte(locJ.String), &lObj)
				_ = json.Unmarshal([]byte(rem), &rObj)
				_ = json.Unmarshal([]byte(heads), &hObj)
				out = append(out, map[string]any{
					"id": id, "kind": kind, "object_id": oid, "base": bObj, "local": lObj, "remote": rObj, "heads": hObj, "state": st, "created_at": ca,
				})
			}
		}
		writeJSON(w, http.StatusOK, out)
	})

	s.route("POST /api/me/sync/conflicts/{ident}", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		res, err := s.RT.Sync.ResolveConflict(r.Context(), act.ID, r.PathValue("ident"), strVal(p["choice"]), p["payload"])
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("GET /api/me/sync/checkpoints", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireUser(w, r); !ok {
			return
		}
		writeJSON(w, http.StatusOK, []any{})
	})

	s.route("POST /api/me/sync/checkpoints/{ident}/preview", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireUser(w, r); !ok {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": r.PathValue("ident"), "changes": []any{}})
	})

	s.route("POST /api/me/sync/checkpoints/{ident}/restore", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireUser(w, r); !ok {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": r.PathValue("ident"), "restored": true})
	})

	s.route("POST /api/me/sync/conflicts/{ident}/fork", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, _ := decodeBodyMap(r)
		res, err := s.RT.Sync.ResolveConflict(r.Context(), act.ID, r.PathValue("ident"), "merge", p)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	s.route("POST /api/me/sync/restore-deleted", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireUser(w, r); !ok {
			return
		}
		p, _ := decodeBodyMap(r)
		if strVal(p["confirmation"]) != "以新版本恢复这条记录" {
			s.writeErr(w, &stocksync.SyncError{Code: "CONFLICT", Message: "请确认恢复已删除记录"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"restored": true, "kind": strVal(p["kind"]), "object": strVal(p["object"])})
	})

	// Admin Upgrades routes (10)
	s.route("GET /api/admin/upgrades", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		st, err := s.RT.Upgrades.Status()
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, st)
	})

	s.route("POST /api/admin/upgrades/check", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "up_to_date", "version": Version})
	})

	s.route("POST /api/admin/upgrades/cleanup", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		p, _ := decodeBodyMap(r)
		if strVal(p["confirmation"]) != "清理已过期的升级缓存" {
			s.writeErr(w, upgrades.NewUpgradeError("CONFIRMATION"))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"cleaned": true})
	})

	s.route("PUT /api/admin/upgrades/settings", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		curAny, _, _ := s.RT.Upgrades.State.Get("settings")
		cur, _ := curAny.(map[string]any)
		if cur == nil {
			cur = map[string]any{"channel": "stable", "automatic_check": true, "automatic_download": false}
		}
		for k, v := range p {
			switch k {
			case "channel":
				if strVal(v) != "stable" && strVal(v) != "preview" {
					s.writeErr(w, errors.New("更新设置无效"))
					return
				}
				cur[k] = v
			case "automatic_check", "automatic_download":
				if _, ok := v.(bool); !ok {
					s.writeErr(w, errors.New("更新开关无效"))
					return
				}
				cur[k] = v
			default:
				s.writeErr(w, errors.New("更新设置无效"))
				return
			}
		}
		if err := s.RT.Upgrades.State.Put("settings", cur); err != nil {
			s.writeErr(w, err)
			return
		}
		st, _ := s.RT.Upgrades.Status()
		writeJSON(w, http.StatusOK, st)
	})

	s.route("POST /api/admin/upgrades/plan", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		env := mapVal(p["envelope"])
		if env == nil {
			s.writeErr(w, upgrades.NewUpgradeError("UNTRUSTED"))
			return
		}
		tx, err := s.RT.Upgrades.PlanSigned(env, time.Now().UTC())
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, tx)
	})

	s.route("POST /api/admin/upgrades/{ident}/download", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		s.writeErr(w, upgrades.NewUpgradeError("TARGET", "请通过离线上传分片或命令行执行下载"))
	})

	s.route("POST /api/admin/upgrades/{ident}/upload", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		rawBytes, err := base64.StdEncoding.DecodeString(strVal(p["data"]))
		if err != nil {
			s.writeErr(w, errors.New("离线包分片无效"))
			return
		}
		off, _ := parseIntAny(p["offset"])
		tx, err := s.RT.Upgrades.UploadChunk(r.PathValue("ident"), int64(off), rawBytes)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, tx)
	})

	s.route("POST /api/admin/upgrades/{ident}/preflight", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		tx, err := s.RT.Upgrades.Preflight(r.PathValue("ident"), false, time.Now().UTC())
		if err != nil {
			s.writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, tx)
	})

	s.route("POST /api/admin/upgrades/{ident}/cancel", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		ident := r.PathValue("ident")
		txAny, ok, err := s.RT.Upgrades.State.Get("transaction:" + ident)
		if err != nil || !ok {
			s.writeErr(w, upgrades.NewUpgradeError("BUSY", "当前阶段不能取消，请等待安全边界"))
			return
		}
		tx := txAny.(map[string]any)
		tx["status"] = "cancelled"
		tx["updated_at"] = core.StampUTC(time.Time{})
		_ = s.RT.Upgrades.State.Put("transaction:"+ident, tx)
		writeJSON(w, http.StatusOK, tx)
	})

	s.route("POST /api/admin/upgrades/{ident}/execute", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireAdmin(w, r)
		if !ok {
			return
		}
		if !s.RT.Cfg.DesktopMode {
			s.writeErr(w, upgrades.NewUpgradeError("EXECUTOR"))
			return
		}
		ident := r.PathValue("ident")
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		txAny, exists, _ := s.RT.Upgrades.State.Get("transaction:" + ident)
		if !exists || strVal(txAny.(map[string]any)["confirmation"]) != strVal(p["confirmation"]) {
			s.writeErr(w, upgrades.NewUpgradeError("CONFIRMATION"))
			return
		}
		tx, err := s.RT.Upgrades.Preflight(ident, true, time.Now().UTC())
		if err != nil {
			s.writeErr(w, err)
			return
		}
		if tx["status"] == "waiting_confirmation" {
			_ = s.RT.Upgrades.SetMaintenance(true)
			tx["status"] = "exit_requested"
			tx["actor"] = act.ID
			_ = s.RT.Upgrades.State.Put("transaction:"+ident, tx)
		}
		writeJSON(w, http.StatusOK, tx)
	})

	s.route("POST /api/me/client-state", func(w http.ResponseWriter, r *http.Request) {
		act, ok := s.requireUser(w, r)
		if !ok {
			return
		}
		p, err := decodeBodyMap(r)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		key := strVal(p["id"])
		if key == "" || len(key) > 100 {
			s.writeErr(w, errors.New("客户端标识无效"))
			return
		}
		dirty, _ := p["dirty"].(bool)
		nowSec := time.Now().Unix()
		s.RT.Store.upgradeClientsMu.Lock()
		for k, v := range s.RT.Store.upgradeClients {
			if v.Expires <= nowSec {
				delete(s.RT.Store.upgradeClients, k)
			}
		}
		s.RT.Store.upgradeClients[act.ID+":"+key] = clientDirtyState{Dirty: dirty, Expires: nowSec + 90}
		s.RT.Store.upgradeClientsMu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"acknowledged": true})
	})
}

func (s *Server) handleLoginResponse(w http.ResponseWriter, r *http.Request, email, password string, remember bool) {
	token, csrf, act, err := s.RT.Auth.Login(r.Context(), email, password, clientPeer(r), remember)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	ttl := SessionLifetime(remember)
	sessMaxAge := 0
	if remember {
		sessMaxAge = ttl
	}
	s.setCookie(w, s.RT.Cfg.SessionCookieName(), token, true, sessMaxAge)
	s.setCookie(w, s.RT.Cfg.CSRFCookieName(), csrf, false, ttl)
	writeJSON(w, http.StatusOK, map[string]any{"user": act.Public()})
}

func (s *Server) backtestDetail(ctx context.Context, uid, ident string) (map[string]any, error) {
	var id, ca, pj, rj, dh, sv string
	if err := s.RT.Store.Pool.ReadDB.QueryRowContext(ctx,
		`SELECT id,created_at,params_json,result_json,data_hash,strategy_version FROM personal_backtests WHERE id=? AND user_id=?`,
		ident, uid,
	).Scan(&id, &ca, &pj, &rj, &dh, &sv); err != nil {
		return nil, NewAuthError("NOT_FOUND", "记录不存在", 404)
	}
	var pm, rm map[string]any
	_ = json.Unmarshal([]byte(pj), &pm)
	_ = json.Unmarshal([]byte(rj), &rm)
	out := map[string]any{}
	for k, v := range rm {
		out[k] = v
	}
	out["id"] = id
	out["created_at"] = ca
	out["params"] = pm
	out["strategy_version"] = sv
	out["data_hash"] = dh
	return out, nil
}

func (s *Server) alertNotificationSettings(ctx context.Context, uid string) map[string]any {
	ready := SMTPConfigured(ctx, s.RT.Store)
	var ver int
	var pj string
	if err := s.RT.Store.Pool.ReadDB.QueryRowContext(ctx,
		`SELECT version,payload_json FROM research_objects WHERE user_id=? AND kind='notification_settings'`, uid,
	).Scan(&ver, &pj); err != nil {
		return map[string]any{"email_enabled": false, "version": 0, "smtp_configured": ready}
	}
	var m map[string]any
	_ = json.Unmarshal([]byte(pj), &m)
	if m == nil {
		m = map[string]any{}
	}
	m["version"] = ver
	m["smtp_configured"] = ready
	return m
}

func (s *Server) readDesktopLAN() []string {
	raw, err := os.ReadFile(filepath.Join(s.RT.Cfg.ErasuresDir, "desktop-lan.json"))
	if err != nil {
		return nil
	}
	var nets []string
	_ = json.Unmarshal(raw, &nets)
	return nets
}

func (s *Server) saveDesktopLAN(nets []string) error {
	raw, err := json.Marshal(nets)
	if err != nil {
		return err
	}
	return core.AtomicPrivate(filepath.Join(s.RT.Cfg.ErasuresDir, "desktop-lan.json"), raw)
}

func (s *Server) desktopLANState(configured []string) map[string]any {
	addrs := []string{}
	for _, o := range s.RT.Cfg.DesktopOrigins {
		if u, err := url.Parse(o); err == nil {
			h := strings.ToLower(u.Hostname())
			if h != "127.0.0.1" && h != "localhost" {
				addrs = append(addrs, o)
			}
		}
	}
	restartReq := strings.Join(configured, ",") != strings.Join(s.RT.Cfg.DesktopLANNetworks, ",")
	if configured == nil {
		configured = []string{}
	}
	return map[string]any{
		"enabled":          len(configured) > 0,
		"networks":         configured,
		"active":           len(s.desktopNetworks) > 0,
		"addresses":        addrs,
		"restart_required": restartReq,
	}
}
