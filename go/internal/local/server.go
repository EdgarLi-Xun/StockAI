package local

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/ai"
	"github.com/EdgarLi-Xun/StockAI/go/internal/collectors"
	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/EdgarLi-Xun/StockAI/go/internal/db"
	"github.com/EdgarLi-Xun/StockAI/go/internal/engine"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// Server exposes all 49 legacy local-mode HTTP endpoints matching backend/app.py.
type Server struct {
	DataDir     string
	FrontendDir string
	BindHost    string
	Pool        *db.Pool
	Security    *Security
	Maintenance *Maintenance
	Collector   *collectors.Service
	Now         func() time.Time
	mux         *http.ServeMux
}

// Config configures the local-mode HTTP server.
type Config struct {
	DataDir      string
	FrontendDir  string
	BindHost     string
	PythonWorker collectors.PythonWorkerConfig
}

// NewServer initializes the local SQLite database and mounts all 49 routes.
func NewServer(cfg Config) (*Server, error) {
	if cfg.DataDir == "" {
		cfg.DataDir = "data"
	}
	absData, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	if cfg.BindHost == "" {
		cfg.BindHost = "127.0.0.1"
	}
	pool, err := db.OpenPool(filepath.Join(absData, "stockai.sqlite3"), db.DefaultLocalPoolOptions())
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	if err := pool.InitLocal(ctx); err != nil {
		_ = pool.Close()
		return nil, err
	}
	sec := NewSecurity(absData, pool)
	if _, err := sec.LocalToken(); err != nil {
		_ = pool.Close()
		return nil, err
	}
	// Ensure default settings row and built-in metal/index seed records exist.
	defRaw, _ := core.CompactJSON(DefaultSettings())
	_ = pool.WriteTx(ctx, func(tx *sql.Tx) error {
		_, _ = tx.ExecContext(ctx, `INSERT OR IGNORE INTO migrations VALUES(1,?)`, core.TimestampSec(core.NowShanghai()))
		_, _ = tx.ExecContext(ctx, `INSERT OR IGNORE INTO settings VALUES('app',?)`, string(defRaw))
		defRules := `{"lot_size":100,"quantity_step":100,"price_tick":"0.01","settlement_days":1,"limit_pct":0.1,"verified":false,"source_url":""}`
		etfRules := `{"lot_size":100,"quantity_step":100,"price_tick":"0.001","settlement_days":1,"limit_pct":0.1,"verified":false,"source_url":""}`
		for _, seed := range [][5]string{
			{"SH", "000001", "上证指数", "index", defRules},
			{"SZ", "399001", "深证成指", "index", defRules},
			{"SZ", "399006", "创业板指", "index", defRules},
			{"FX", "XAUUSD", "伦敦金现货", "metal", defRules},
			{"FX", "XAGUSD", "伦敦银现货", "metal", defRules},
			{"SHFE", "AU0", "沪金主力连续", "future", defRules},
			{"SHFE", "AG0", "沪银主力连续", "future", defRules},
			{"SGE", "AU99.99", "上金所 Au99.99", "metal", defRules},
			{"SH", "518880", "华安黄金 ETF", "etf", etfRules},
		} {
			_, _ = tx.ExecContext(ctx,
				`INSERT OR IGNORE INTO instruments(id,symbol,market,name,asset_class,group_name,watched,rules_json) VALUES(?,?,?,?,?,'',0,?)`,
				seed[0]+":"+seed[1], seed[1], seed[0], seed[2], seed[3], seed[4])
		}
		return nil
	})

	mode := collectors.ModeNativeOnly
	if cfg.PythonWorker.Enabled() {
		mode = collectors.ModeAuto
	}
	colSvc := collectors.NewService(pool, collectors.NewDispatcher(mode, cfg.PythonWorker))
	maint := NewMaintenance(absData, pool, sec)

	s := &Server{
		DataDir:     absData,
		FrontendDir: cfg.FrontendDir,
		BindHost:    cfg.BindHost,
		Pool:        pool,
		Security:    sec,
		Maintenance: maint,
		Collector:   colSvc,
		Now:         core.NowShanghai,
		mux:         http.NewServeMux(),
	}
	s.registerRoutes()
	return s, nil
}

func (s *Server) Close() error {
	if s.Pool != nil {
		return s.Pool.Close()
	}
	return nil
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now().In(core.ShanghaiTZ)
	}
	return core.NowShanghai()
}

func (s *Server) registerRoutes() {
	m := s.mux
	// Auth & health (4)
	m.HandleFunc("GET /api/health", s.handleHealth)
	m.HandleFunc("GET /api/session", s.handleSession)
	m.HandleFunc("POST /api/login", s.handleLogin)
	m.HandleFunc("GET /api/model/health", s.handleModelHealth)

	// Dashboard & Watchlist (7)
	m.HandleFunc("GET /api/dashboard", s.handleDashboard)
	m.HandleFunc("GET /api/watchlist", s.handleWatchlist)
	m.HandleFunc("POST /api/watchlist", s.handleAddWatch)
	m.HandleFunc("DELETE /api/watchlist/{ident}", s.handleRemoveWatch)
	m.HandleFunc("GET /api/watchlist/export", s.handleExportWatch)
	m.HandleFunc("POST /api/watchlist/import", s.handleImportWatch)
	m.HandleFunc("GET /api/metals", s.handleMetals)

	// Instruments (6)
	m.HandleFunc("GET /api/instruments/{ident}", s.handleInstrumentDetail)
	m.HandleFunc("PATCH /api/instruments/{ident}", s.handlePatchInstrument)
	m.HandleFunc("POST /api/instruments/{ident}/verify", s.handleVerifyInstrument)
	m.HandleFunc("POST /api/instruments/{ident}/sync", s.handleSyncInstrument)
	m.HandleFunc("POST /api/instruments/{ident}/announcements", s.handleAnnouncements)
	m.HandleFunc("POST /api/instruments/{ident}/bars/import", s.handleImportBars)

	// Budget & Ideas (4)
	m.HandleFunc("POST /api/budget", s.handleBudget)
	m.HandleFunc("GET /api/ideas", s.handleListIdeas)
	m.HandleFunc("POST /api/ideas", s.handleCreateIdea)
	m.HandleFunc("DELETE /api/ideas/{ident}", s.handleDeleteIdea)

	// Reports & Jobs (6)
	m.HandleFunc("GET /api/reports", s.handleListReports)
	m.HandleFunc("GET /api/reports/{ident}", s.handleReportDetail)
	m.HandleFunc("GET /api/reports/{ident}/export", s.handleExportReport)
	m.HandleFunc("GET /api/jobs", s.handleListJobs)
	m.HandleFunc("POST /api/jobs", s.handleEnqueueJob)
	m.HandleFunc("POST /api/jobs/{ident}/retry", s.handleRetryJob)

	// Simulation & Price Rules (6)
	m.HandleFunc("GET /api/simulation", s.handleSimulationPortfolio)
	m.HandleFunc("POST /api/accounts", s.handleCreateAccount)
	m.HandleFunc("POST /api/orders", s.handleCreateOrder)
	m.HandleFunc("POST /api/orders/{ident}/cancel", s.handleCancelOrder)
	m.HandleFunc("POST /api/simulation/rules", s.handleCreateRule)
	m.HandleFunc("POST /api/simulation/rules/{ident}/{action}", s.handleChangeRule)

	// Backtests (5)
	m.HandleFunc("GET /api/backtests", s.handleListBacktests)
	m.HandleFunc("POST /api/backtests", s.handleCreateBacktest)
	m.HandleFunc("GET /api/backtests/{ident}", s.handleGetBacktest)
	m.HandleFunc("POST /api/backtests/{ident}/reproduce", s.handleReproduceBacktest)
	m.HandleFunc("GET /api/backtests/{ident}/export", s.handleExportBacktest)

	// Settings, Security, Backups, Notifications (10)
	m.HandleFunc("GET /api/settings", s.handleGetSettings)
	m.HandleFunc("PUT /api/settings", s.handleSaveSettings)
	m.HandleFunc("POST /api/security/password", s.handleSetPassword)
	m.HandleFunc("GET /api/config/export", s.handleExportConfig)
	m.HandleFunc("GET /api/backups", s.handleListBackups)
	m.HandleFunc("POST /api/backups", s.handleCreateBackup)
	m.HandleFunc("GET /api/backups/{ident}/download", s.handleDownloadBackup)
	m.HandleFunc("POST /api/backups/{ident}/restore", s.handleRestoreBackup)
	m.HandleFunc("GET /api/notifications", s.handleListNotifications)
	m.HandleFunc("POST /api/notifications/read", s.handleReadNotifications)

	// Static frontend or setup hint (1)
	if s.FrontendDir != "" {
		if info, err := os.Stat(s.FrontendDir); err == nil && info.IsDir() {
			m.Handle("/", http.FileServer(http.Dir(s.FrontendDir)))
			return
		}
	}
	m.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("StockAI Go 后端已启动。请在 frontend 目录运行 npm install 与 npm run build，然后重启服务。"))
	})
}

// ServeHTTP enforces host, peer, origin, role auth, body size limit, and security headers.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	cfg := s.Security.Settings(r.Context())
	if !s.Security.ValidHost(r, cfg) || !s.Security.PeerAllowed(effectivePeer(r), cfg) || (isForwarded(r) && !cfg.LANEnabled) {
		writeErr(w, http.StatusForbidden, "此来源不允许访问本地服务")
		return
	}
	if !s.Security.OriginAllowed(r) {
		writeErr(w, http.StatusForbidden, "拒绝跨站请求")
		return
	}
	path := r.URL.Path
	isPublic := path == "/api/health" || path == "/api/session" || path == "/api/login"
	if strings.HasPrefix(path, "/api/") && !isPublic {
		role := s.Security.Authenticate(r)
		if role == "" {
			writeErr(w, http.StatusUnauthorized, "需要登录")
			return
		}
		if role == "reader" && r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeErr(w, http.StatusForbidden, "只读用户不能修改数据或触发任务")
			return
		}
		if role == "reader" && strings.HasPrefix(path, "/api/backups") {
			writeErr(w, http.StatusForbidden, "数据备份仅限管理员访问")
			return
		}
	}
	if r.ContentLength > 10*1024*1024 {
		writeErr(w, http.StatusRequestEntityTooLarge, "请求体超过10MB")
		return
	}

	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'self'; frame-ancestors 'none'")
	if strings.HasPrefix(path, "/api/") {
		w.Header().Set("Cache-Control", "no-store")
	}

	s.mux.ServeHTTP(w, r)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "ok",
		"version":  LocalVersion,
		"time":     core.TimestampSec(s.now()),
		"timezone": "Asia/Shanghai",
		"mode":     "simulation-only",
	})
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	if !s.Security.IsLocalRequest(r) {
		writeJSON(w, http.StatusOK, map[string]any{"requires_login": true})
		return
	}
	tok, err := s.Security.LocalToken()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": tok, "role": "admin", "requires_login": false})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	body, err := readJSONMap(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	role := strField(body, "role")
	if role == "" {
		role = "admin"
	}
	res, err := s.Security.Login(r.Context(), strField(body, "password"), role, peerIP(r))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleModelHealth(w http.ResponseWriter, r *http.Request) {
	cfg := s.Security.Settings(r.Context())
	cli := ai.NewClient(ai.ProviderConfig{Provider: "ollama", BaseURL: cfg.OllamaURL, Model: cfg.Model, AllowLoopback: true})
	writeJSON(w, http.StatusOK, cli.OllamaHealth(r.Context(), cfg.OllamaURL, cfg.Model, cfg.AIEnabled))
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rows := s.watchRows(ctx)
	cal, _ := collectors.CalendarContext(ctx, s.Pool, s.now())
	quotes := s.metalRows(ctx)
	cfg := s.Security.Settings(ctx)

	quoteCnt, verifiedCnt := 0, 0
	for _, row := range rows {
		if row["quote"] != nil {
			quoteCnt++
		}
		if reasons, _ := row["exclusion_reasons"].([]string); len(reasons) == 0 {
			verifiedCnt++
		}
	}

	reports := s.queryReportSummaries(ctx, "", "", 5)
	candidates := []any{}
	var latestPayload string
	if s.Pool.ReadDB.QueryRowContext(ctx, `SELECT payload_json FROM reports ORDER BY generated_at DESC LIMIT 1`).Scan(&latestPayload) == nil {
		var p map[string]any
		if json.Unmarshal([]byte(latestPayload), &p) == nil {
			if c, ok := p["candidates"].([]any); ok {
				candidates = c
			}
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"version":           LocalVersion,
		"time":              core.TimestampSec(s.now()),
		"calendar":          cal,
		"stats":             map[string]int{"watch_count": len(rows), "quote_count": quoteCnt, "verified_count": verifiedCnt, "candidate_count": len(candidates)},
		"watchlist":         rows,
		"metals":            quotes,
		"gold_silver_ratio": engine.ComputeGoldSilverRatio(toMarketQuotes(quotes), s.now()),
		"reports":           reports,
		"candidates":        candidates,
		"jobs":              s.queryRows(ctx, `SELECT id,logical_key,kind,status,started_at,finished_at,attempts,error,result_json,created_at FROM jobs ORDER BY created_at DESC LIMIT 6`),
		"notifications":     s.queryRows(ctx, `SELECT id,ts,level,message,read FROM notifications ORDER BY id DESC LIMIT 10`),
		"settings_summary":  map[string]any{"budget": cfg.Budget, "fee_confirmed": cfg.Fees.Confirmed, "lan_enabled": cfg.LANEnabled},
	})
}

func (s *Server) handleWatchlist(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.watchRows(r.Context()))
}

var (
	reSymbol    = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
	reSixDigits = regexp.MustCompile(`^\d{6}$`)
	validMkts   = map[string]bool{"SH": true, "SZ": true, "HK": true, "US": true, "FX": true, "SHFE": true, "SGE": true, "FUND": true}
	validAssets = map[string]bool{"stock": true, "etf": true, "index": true, "fund": true, "metal": true, "future": true}
)

func (s *Server) addInstrument(ctx context.Context, body map[string]any) (map[string]any, error) {
	symbol := strings.ToUpper(strings.TrimSpace(strField(body, "symbol")))
	market := strings.ToUpper(strings.TrimSpace(strField(body, "market")))
	if market == "" {
		market = "SZ"
	}
	name := strings.TrimSpace(strField(body, "name"))
	if name == "" {
		name = "待核验"
	}
	asset := strings.ToLower(strings.TrimSpace(strField(body, "asset_class")))
	if asset == "" {
		asset = "stock"
	}
	group := strings.TrimSpace(strField(body, "group_name"))
	if group == "" {
		group = "我的自选"
	}
	if len(symbol) == 0 || len(symbol) > 24 || !reSymbol.MatchString(symbol) {
		return nil, errors.New("证券代码格式错误")
	}
	if !validMkts[market] {
		return nil, errors.New("不支持的市场")
	}
	if !validAssets[asset] {
		return nil, errors.New("不支持的资产类别")
	}
	if (market == "SH" || market == "SZ" || market == "FUND") && !reSixDigits.MatchString(symbol) {
		return nil, errors.New("境内证券代码须为六位数字")
	}
	if len([]rune(name)) > 80 || len([]rune(group)) > 40 {
		return nil, errors.New("名称或分组过长")
	}
	ident := market + ":" + symbol
	tick := "0.01"
	if asset == "etf" {
		tick = "0.001"
	}
	rules := engine.Rules{LotSize: 100, QuantityStep: 100, PriceTick: tick, SettlementDays: 1, LimitPct: 0.1}
	rulesRaw, _ := core.CompactJSON(rules)
	if err := s.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO instruments(id,symbol,market,name,asset_class,group_name,rules_json)
			 VALUES(?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET watched=1,group_name=excluded.group_name`,
			ident, symbol, market, name, asset, group, string(rulesRaw))
		return err
	}); err != nil {
		return nil, err
	}
	return s.getInstrumentMap(ctx, ident)
}

func (s *Server) handleAddWatch(w http.ResponseWriter, r *http.Request) {
	body, err := readJSONMap(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	item, err := s.addInstrument(r.Context(), body)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (s *Server) handlePatchInstrument(w http.ResponseWriter, r *http.Request) {
	ident := r.PathValue("ident")
	if _, err := s.getInstrumentMap(r.Context(), ident); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	body, err := readJSONMap(r)
	if err != nil || len(body) == 0 {
		writeErr(w, http.StatusBadRequest, "仅允许更新分组和置顶；状态须通过独立核验")
		return
	}
	for k := range body {
		if k != "group_name" && k != "pinned" {
			writeErr(w, http.StatusBadRequest, "仅允许更新分组和置顶；状态须通过独立核验")
			return
		}
	}
	err = s.Pool.WriteTx(r.Context(), func(tx *sql.Tx) error {
		if rawG, ok := body["group_name"]; ok {
			g, ok := rawG.(string)
			if !ok || strings.TrimSpace(g) == "" || len([]rune(g)) > 40 {
				return errors.New("分组名称不合法")
			}
			if _, err := tx.ExecContext(r.Context(), `UPDATE instruments SET group_name=? WHERE id=?`, g, ident); err != nil {
				return err
			}
		}
		if rawP, ok := body["pinned"]; ok {
			p, ok := rawP.(bool)
			if !ok {
				return errors.New("置顶值须为布尔类型")
			}
			pv := 0
			if p {
				pv = 1
			}
			if _, err := tx.ExecContext(r.Context(), `UPDATE instruments SET pinned=? WHERE id=?`, pv, ident); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	item, _ := s.getInstrumentMap(r.Context(), ident)
	writeJSON(w, http.StatusOK, item)
}

func (s *Server) handleRemoveWatch(w http.ResponseWriter, r *http.Request) {
	ident := r.PathValue("ident")
	_ = s.Pool.WriteTx(r.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(r.Context(), `UPDATE instruments SET watched=0 WHERE id=?`, ident)
		return err
	})
	writeJSON(w, http.StatusOK, map[string]any{"removed": true})
}

func (s *Server) handleExportWatch(w http.ResponseWriter, r *http.Request) {
	format := r.URL.Query().Get("format")
	if format == "" {
		format = "json"
	}
	rows := s.watchRows(r.Context())
	if format == "csv" {
		var buf bytes.Buffer
		buf.WriteString("\ufeff")
		cw := csv.NewWriter(&buf)
		_ = cw.Write([]string{"symbol", "market", "name", "asset_class", "group_name"})
		for _, row := range rows {
			_ = cw.Write([]string{strField(row, "symbol"), strField(row, "market"), strField(row, "name"), strField(row, "asset_class"), strField(row, "group_name")})
		}
		cw.Flush()
		writeAttachment(w, buf.Bytes(), "watchlist.csv", "text/csv; charset=utf-8")
		return
	}
	slim := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		slim = append(slim, map[string]any{
			"symbol": row["symbol"], "market": row["market"], "name": row["name"],
			"asset_class": row["asset_class"], "group_name": row["group_name"],
		})
	}
	raw, _ := core.CompactJSON(slim)
	writeAttachment(w, raw, "watchlist.json", "application/json")
}

func (s *Server) handleImportWatch(w http.ResponseWriter, r *http.Request) {
	body, err := readJSONMap(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	content, ok := body["content"].(string)
	if !ok || len(content) > 2*1024*1024 {
		writeErr(w, http.StatusBadRequest, "导入内容须为不超过2MB的文本")
		return
	}
	format := strField(body, "format")
	var rows []map[string]any
	if format == "json" {
		if err := json.Unmarshal([]byte(content), &rows); err != nil {
			writeErr(w, http.StatusBadRequest, "导入格式错误："+err.Error())
			return
		}
	} else {
		cr := csv.NewReader(strings.NewReader(strings.TrimPrefix(content, "\ufeff")))
		records, err := cr.ReadAll()
		if err != nil || len(records) < 1 {
			writeErr(w, http.StatusBadRequest, "导入格式错误：CSV 无法解析")
			return
		}
		header := records[0]
		for _, rec := range records[1:] {
			m := make(map[string]any, len(header))
			for i, k := range header {
				if i < len(rec) {
					m[strings.TrimSpace(k)] = strings.TrimSpace(rec[i])
				}
			}
			rows = append(rows, m)
		}
	}
	if len(rows) > 2000 {
		writeErr(w, http.StatusBadRequest, "最多导入2000条证券")
		return
	}
	seen := make(map[string]bool)
	imported := 0
	for _, row := range rows {
		key := strings.ToUpper(strField(row, "market")) + ":" + strings.ToUpper(strField(row, "symbol"))
		if seen[key] {
			continue
		}
		if _, err := s.addInstrument(r.Context(), row); err != nil {
			writeErr(w, http.StatusBadRequest, "导入格式错误："+err.Error())
			return
		}
		seen[key] = true
		imported++
	}
	writeJSON(w, http.StatusOK, map[string]any{"imported": imported, "duplicates": len(rows) - imported})
}

func (s *Server) handleInstrumentDetail(w http.ResponseWriter, r *http.Request) {
	ident := r.PathValue("ident")
	tf := r.URL.Query().Get("timeframe")
	if tf == "" {
		tf = "1d"
	}
	if tf != "1d" && tf != "1w" && tf != "15m" && tf != "60m" {
		writeErr(w, http.StatusBadRequest, "不支持的K线周期")
		return
	}
	limit := 2000
	if rawLim := r.URL.Query().Get("limit"); rawLim != "" {
		n, err := strconv.Atoi(rawLim)
		if err != nil || n < 1 || n > 2000 {
			writeErr(w, http.StatusBadRequest, "K线数量须为1至2000")
			return
		}
		limit = n
	}
	item, err := s.getInstrumentMap(r.Context(), ident)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	queryTF := tf
	if tf == "1w" {
		queryTF = "1d"
	}
	bars, _ := collectors.BarsFor(r.Context(), s.Pool, ident, queryTF, limit)
	if tf == "1w" {
		bars = resampleWeekly(bars)
	}
	var obs any
	var obsRaw string
	if s.Pool.ReadDB.QueryRowContext(r.Context(), `SELECT payload_json FROM market_quotes WHERE instrument_id=?`, ident).Scan(&obsRaw) == nil {
		var m map[string]any
		if json.Unmarshal([]byte(obsRaw), &m) == nil {
			obs = m
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"instrument":   item,
		"bars":         bars,
		"observation":  obs,
		"indicators":   engine.ComputeIndicators(bars),
		"risk_reasons": s.riskReasons(item),
		"events":       s.queryRows(r.Context(), `SELECT id,instrument_id,event_type,severity,title,source_url,verified_at,payload_json FROM risk_events WHERE instrument_id=? ORDER BY verified_at DESC LIMIT 100`, ident),
	})
}

func (s *Server) handleVerifyInstrument(w http.ResponseWriter, r *http.Request) {
	ident := r.PathValue("ident")
	item, err := s.getInstrumentMap(r.Context(), ident)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	body, err := readJSONMap(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	status := strField(body, "status")
	riskFlag := strField(body, "risk_flag")
	if (status != "active" && status != "suspended" && status != "delisted" && status != "unknown") ||
		(riskFlag != "clear" && riskFlag != "st" && riskFlag != "warning" && riskFlag != "unknown") {
		writeErr(w, http.StatusBadRequest, "状态或风险标记不合法")
		return
	}
	evIn, _ := body["evidence"].(map[string]any)
	for _, k := range []string{"listing_url", "status_url", "announcement_url"} {
		if !engine.OfficialURL(strField(evIn, k)) {
			writeErr(w, http.StatusBadRequest, "需要三项官方 HTTPS 证据及人工核验结论")
			return
		}
	}
	if strings.TrimSpace(strField(evIn, "review_note")) == "" {
		writeErr(w, http.StatusBadRequest, "需要三项官方 HTTPS 证据及人工核验结论")
		return
	}

	rulesBytes, _ := json.Marshal(item["rules"])
	var rules engine.Rules
	_ = json.Unmarshal(rulesBytes, &rules)
	if rIn, ok := body["rules"].(map[string]any); ok {
		b, _ := json.Marshal(rIn)
		if err := json.Unmarshal(b, &rules); err != nil {
			writeErr(w, http.StatusBadRequest, "产品规则不合法")
			return
		}
	}
	if err := engine.ValidateRules(rules); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if rules.SourceURL != "" && !engine.OfficialURL(rules.SourceURL) {
		writeErr(w, http.StatusBadRequest, "规则来源须为官方 HTTPS 链接")
		return
	}
	rules.Verified = true

	prevEv, _ := item["evidence"].(map[string]any)
	mergedEv := map[string]any{}
	for _, k := range []string{"exchange_delisting", "exchange_listing_date", "disclosure_check", "disclosure_failure", "trading_status_events"} {
		if v, ok := prevEv[k]; ok {
			mergedEv[k] = v
		}
	}
	if _, hasEvents := mergedEv["trading_status_events"]; hasEvents {
		mergedEv["manual_trading_status_at"] = core.TimestampSec(s.now())
	}
	for _, k := range []string{"listing_url", "status_url", "announcement_url", "review_note"} {
		mergedEv[k] = strField(evIn, k)
	}
	evRaw, _ := core.CompactJSON(mergedEv)
	rulesRaw, _ := core.CompactJSON(rules)
	nowTS := core.TimestampSec(s.now())

	if err := s.Pool.WriteTx(r.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(r.Context(),
			`UPDATE instruments SET status=?,risk_flag=?,verified_at=?,source_url=?,rules_json=?,evidence_json=? WHERE id=?`,
			status, riskFlag, nowTS, strField(evIn, "listing_url"), string(rulesRaw), string(evRaw), ident)
		return err
	}); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	updated, _ := s.getInstrumentMap(r.Context(), ident)
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleSyncInstrument(w http.ResponseWriter, r *http.Request) {
	ident := r.PathValue("ident")
	body, _ := readJSONMap(r)
	tf := strField(body, "timeframe")
	if tf == "" {
		tf = "1d"
	}
	if tf != "1d" && tf != "15m" && tf != "60m" {
		writeErr(w, http.StatusBadRequest, "无效周期")
		return
	}
	item, err := s.getInstrumentMap(r.Context(), ident)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	res := s.Collector.SyncInstrument(r.Context(), collectors.InstrumentMeta{
		ID: ident, Symbol: strField(item, "symbol"), Market: strField(item, "market"),
		Name: strField(item, "name"), AssetClass: strField(item, "asset_class"),
	}, tf)
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleAnnouncements(w http.ResponseWriter, r *http.Request) {
	ident := r.PathValue("ident")
	item, err := s.getInstrumentMap(r.Context(), ident)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	mkt, asset := strField(item, "market"), strField(item, "asset_class")
	if (mkt != "SH" && mkt != "SZ") || (asset != "stock" && asset != "etf") {
		writeErr(w, http.StatusBadRequest, "此公告适配器仅支持境内股票和场内 ETF")
		return
	}
	nowT := s.now()
	rows, err := s.Collector.Dispatcher.Call(r.Context(), "announcements", map[string]any{
		"symbol": strField(item, "symbol"), "asset_class": asset,
		"start": nowT.AddDate(0, 0, -30).Format("20060102"), "end": nowT.Format("20060102"),
	}, 25*time.Second)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, rows)
}

func (s *Server) handleImportBars(w http.ResponseWriter, r *http.Request) {
	ident := r.PathValue("ident")
	item, err := s.getInstrumentMap(r.Context(), ident)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var payload struct {
		Timeframe string       `json:"timeframe"`
		Bars      []engine.Bar `json:"bars"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 10*1024*1024)).Decode(&payload); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体格式无效")
		return
	}
	if len(payload.Bars) == 0 || len(payload.Bars) > 10000 {
		writeErr(w, http.StatusBadRequest, "须提供1至10000根带复权口径与来源的K线")
		return
	}
	if payload.Timeframe == "" {
		payload.Timeframe = "1d"
	}
	if payload.Timeframe != "1d" && payload.Timeframe != "15m" && payload.Timeframe != "60m" {
		writeErr(w, http.StatusBadRequest, "周期不合法")
		return
	}
	if err := collectors.SaveBars(r.Context(), s.Pool, ident, payload.Bars, payload.Timeframe, strField(item, "market"), strField(item, "asset_class"), s.now()); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"imported": len(payload.Bars)})
}

func (s *Server) handleBudget(w http.ResponseWriter, r *http.Request) {
	body, err := readJSONMap(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	ident := strField(body, "instrument_id")
	if ident == "" {
		writeErr(w, http.StatusUnprocessableEntity, "缺少必填字段：instrument_id")
		return
	}
	item, err := s.getInstrumentMap(r.Context(), ident)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	priceDec, err := parseDecField(body["price"])
	if err != nil {
		writeErr(w, http.StatusBadRequest, "价格无效")
		return
	}
	var qtyPtr *int
	if qRaw, ok := body["quantity"]; ok && qRaw != nil {
		if q, ok := asInt(qRaw); ok {
			qtyPtr = &q
		}
	}
	cfg := s.Security.Settings(r.Context())
	budgetDec, _ := engine.DecFloat(cfg.Budget)
	rules := extractRules(item)
	res, err := engine.BudgetCheck(priceDec, rules, strField(item, "asset_class"), cfg.Fees, budgetDec, qtyPtr)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	reasons := s.riskReasons(item)
	outBytes, _ := json.Marshal(res)
	outMap := map[string]any{}
	_ = json.Unmarshal(outBytes, &outMap)
	outMap["risk_reasons"] = reasons
	outMap["eligible"] = res.WithinBudget && len(reasons) == 0
	writeJSON(w, http.StatusOK, outMap)
}

func (s *Server) handleMetals(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.metalRows(r.Context()))
}

func (s *Server) handleListIdeas(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.queryRows(r.Context(), `SELECT * FROM ideas ORDER BY created_at DESC LIMIT 200`))
}

func (s *Server) handleCreateIdea(w http.ResponseWriter, r *http.Request) {
	body, err := readJSONMap(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	inst := strings.ToUpper(strings.TrimSpace(strField(body, "instrument_id")))
	if strings.Contains(inst, "BTC") || strings.Contains(inst, "ETH") {
		writeErr(w, http.StatusBadRequest, "不支持虚拟货币想法")
		return
	}
	sentence := strings.TrimSpace(strField(body, "sentence"))
	if inst == "" || sentence == "" {
		writeErr(w, http.StatusBadRequest, "请填写证券标识与核心想法")
		return
	}
	ident := strings.ReplaceAll(uuid.NewString(), "-", "")
	paramsRaw, _ := core.CompactJSON(body["parameters"])
	if string(paramsRaw) == "null" {
		paramsRaw = []byte("{}")
	}
	ts := core.TimestampSec(s.now())
	if err := s.Pool.WriteTx(r.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(r.Context(),
			`INSERT INTO ideas(id,instrument_id,sentence,entry,exit_rule,wrong,counterparty,parameters_json,max_risk,sensitive_to,source_url,source_time,source_text,created_at)
			 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			ident, inst, sentence, strField(body, "entry"), strField(body, "exit_rule"), strField(body, "wrong"),
			strField(body, "counterparty"), string(paramsRaw), strField(body, "max_risk"), strField(body, "sensitive_to"),
			strField(body, "source_url"), strField(body, "source_time"), strField(body, "source_text"), ts)
		return err
	}); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	rows := s.queryRows(r.Context(), `SELECT * FROM ideas WHERE id=?`, ident)
	if len(rows) > 0 {
		writeJSON(w, http.StatusOK, rows[0])
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": ident})
}

func (s *Server) handleDeleteIdea(w http.ResponseWriter, r *http.Request) {
	ident := r.PathValue("ident")
	_ = s.Pool.WriteTx(r.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(r.Context(), `DELETE FROM ideas WHERE id=?`, ident)
		return err
	})
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func (s *Server) handleListReports(w http.ResponseWriter, r *http.Request) {
	mode := r.URL.Query().Get("mode")
	q := r.URL.Query().Get("q")
	writeJSON(w, http.StatusOK, s.queryReportSummaries(r.Context(), mode, q, 200))
}

func (s *Server) handleReportDetail(w http.ResponseWriter, r *http.Request) {
	ident := r.PathValue("ident")
	var payloadRaw string
	if err := s.Pool.ReadDB.QueryRowContext(r.Context(), `SELECT payload_json FROM reports WHERE id=?`, ident).Scan(&payloadRaw); err != nil {
		writeErr(w, http.StatusBadRequest, "报告不存在")
		return
	}
	m := map[string]any{}
	_ = json.Unmarshal([]byte(payloadRaw), &m)
	m["id"] = ident
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) handleExportReport(w http.ResponseWriter, r *http.Request) {
	ident := r.PathValue("ident")
	format := r.URL.Query().Get("format")
	if format == "" {
		format = "md"
	}
	if format != "md" && format != "html" && format != "json" {
		writeErr(w, http.StatusBadRequest, "报告或导出格式不存在")
		return
	}
	var payloadRaw, mdPath, htPath string
	if err := s.Pool.ReadDB.QueryRowContext(r.Context(), `SELECT payload_json,markdown_path,html_path FROM reports WHERE id=?`, ident).Scan(&payloadRaw, &mdPath, &htPath); err != nil {
		writeErr(w, http.StatusBadRequest, "报告或导出格式不存在")
		return
	}
	if format == "json" {
		writeAttachment(w, []byte(payloadRaw), ident+".json", "application/json")
		return
	}
	name := mdPath
	media := "text/markdown; charset=utf-8"
	if format == "html" {
		name = htPath
		media = "text/html; charset=utf-8"
	}
	raw, err := os.ReadFile(filepath.Join(s.DataDir, "reports", filepath.Base(name)))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "报告归档文件缺失")
		return
	}
	writeAttachment(w, raw, ident+"."+format, media)
}

func (s *Server) handleListJobs(w http.ResponseWriter, r *http.Request) {
	cfg := s.Security.Settings(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"schedule": map[string]any{"enabled": cfg.SchedulerOn, "morning": cfg.MorningTime, "closing": cfg.ClosingTime, "weekly": cfg.WeeklyTime, "timezone": cfg.Timezone},
		"jobs":     s.queryRows(r.Context(), `SELECT * FROM jobs ORDER BY created_at DESC LIMIT 200`),
		"logs":     s.queryRows(r.Context(), `SELECT * FROM job_logs ORDER BY id DESC LIMIT 400`),
	})
}

func (s *Server) handleEnqueueJob(w http.ResponseWriter, r *http.Request) {
	body, err := readJSONMap(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	kind := strField(body, "kind")
	if kind == "" {
		writeErr(w, http.StatusUnprocessableEntity, "缺少必填字段：kind")
		return
	}
	ident := strings.ReplaceAll(uuid.NewString(), "-", "")
	logical := fmt.Sprintf("%s:%s:%s", kind, s.now().Format("2006-01-02"), ident[:8])
	ts := core.TimestampSec(s.now())
	if err := s.Pool.WriteTx(r.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(r.Context(),
			`INSERT INTO jobs(id,logical_key,kind,status,attempts,created_at) VALUES(?,?,?,'queued',0,?)`,
			ident, logical, kind, ts)
		return err
	}); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": ident, "kind": kind, "status": "queued", "logical_key": logical})
}

func (s *Server) handleRetryJob(w http.ResponseWriter, r *http.Request) {
	ident := r.PathValue("ident")
	var kind, logical string
	if err := s.Pool.ReadDB.QueryRowContext(r.Context(), `SELECT kind,logical_key FROM jobs WHERE id=?`, ident).Scan(&kind, &logical); err != nil {
		writeErr(w, http.StatusBadRequest, "任务不存在")
		return
	}
	newID := strings.ReplaceAll(uuid.NewString(), "-", "")
	ts := core.TimestampSec(s.now())
	if err := s.Pool.WriteTx(r.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(r.Context(),
			`INSERT INTO jobs(id,logical_key,kind,status,attempts,created_at) VALUES(?,?,?,'queued',0,?)`,
			newID, "retry:"+logical+":"+newID[:6], kind, ts)
		return err
	}); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": newID, "kind": kind, "status": "queued"})
}

func (s *Server) simEnv(ctx context.Context) *engine.SimEnv {
	cfg := s.Security.Settings(ctx)
	cal, _ := collectors.CalendarContext(ctx, s.Pool, s.now())
	return &engine.SimEnv{
		Pool:        s.Pool,
		UserID:      "", // Local single-user tables
		Fees:        cfg.Fees,
		BudgetLimit: cfg.Budget,
		Now:         s.now,
		GetItem: func(c context.Context, ident string) (engine.Instrument, []string, error) {
			m, err := s.getInstrumentMap(c, ident)
			if err != nil {
				return engine.Instrument{}, nil, err
			}
			inst := engine.Instrument{
				ID: ident, Symbol: strField(m, "symbol"), Market: strField(m, "market"),
				Name: strField(m, "name"), AssetClass: strField(m, "asset_class"), Rules: extractRules(m),
			}
			return inst, s.riskReasons(m), nil
		},
		GetBars: func(c context.Context, ident string, limit int) ([]engine.Bar, error) {
			return collectors.BarsFor(c, s.Pool, ident, "1d", limit)
		},
		FreshCheck: func(_ context.Context, bar *engine.Bar) []string {
			return collectors.FreshReasons(bar, cal, s.now())
		},
	}
}

func (s *Server) handleSimulationPortfolio(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	writeJSON(w, http.StatusOK, map[string]any{
		"accounts":         s.queryRows(ctx, `SELECT * FROM accounts ORDER BY created_at DESC`),
		"lots":             s.queryRows(ctx, `SELECT * FROM lots WHERE quantity>0 ORDER BY acquired_day,id`),
		"orders":           s.queryRows(ctx, `SELECT * FROM orders ORDER BY created_at DESC LIMIT 200`),
		"ledger":           s.queryRows(ctx, `SELECT * FROM ledger ORDER BY id DESC LIMIT 200`),
		"equity_snapshots": s.queryRows(ctx, `SELECT * FROM equity_snapshots ORDER BY ts DESC LIMIT 200`),
		"rules":            s.queryRows(ctx, `SELECT * FROM price_rules ORDER BY created_at DESC LIMIT 200`),
	})
}

func (s *Server) handleCreateAccount(w http.ResponseWriter, r *http.Request) {
	body, err := readJSONMap(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	cash, err := parseFloatField(body["initial_cash"])
	if err != nil {
		writeErr(w, http.StatusBadRequest, "请显式设置正数虚拟初始资金")
		return
	}
	acc, err := s.simEnv(r.Context()).CreateAccount(r.Context(), strField(body, "name"), cash)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, acc)
}

func (s *Server) handleCreateOrder(w http.ResponseWriter, r *http.Request) {
	var in engine.OrderInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "委托参数格式错误")
		return
	}
	ord, err := s.simEnv(r.Context()).PlaceOrder(r.Context(), in)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, ord)
}

func (s *Server) handleCancelOrder(w http.ResponseWriter, r *http.Request) {
	ident := r.PathValue("ident")
	var affected int64
	_ = s.Pool.WriteTx(r.Context(), func(tx *sql.Tx) error {
		res, err := tx.ExecContext(r.Context(), `UPDATE orders SET status='cancelled',reason='用户撤销' WHERE id=? AND status='pending'`, ident)
		if err == nil {
			affected, _ = res.RowsAffected()
		}
		return err
	})
	if affected == 0 {
		writeErr(w, http.StatusBadRequest, "只有待成交委托可以撤销")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cancelled": true})
}

func (s *Server) handleCreateRule(w http.ResponseWriter, r *http.Request) {
	body, err := readJSONMap(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	itemMap, err := s.getInstrumentMap(r.Context(), strField(body, "instrument_id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if wFlag, _ := itemMap["watched"].(int64); wFlag == 0 {
		writeErr(w, http.StatusBadRequest, "只对自选里的证券启用价格规则")
		return
	}
	accID := strField(body, "account_id")
	var exists string
	if s.Pool.ReadDB.QueryRowContext(r.Context(), `SELECT id FROM accounts WHERE id=?`, accID).Scan(&exists) != nil {
		writeErr(w, http.StatusBadRequest, "虚拟账户不存在")
		return
	}
	inst := engine.Instrument{
		ID: strField(itemMap, "id"), Symbol: strField(itemMap, "symbol"), Market: strField(itemMap, "market"),
		Name: strField(itemMap, "name"), AssetClass: strField(itemMap, "asset_class"), Rules: extractRules(itemMap),
	}
	prep, err := engine.PreparePriceRule(body, inst, engine.StrategyVersion)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if prep.Kind == "ma_forward" {
		var dup string
		if s.Pool.ReadDB.QueryRowContext(r.Context(),
			`SELECT id FROM price_rules WHERE account_id=? AND instrument_id=? AND kind='ma_forward' AND status IN ('active','paused')`,
			accID, inst.ID).Scan(&dup) == nil {
			writeErr(w, http.StatusBadRequest, "同一账户同一证券只能有一条均线跟随")
			return
		}
	}
	ident := strings.ReplaceAll(uuid.NewString(), "-", "")
	paramsRaw, _ := core.CompactJSON(prep.Params)
	ts := core.TimestampSec(s.now())
	if err := s.Pool.WriteTx(r.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(r.Context(),
			`INSERT INTO price_rules(id,account_id,instrument_id,kind,params_json,status,armed_at,expires_on,max_orders,success_count,source_kind,source_id,source_note,created_at)
			 VALUES(?,?,?,?,?,'active',?,?,?,0,?,?,?,?)`,
			ident, accID, inst.ID, prep.Kind, string(paramsRaw), ts, prep.ExpiresOn, prep.MaxOrders,
			prep.SourceKind, prep.SourceID, prep.SourceNote, ts)
		return err
	}); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": ident, "account_id": accID, "instrument_id": inst.ID, "kind": prep.Kind,
		"params": prep.Params, "status": "active", "armed_at": ts, "summary": engine.SummarizePriceRule(prep.Kind, prep.Params),
	})
}

func (s *Server) handleChangeRule(w http.ResponseWriter, r *http.Request) {
	ident := r.PathValue("ident")
	action := r.PathValue("action")
	body, _ := readJSONMap(r)

	switch action {
	case "pause":
		var n int64
		_ = s.Pool.WriteTx(r.Context(), func(tx *sql.Tx) error {
			res, err := tx.ExecContext(r.Context(), `UPDATE price_rules SET status='paused' WHERE id=? AND status='active'`, ident)
			if err == nil {
				n, _ = res.RowsAffected()
			}
			return err
		})
		if n == 0 {
			writeErr(w, http.StatusBadRequest, "只有启用中的价格规则可以暂停")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"success": true})
	case "resume":
		var status, kind, accID, instID string
		var expires sql.NullString
		var succ, maxOrd int
		if err := s.Pool.ReadDB.QueryRowContext(r.Context(),
			`SELECT status,kind,account_id,instrument_id,expires_on,success_count,max_orders FROM price_rules WHERE id=?`, ident).
			Scan(&status, &kind, &accID, &instID, &expires, &succ, &maxOrd); err != nil || status != "paused" {
			writeErr(w, http.StatusBadRequest, "只有暂停中的价格规则可以恢复")
			return
		}
		if (expires.Valid && expires.String < s.now().Format("2006-01-02")) || succ >= maxOrd {
			writeErr(w, http.StatusBadRequest, "规则已到期或达到次数上限")
			return
		}
		_ = s.Pool.WriteTx(r.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(r.Context(), `UPDATE price_rules SET status='active' WHERE id=?`, ident)
			return err
		})
		writeJSON(w, http.StatusOK, map[string]any{"success": true})
	case "stop":
		var accID string
		if err := s.Pool.ReadDB.QueryRowContext(r.Context(), `SELECT account_id FROM price_rules WHERE id=?`, ident).Scan(&accID); err != nil {
			writeErr(w, http.StatusBadRequest, "价格规则不存在")
			return
		}
		cancelPending, _ := body["cancel_pending"].(bool)
		_ = s.Pool.WriteTx(r.Context(), func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(r.Context(), `UPDATE price_rules SET status='stopped' WHERE id=?`, ident); err != nil {
				return err
			}
			if cancelPending {
				rows, err := tx.QueryContext(r.Context(), `SELECT id,client_key FROM orders WHERE account_id=? AND status='pending'`, accID)
				if err == nil {
					var toCancel []string
					for rows.Next() {
						var oid, ck string
						if rows.Scan(&oid, &ck) == nil && engine.RuleIDFromClientKey(ck) == ident {
							toCancel = append(toCancel, oid)
						}
					}
					_ = rows.Close()
					for _, oid := range toCancel {
						_, _ = tx.ExecContext(r.Context(), `UPDATE orders SET status='cancelled',reason='规则已停止' WHERE id=? AND status='pending'`, oid)
					}
				}
			}
			return nil
		})
		writeJSON(w, http.StatusOK, map[string]any{"success": true})
	default:
		writeErr(w, http.StatusBadRequest, "不支持的价格规则操作")
	}
}

func (s *Server) handleListBacktests(w http.ResponseWriter, r *http.Request) {
	rows := s.queryRows(r.Context(), `SELECT id,created_at,params_json,result_json,data_hash,strategy_version FROM backtest_runs ORDER BY created_at DESC LIMIT 100`)
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		var params, res map[string]any
		_ = json.Unmarshal([]byte(strField(row, "params_json")), &params)
		_ = json.Unmarshal([]byte(strField(row, "result_json")), &res)
		out = append(out, map[string]any{
			"id": row["id"], "created_at": row["created_at"], "params": params,
			"summary": res["summary"], "validated": res["validated"],
			"strategy_version": row["strategy_version"], "data_hash": row["data_hash"],
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleCreateBacktest(w http.ResponseWriter, r *http.Request) {
	params := engine.Parameters{Fast: 5, Slow: 20, TrainRatio: 0.7, StopLossPct: 0.05, Strict: true}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&params); err != nil {
		writeErr(w, http.StatusBadRequest, "回测参数无效")
		return
	}
	itemMap, err := s.getInstrumentMap(r.Context(), params.InstrumentID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	mkt, asset := strField(itemMap, "market"), strField(itemMap, "asset_class")
	if (mkt != "SH" && mkt != "SZ") || (asset != "stock" && asset != "etf") {
		writeErr(w, http.StatusBadRequest, "仅支持境内股票和ETF的历史撮合实验")
		return
	}
	bars, err := collectors.BarsFor(r.Context(), s.Pool, params.InstrumentID, "1d", 5000)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	filtered := make([]engine.Bar, 0, len(bars))
	for _, b := range bars {
		day := b.TS[:10]
		if params.StartDate != nil && *params.StartDate != "" && day < *params.StartDate {
			continue
		}
		if params.EndDate != nil && *params.EndDate != "" && day > *params.EndDate {
			continue
		}
		filtered = append(filtered, b)
	}
	cfg := s.Security.Settings(r.Context())
	inst := engine.Instrument{
		ID: params.InstrumentID, Symbol: strField(itemMap, "symbol"), Market: mkt,
		Name: strField(itemMap, "name"), AssetClass: asset, Rules: extractRules(itemMap),
	}
	evalRes, err := engine.Evaluate(filtered, params, inst, cfg.Fees, cfg.Budget)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	barsRaw, _ := core.CompactJSON(filtered)
	sum := sha256.Sum256(barsRaw)
	dataHash := hex.EncodeToString(sum[:])

	evalBytes, _ := json.Marshal(evalRes)
	stored := map[string]any{}
	_ = json.Unmarshal(evalBytes, &stored)
	stored["data_snapshot"] = filtered
	stored["instrument_snapshot"] = inst
	stored["fee_snapshot"] = cfg.Fees
	stored["budget_snapshot"] = cfg.Budget

	ident := strings.ReplaceAll(uuid.NewString(), "-", "")
	paramsRaw, _ := core.CompactJSON(params)
	resRaw, _ := core.CompactJSON(stored)
	ts := core.TimestampSec(s.now())
	if err := s.Pool.WriteTx(r.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(r.Context(),
			`INSERT INTO backtest_runs VALUES(?,?,?,?,?,?)`,
			ident, ts, string(paramsRaw), string(resRaw), dataHash, engine.StrategyVersion)
		return err
	}); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	stored["id"] = ident
	stored["data_hash"] = dataHash
	stored["strategy_version"] = engine.StrategyVersion
	writeJSON(w, http.StatusOK, stored)
}

func (s *Server) loadBacktest(ctx context.Context, ident string) (map[string]any, error) {
	var createdAt, paramsRaw, resRaw, dataHash, stratVer string
	if err := s.Pool.ReadDB.QueryRowContext(ctx,
		`SELECT created_at,params_json,result_json,data_hash,strategy_version FROM backtest_runs WHERE id=?`, ident).
		Scan(&createdAt, &paramsRaw, &resRaw, &dataHash, &stratVer); err != nil {
		return nil, errors.New("回测不存在")
	}
	out := map[string]any{}
	_ = json.Unmarshal([]byte(resRaw), &out)
	var params map[string]any
	_ = json.Unmarshal([]byte(paramsRaw), &params)
	out["id"] = ident
	out["created_at"] = createdAt
	out["params"] = params
	out["data_hash"] = dataHash
	out["strategy_version"] = stratVer
	return out, nil
}

func (s *Server) handleGetBacktest(w http.ResponseWriter, r *http.Request) {
	out, err := s.loadBacktest(r.Context(), r.PathValue("ident"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleReproduceBacktest(w http.ResponseWriter, r *http.Request) {
	ident := r.PathValue("ident")
	var paramsRaw, resRaw, dataHash, stratVer string
	if err := s.Pool.ReadDB.QueryRowContext(r.Context(),
		`SELECT params_json,result_json,data_hash,strategy_version FROM backtest_runs WHERE id=?`, ident).
		Scan(&paramsRaw, &resRaw, &dataHash, &stratVer); err != nil {
		writeErr(w, http.StatusBadRequest, "回测不存在")
		return
	}
	if stratVer != engine.StrategyVersion {
		writeErr(w, http.StatusBadRequest, "策略版本不同，需要对应版本代码才能重演")
		return
	}
	var saved struct {
		engine.EvaluateResult
		DataSnapshot       []engine.Bar      `json:"data_snapshot"`
		InstrumentSnapshot engine.Instrument `json:"instrument_snapshot"`
		FeeSnapshot        engine.Fees       `json:"fee_snapshot"`
		BudgetSnapshot     float64           `json:"budget_snapshot"`
	}
	if err := json.Unmarshal([]byte(resRaw), &saved); err != nil {
		writeErr(w, http.StatusBadRequest, "快照解析失败")
		return
	}
	barsRaw, _ := core.CompactJSON(saved.DataSnapshot)
	sum := sha256.Sum256(barsRaw)
	if hex.EncodeToString(sum[:]) != dataHash {
		writeErr(w, http.StatusBadRequest, "历史快照哈希校验失败")
		return
	}
	var params engine.Parameters
	_ = json.Unmarshal([]byte(paramsRaw), &params)
	replayed, err := engine.Evaluate(saved.DataSnapshot, params, saved.InstrumentSnapshot, saved.FeeSnapshot, saved.BudgetSnapshot)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	a1, _ := core.CompactJSON(replayed.Full)
	b1, _ := core.CompactJSON(saved.Full)
	a2, _ := core.CompactJSON(replayed.OutOfSample)
	b2, _ := core.CompactJSON(saved.OutOfSample)
	a3, _ := core.CompactJSON(replayed.CostSensitivity)
	b3, _ := core.CompactJSON(saved.CostSensitivity)
	identical := bytes.Equal(a1, b1) && bytes.Equal(a2, b2) && bytes.Equal(a3, b3)
	writeJSON(w, http.StatusOK, map[string]any{"identical": identical, "data_hash": dataHash, "summary": replayed.Summary})
}

func (s *Server) handleExportBacktest(w http.ResponseWriter, r *http.Request) {
	ident := r.PathValue("ident")
	out, err := s.loadBacktest(r.Context(), ident)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	raw, _ := core.CompactJSON(out)
	writeAttachment(w, raw, ident+".json", "application/json")
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	cfg := s.Security.Settings(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"settings":            cfg,
		"lan_auth_configured": s.Security.LANReady(r.Context()),
		"schedule":            map[string]any{"enabled": cfg.SchedulerOn, "morning": cfg.MorningTime, "closing": cfg.ClosingTime, "weekly": cfg.WeeklyTime},
		"runtime_host":        s.BindHost,
	})
}

func (s *Server) handleSaveSettings(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		Settings Settings `json:"settings"`
		Confirm  bool     `json:"confirm"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&payload); err != nil {
		writeErr(w, http.StatusBadRequest, "配置格式无效")
		return
	}
	old := s.Security.Settings(r.Context())
	cfg := payload.Settings
	lanChanged := cfg.LANEnabled != old.LANEnabled || !slicesEqual(cfg.AllowedNetworks, old.AllowedNetworks) || cfg.ProxyHostname != old.ProxyHostname
	dangerous := lanChanged || cfg.Budget != old.Budget || cfg.Fees != old.Fees
	if dangerous && !payload.Confirm {
		writeErr(w, http.StatusBadRequest, "修改安全、预算或费用配置须明确确认")
		return
	}
	if lanChanged && !s.Security.IsLocalRequest(r) {
		writeErr(w, http.StatusBadRequest, "局域网安全配置只能在本机修改")
		return
	}
	if cfg.LANEnabled && !s.Security.LANReady(r.Context()) {
		writeErr(w, http.StatusBadRequest, "启用局域网前须在本机设置至少12位管理员密码")
		return
	}
	if err := s.Security.SaveSettings(r.Context(), cfg); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"saved": true, "restart_required": cfg.LANEnabled != old.LANEnabled})
}

func (s *Server) handleSetPassword(w http.ResponseWriter, r *http.Request) {
	if !s.Security.IsLocalRequest(r) {
		writeErr(w, http.StatusBadRequest, "访问密码只能在本机设置")
		return
	}
	body, err := readJSONMap(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	role := strField(body, "role")
	if role == "" {
		role = "admin"
	}
	if err := s.Security.ConfigurePassword(r.Context(), strField(body, "password"), role); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"saved": true})
}

func (s *Server) handleExportConfig(w http.ResponseWriter, r *http.Request) {
	raw, _ := core.CompactJSON(s.Security.Settings(r.Context()))
	writeAttachment(w, raw, "stockai-config.json", "application/json")
}

func (s *Server) handleListBackups(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.Maintenance.ListBackups())
}

func (s *Server) handleCreateBackup(w http.ResponseWriter, r *http.Request) {
	res, err := s.Maintenance.CreateBackup(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleDownloadBackup(w http.ResponseWriter, r *http.Request) {
	ident := r.PathValue("ident")
	p, err := s.Maintenance.BackupPath(ident)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "备份不存在")
		return
	}
	writeAttachment(w, raw, "stockai-backup-"+ident+".zip", "application/zip")
}

func (s *Server) handleRestoreBackup(w http.ResponseWriter, r *http.Request) {
	if !s.Security.IsLocalRequest(r) {
		writeErr(w, http.StatusBadRequest, "恢复数据库只能在本机执行")
		return
	}
	body, err := readJSONMap(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := s.Maintenance.RestoreBackup(r.Context(), r.PathValue("ident"), strField(body, "confirmation"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleListNotifications(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.queryRows(r.Context(), `SELECT id,ts,level,message,read FROM notifications ORDER BY id DESC LIMIT 100`))
}

func (s *Server) handleReadNotifications(w http.ResponseWriter, r *http.Request) {
	_ = s.Pool.WriteTx(r.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(r.Context(), `UPDATE notifications SET read=1`)
		return err
	})
	writeJSON(w, http.StatusOK, map[string]any{"read": true})
}

// --- Helpers ---

func (s *Server) getInstrumentMap(ctx context.Context, ident string) (map[string]any, error) {
	rows := s.queryRows(ctx, `SELECT * FROM instruments WHERE id=?`, ident)
	if len(rows) == 0 {
		return nil, errors.New("证券不存在")
	}
	row := rows[0]
	var rules map[string]any
	var ev map[string]any
	_ = json.Unmarshal([]byte(strField(row, "rules_json")), &rules)
	_ = json.Unmarshal([]byte(strField(row, "evidence_json")), &ev)
	if rules == nil {
		rules = map[string]any{}
	}
	if ev == nil {
		ev = map[string]any{}
	}
	delete(row, "rules_json")
	delete(row, "evidence_json")
	row["rules"] = rules
	row["evidence"] = ev
	return row, nil
}

func (s *Server) watchRows(ctx context.Context) []map[string]any {
	cfg := s.Security.Settings(ctx)
	cal, _ := collectors.CalendarContext(ctx, s.Pool, s.now())
	rows := s.queryRows(ctx, `SELECT id FROM instruments WHERE watched=1 ORDER BY pinned DESC,group_name,symbol`)
	out := make([]map[string]any, 0, len(rows))
	budgetDec, _ := engine.DecFloat(cfg.Budget)

	for _, r := range rows {
		ident := strField(r, "id")
		item, err := s.getInstrumentMap(ctx, ident)
		if err != nil {
			continue
		}
		bars, _ := collectors.BarsFor(ctx, s.Pool, ident, "1d", 2)
		var lastBar *engine.Bar
		if len(bars) > 0 {
			b := bars[len(bars)-1]
			lastBar = &b
		}
		mkt, asset := strField(item, "market"), strField(item, "asset_class")
		ordinary := (mkt == "SH" || mkt == "SZ") && (asset == "stock" || asset == "etf")

		var quote any = lastBar
		if lastBar == nil {
			var obsRaw string
			if s.Pool.ReadDB.QueryRowContext(ctx, `SELECT payload_json FROM market_quotes WHERE instrument_id=?`, ident).Scan(&obsRaw) == nil {
				var q map[string]any
				if json.Unmarshal([]byte(obsRaw), &q) == nil {
					quote = q
				}
			}
		}
		var est any
		if lastBar != nil && ordinary {
			if pDec, err := engine.DecFloat(lastBar.Close); err == nil {
				if br, err := engine.BudgetCheck(pDec, extractRules(item), asset, cfg.Fees, budgetDec, nil); err == nil {
					est = br
				}
			}
		}
		var change any
		if len(bars) > 1 && bars[len(bars)-2].Close > 0 {
			ch := (bars[len(bars)-1].Close/bars[len(bars)-2].Close - 1) * 100
			change = math.Round(ch*1000) / 1000
		}
		reasons := []string{"仅供独立观察，不参与普通模拟候选"}
		if ordinary {
			reasons = append(s.riskReasons(item), collectors.FreshReasons(lastBar, cal, s.now())...)
		}
		item["quote"] = quote
		item["change_pct"] = change
		item["budget"] = est
		item["observation_only"] = !ordinary
		item["exclusion_reasons"] = reasons
		out = append(out, item)
	}
	return out
}

func (s *Server) metalRows(ctx context.Context) []map[string]any {
	at := s.now()
	out := make([]map[string]any, 0, len(engine.MetalNames))
	for _, entry := range engine.MetalNames {
		var raw string
		if s.Pool.ReadDB.QueryRowContext(ctx, `SELECT payload_json FROM market_quotes WHERE instrument_id=?`, entry.ID).Scan(&raw) == nil {
			m := map[string]any{}
			if json.Unmarshal([]byte(raw), &m) == nil {
				var mq engine.MarketQuote
				_ = json.Unmarshal([]byte(raw), &mq)
				m["stale"] = engine.QuoteStale(mq, at, 24)
				out = append(out, m)
				continue
			}
		}
		out = append(out, map[string]any{
			"id": entry.ID, "price": nil, "status": "unavailable", "stale": true,
			"name": entry.Name, "message": "未取得具有报价时间的行情",
		})
	}
	return out
}

func (s *Server) riskReasons(item map[string]any) []string {
	errs := make([]string, 0)
	mkt, asset := strField(item, "market"), strField(item, "asset_class")
	if (mkt != "SH" && mkt != "SZ") || (asset != "stock" && asset != "etf") {
		errs = append(errs, "仅供观察，不支持普通模拟买入")
	}
	status := strField(item, "status")
	if status != "active" {
		msg := "交易状态不允许买入"
		switch status {
		case "unknown":
			msg = "交易状态未核验"
		case "suspended":
			msg = "停牌"
		case "delisted":
			msg = "已退市"
		}
		errs = append(errs, msg)
	}
	if strField(item, "risk_flag") != "clear" {
		errs = append(errs, "风险警示或公告尚未核验")
	}
	rules := extractRules(item)
	if !rules.Verified {
		errs = append(errs, "产品交易规则尚未核验")
	}
	return errs
}

func (s *Server) queryReportSummaries(ctx context.Context, mode, q string, limit int) []map[string]any {
	like := "%" + q + "%"
	rows := s.queryRows(ctx,
		`SELECT id,mode,report_date,generated_at,payload_json FROM reports
		 WHERE (?='' OR mode=?) AND (report_date LIKE ? OR payload_json LIKE ?)
		 ORDER BY generated_at DESC LIMIT ?`, mode, mode, like, like, limit)
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		var p map[string]any
		_ = json.Unmarshal([]byte(strField(r, "payload_json")), &p)
		cands, _ := p["candidates"].([]any)
		out = append(out, map[string]any{
			"id": r["id"], "mode": r["mode"], "report_date": r["report_date"], "generated_at": r["generated_at"],
			"summary": p["summary"], "candidate_count": len(cands), "ai_status": p["ai_status"],
		})
	}
	return out
}

func (s *Server) queryRows(ctx context.Context, query string, args ...any) []map[string]any {
	rows, err := s.Pool.ReadDB.QueryContext(ctx, query, args...)
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	out := make([]map[string]any, 0)
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if rows.Scan(ptrs...) != nil {
			continue
		}
		m := make(map[string]any, len(cols))
		for i, c := range cols {
			if b, ok := vals[i].([]byte); ok {
				m[c] = string(b)
			} else {
				m[c] = vals[i]
			}
		}
		out = append(out, m)
	}
	return out
}

func extractRules(item map[string]any) engine.Rules {
	b, _ := json.Marshal(item["rules"])
	r := engine.Rules{LotSize: 100, QuantityStep: 100, PriceTick: "0.01", SettlementDays: 1, LimitPct: 0.1}
	_ = json.Unmarshal(b, &r)
	return r
}

func toMarketQuotes(rows []map[string]any) []engine.MarketQuote {
	b, _ := json.Marshal(rows)
	var out []engine.MarketQuote
	_ = json.Unmarshal(b, &out)
	return out
}

func resampleWeekly(bars []engine.Bar) []engine.Bar {
	if len(bars) == 0 {
		return []engine.Bar{}
	}
	type wkKey struct{ year, week int }
	order := make([]wkKey, 0)
	buckets := make(map[wkKey]engine.Bar)
	for _, b := range bars {
		t, err := core.ParseISO8601(b.TS, core.ShanghaiTZ)
		if err != nil {
			continue
		}
		yr, wk := t.ISOWeek()
		k := wkKey{yr, wk}
		cur, exists := buckets[k]
		if !exists {
			order = append(order, k)
			buckets[k] = b
			continue
		}
		if b.High > cur.High {
			cur.High = b.High
		}
		if b.Low < cur.Low {
			cur.Low = b.Low
		}
		cur.Close = b.Close
		cur.TS = b.TS
		cur.Volume += b.Volume
		buckets[k] = cur
	}
	out := make([]engine.Bar, 0, len(order))
	for _, k := range order {
		out = append(out, buckets[k])
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TS < out[j].TS })
	return out
}

func readJSONMap(r *http.Request) (map[string]any, error) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 10*1024*1024))
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil
	}
	var m map[string]any
	if err := core.DecodeJSONUseNumber(raw, &m); err != nil {
		return nil, errors.New("请求体 JSON 格式错误")
	}
	return m, nil
}

func strField(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

func parseFloatField(v any) (float64, error) {
	switch x := v.(type) {
	case float64:
		return x, nil
	case int:
		return float64(x), nil
	case json.Number:
		return x.Float64()
	case string:
		return strconv.ParseFloat(strings.TrimSpace(x), 64)
	default:
		return 0, errors.New("invalid number")
	}
}

func parseDecField(v any) (decimal.Decimal, error) {
	f, err := parseFloatField(v)
	if err != nil {
		return decimal.Zero, err
	}
	return engine.DecFloat(f)
}

func asInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case json.Number:
		i, err := x.Int64()
		return int(i), err == nil
	case float64:
		if math.Trunc(x) == x {
			return int(x), true
		}
		return 0, false
	default:
		return 0, false
	}
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	b, err := core.CompactJSON(payload)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func writeErr(w http.ResponseWriter, status int, detail string) {
	if len([]rune(detail)) > 2000 {
		detail = string([]rune(detail)[:2000])
	}
	writeJSON(w, status, map[string]any{"detail": detail})
}

func writeAttachment(w http.ResponseWriter, data []byte, filename, mediaType string) {
	w.Header().Set("Content-Type", mediaType)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}
