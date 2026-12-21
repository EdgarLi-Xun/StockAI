package cloud

import (
	"bytes"
	"context"
	"crypto/hmac"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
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
	stocksync "github.com/EdgarLi-Xun/StockAI/go/internal/sync"
	"github.com/EdgarLi-Xun/StockAI/go/internal/upgrades"
)

// Runtime owns the exclusive service lock, Store, Keyring, Auth, ErasureJournal, ResearchControl,
// Upgrades, SyncService, Collector, and split-slot background Scheduler.
type Runtime struct {
	Cfg              Config
	Lock             *core.ProcessLock
	Store            *Store
	Keys             *core.Keyring
	Auth             *Auth
	Journal          *ErasureJournal
	Control          *ResearchControl
	Upgrades         *upgrades.Manager
	Sync             *SyncService
	Collector        *collectors.Service
	Scheduler        *Scheduler
	OnDesktopUpgrade func(tx map[string]any) error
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

	// Prefer the Python 3.2 upgrade HMAC key, then fall back to the Go 4.x derived key.
	comp := "web"
	form := "source"
	if cfg.DesktopMode {
		comp = "desktop"
		form = "exe"
	}
	upgMgr, err := upgrades.NewManager(upgrades.ManagerConfig{
		Folder:           filepath.Join(cfg.ErasuresDir, "upgrades"),
		WorkspaceDir:     cfg.DataDir,
		ControlDir:       cfg.ErasuresDir,
		RootFile:         cfg.ReleaseRootFile,
		StateKey:         keys.LegacyUpgradeStateKey(),
		FallbackStateKey: keys.DerivedUpgradeStateKey(),
		Target: upgrades.Target{
			Component:    comp,
			Platform:     runtime.GOOS,
			Architecture: runtime.GOARCH,
			Form:         form,
			Version:      Version,
			Capabilities: map[string]int{"schema": 3, "api": 1, "sync": 1},
		},
		OnMaintenance: maintenanceCallback(store),
		HasBlockers: func() []string {
			var blockers []string
			var jobs, mail, site int
			_ = store.Pool.ReadDB.QueryRow(`SELECT count(*) FROM personal_jobs WHERE status='running'`).Scan(&jobs)
			_ = store.Pool.ReadDB.QueryRow(`SELECT count(*) FROM alert_deliveries WHERE state='sending'`).Scan(&mail)
			_ = store.Pool.ReadDB.QueryRow(`SELECT count(*) FROM site_jobs WHERE status='running'`).Scan(&site)
			if jobs > 0 || mail > 0 || site > 0 {
				blockers = append(blockers, "仍有模型、通知或采集在途，请等待结束或先停止任务")
			}
			nowSec := time.Now().Unix()
			store.upgradeClientsMu.Lock()
			for _, v := range store.upgradeClients {
				if v.Dirty && v.Expires > nowSec {
					blockers = append(blockers, "有未保存编辑，请先保存或导出草稿")
					break
				}
			}
			store.upgradeClientsMu.Unlock()
			return blockers
		},
	})
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	if err := clearFinishedUpgradeMaintenance(ctx, store, upgMgr); err != nil {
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

// maintenanceCallback writes the cloud_meta maintenance flag used by the HTTP guard.
func maintenanceCallback(store *Store) func(bool) error {
	return func(enabled bool) error {
		val := "0"
		if enabled {
			val = "1"
		}
		return store.Pool.WriteTx(context.Background(), func(tx *sql.Tx) error {
			_, err := tx.Exec(`UPDATE cloud_meta SET value=? WHERE key='maintenance'`, val)
			return err
		})
	}
}

// clearFinishedUpgradeMaintenance reopens writes after a completed, failed, or cancelled upgrade.
// In-flight and manual-recovery transactions keep maintenance on.
func clearFinishedUpgradeMaintenance(ctx context.Context, store *Store, mgr *upgrades.Manager) error {
	if store == nil || mgr == nil || !store.IsMaintenance(ctx) {
		return nil
	}
	tx, err := mgr.Current()
	if err != nil {
		return err
	}
	if tx != nil {
		st, _ := tx["status"].(string)
		switch st {
		case "succeeded", "rolled_back", "failed", "cancelled":
		default:
			return nil
		}
	}
	return mgr.SetMaintenance(false)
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
				if err == nil && !hmac.Equal([]byte(dbCSRFHash), []byte(sha256Hex(csrfCookie))) {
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
	s.registerCoreRoutes()
	s.registerMarketRoutes()
	s.registerAdminRoutes()
	s.registerResearchRoutes()
	s.registerSystemRoutes()

	// ================= 9. Static SPA Routes (2) =================
	s.route("GET /favicon.svg", func(w http.ResponseWriter, r *http.Request) {
		if s.RT.Cfg.StaticFS != nil {
			b, err := fs.ReadFile(s.RT.Cfg.StaticFS, "favicon.svg")
			if err != nil {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "image/svg+xml")
			_, _ = w.Write(b)
			return
		}
		p := filepath.Join(s.RT.Cfg.StaticDir, "favicon.svg")
		if _, err := os.Stat(p); err != nil {
			http.NotFound(w, r)
			return
		}
		http.ServeFile(w, r, p)
	})
	s.route("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		if s.RT.Cfg.StaticFS != nil {
			b, err := fs.ReadFile(s.RT.Cfg.StaticFS, "index.html")
			if err != nil {
				writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "version": Version, "message": "内置前端资源缺失"})
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write(b)
			return
		}
		p := filepath.Join(s.RT.Cfg.StaticDir, "index.html")
		if _, err := os.Stat(p); err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "version": Version, "message": "frontend/dist-public 尚未构建"})
			return
		}
		http.ServeFile(w, r, p)
	})
	if s.RT.Cfg.StaticFS != nil {
		if assetsFS, err := fs.Sub(s.RT.Cfg.StaticFS, "assets"); err == nil {
			s.mux.Handle("GET /assets/", http.StripPrefix("/assets/", http.FileServer(http.FS(assetsFS))))
		}
	} else if info, err := os.Stat(filepath.Join(s.RT.Cfg.StaticDir, "assets")); err == nil && info.IsDir() {
		s.mux.Handle("GET /assets/", http.StripPrefix("/assets/", http.FileServer(http.Dir(filepath.Join(s.RT.Cfg.StaticDir, "assets")))))
	}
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
	writeJSON(w, http.StatusOK, map[string]any{"user": act.Public(), "csrf_token": csrf})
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
