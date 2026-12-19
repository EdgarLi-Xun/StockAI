package cloud

import (
	"bytes"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/EdgarLi-Xun/StockAI/go/internal/engine"
	"github.com/google/uuid"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

func (s *Server) registerMarketRoutes() {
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
}
