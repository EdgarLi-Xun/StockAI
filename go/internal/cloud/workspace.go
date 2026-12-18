package cloud

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/EdgarLi-Xun/StockAI/go/internal/engine"
	"github.com/google/uuid"
)

// OwnedReportRow fetches a personal_reports row verifying user_id ownership.
func OwnedReportRow(ctx context.Context, store *Store, uid, ident string) (map[string]any, error) {
	var id, userID, seriesID, mode, reportDate, genAt, payloadJSON, mdPath, htmlPath string
	var version int
	var parentID, jobID sql.NullString
	err := store.Pool.ReadDB.QueryRowContext(ctx,
		`SELECT id,user_id,series_id,version,parent_id,job_id,mode,report_date,generated_at,payload_json,markdown_path,html_path
		 FROM personal_reports WHERE id=? AND user_id=?`, ident, uid,
	).Scan(&id, &userID, &seriesID, &version, &parentID, &jobID, &mode, &reportDate, &genAt, &payloadJSON, &mdPath, &htmlPath)
	if err != nil {
		return nil, NewAuthError("NOT_FOUND", "记录不存在", 404)
	}
	return map[string]any{
		"id": id, "user_id": userID, "series_id": seriesID, "version": version,
		"parent_id": nullableStr(parentID), "job_id": nullableStr(jobID), "mode": mode,
		"report_date": reportDate, "generated_at": genAt, "payload_json": payloadJSON,
		"markdown_path": mdPath, "html_path": htmlPath,
	}, nil
}

// DashboardReports returns recent report summaries and the latest report's candidate list.
func DashboardReports(ctx context.Context, store *Store, uid string, limit int) ([]map[string]any, []any, error) {
	if limit <= 0 {
		limit = 5
	}
	rows, err := store.Pool.ReadDB.QueryContext(ctx,
		`SELECT id,series_id,version,parent_id,mode,report_date,generated_at,
		        COALESCE(json_extract(payload_json,'$.summary'),'研究归档'),
		        COALESCE(json_extract(payload_json,'$.ai_status'),'fallback'),
		        json_extract(payload_json,'$.ai_error'),
		        COALESCE(json_array_length(payload_json,'$.candidates'),0)
		 FROM personal_reports WHERE user_id=? ORDER BY generated_at DESC LIMIT ?`, uid, limit)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	reports := []map[string]any{}
	for rows.Next() {
		var id, seriesID, mode, reportDate, genAt, summary, aiStatus string
		var version, candCount int
		var parentID, aiErr sql.NullString
		if err := rows.Scan(&id, &seriesID, &version, &parentID, &mode, &reportDate, &genAt, &summary, &aiStatus, &aiErr, &candCount); err != nil {
			return nil, nil, err
		}
		reports = append(reports, map[string]any{
			"id": id, "series_id": seriesID, "version": version, "parent_id": nullableStr(parentID),
			"mode": mode, "report_date": reportDate, "generated_at": genAt,
			"summary": summary, "ai_status": aiStatus, "ai_error": nullableStr(aiErr), "candidate_count": candCount,
		})
	}
	candidates := []any{}
	if len(reports) > 0 {
		var candRaw sql.NullString
		if err := store.Pool.ReadDB.QueryRowContext(ctx, `SELECT json_extract(payload_json,'$.candidates') FROM personal_reports WHERE id=? AND user_id=?`, reports[0]["id"], uid).Scan(&candRaw); err == nil && candRaw.Valid {
			var parsed []any
			if json.Unmarshal([]byte(candRaw.String), &parsed) == nil {
				candidates = parsed
			}
		}
	}
	return reports, candidates, nil
}

// ReportList lists uid's personal reports filtered by optional mode and search query q.
func ReportList(ctx context.Context, store *Store, uid, mode, q string) ([]map[string]any, error) {
	query := `SELECT id,series_id,version,parent_id,mode,report_date,generated_at,payload_json FROM personal_reports WHERE user_id=?`
	args := []any{uid}
	if mode != "" {
		query += ` AND mode=?`
		args = append(args, mode)
	}
	query += ` ORDER BY generated_at DESC`
	rows, err := store.Pool.ReadDB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	qFold := strings.ToLower(strings.TrimSpace(q))
	out := []map[string]any{}
	for rows.Next() {
		var id, seriesID, m, reportDate, genAt, payloadJSON string
		var version int
		var parentID sql.NullString
		if err := rows.Scan(&id, &seriesID, &version, &parentID, &m, &reportDate, &genAt, &payloadJSON); err != nil {
			return nil, err
		}
		if qFold != "" && !strings.Contains(strings.ToLower(payloadJSON), qFold) {
			continue
		}
		var payload map[string]any
		_ = json.Unmarshal([]byte(payloadJSON), &payload)
		summary := strVal(payload["summary"])
		if summary == "" {
			summary = "研究归档"
		}
		aiStatus := strVal(payload["ai_status"])
		if aiStatus == "" {
			aiStatus = "fallback"
		}
		cands, _ := payload["candidates"].([]any)
		out = append(out, map[string]any{
			"id": id, "series_id": seriesID, "version": version, "parent_id": nullableStr(parentID),
			"mode": m, "report_date": reportDate, "generated_at": genAt,
			"summary": summary, "ai_status": aiStatus, "ai_error": payload["ai_error"], "candidate_count": len(cands),
		})
	}
	return out, rows.Err()
}

// ReportDetail returns the full payload and series version list for an owned report.
func ReportDetail(ctx context.Context, store *Store, uid, ident string) (map[string]any, error) {
	row, err := OwnedReportRow(ctx, store, uid, ident)
	if err != nil {
		return nil, err
	}
	var payload map[string]any
	_ = json.Unmarshal([]byte(strVal(row["payload_json"])), &payload)
	if payload == nil {
		payload = map[string]any{}
	}
	delete(payload, "source_facts")

	vRows, err := store.Pool.ReadDB.QueryContext(ctx,
		`SELECT id,version,parent_id,generated_at FROM personal_reports WHERE user_id=? AND series_id=? ORDER BY version`,
		uid, row["series_id"])
	if err != nil {
		return nil, err
	}
	defer func() { _ = vRows.Close() }()
	versions := []map[string]any{}
	for vRows.Next() {
		var vid, genAt string
		var ver int
		var pid sql.NullString
		if err := vRows.Scan(&vid, &ver, &pid, &genAt); err == nil {
			versions = append(versions, map[string]any{"id": vid, "version": ver, "parent_id": nullableStr(pid), "generated_at": genAt})
		}
	}

	out := map[string]any{}
	for k, v := range payload {
		out[k] = v
	}
	out["id"] = row["id"]
	out["user_id"] = row["user_id"]
	out["series_id"] = row["series_id"]
	out["version"] = row["version"]
	out["parent_id"] = row["parent_id"]
	out["job_id"] = row["job_id"]
	out["mode"] = row["mode"]
	out["report_date"] = row["report_date"]
	out["generated_at"] = row["generated_at"]
	out["versions"] = versions
	return out, nil
}

// BuildReportFacts builds deterministic rule-based research facts for uid matching backend/cloud/workspace.py facts().
func BuildReportFacts(ctx context.Context, store *Store, uid, mode string, prefs Preferences) (map[string]any, error) {
	nowAt := core.NowShanghai()
	cal := MarketCalendar(ctx, store, nowAt)
	watchRows, err := WatchRows(ctx, store, uid)
	if err != nil {
		return nil, err
	}
	candidates := []map[string]any{}
	excluded := []map[string]any{}
	sources := []map[string]any{}
	watch := []map[string]any{}
	aux := []map[string]any{}
	budgetDec, _ := engine.DecFloat(prefs.Budget)

	for _, item := range watchRows {
		iid := strVal(item["id"])
		watch = append(watch, map[string]any{
			"instrument_id": iid, "symbol": item["symbol"], "market": item["market"],
			"asset_class": item["asset_class"], "official_name": item["name"],
		})
		mkt := strVal(item["market"])
		ac := strVal(item["asset_class"])
		bars, _ := BarsFor(ctx, store, iid, "1d", 260)
		var last map[string]any
		if len(bars) > 0 {
			last = bars[len(bars)-1]
		}
		if (mkt != "SH" && mkt != "SZ") || (ac != "stock" && ac != "etf") {
			aux = append(aux, map[string]any{
				"instrument_id": iid, "name": item["name"], "symbol": item["symbol"],
				"market": mkt, "asset_class": ac, "observation_only": true,
			})
			continue
		}
		reasons := append(RiskReasons(item, prefs, nowAt), FreshReasons(last, cal)...)
		ebars := ToEngineBars(bars)
		ind := engine.ComputeIndicators(ebars)
		reasons = append(reasons, ind.Missing...)
		var estimate *engine.BudgetResult
		sid := ""
		if last != nil {
			sid = fmt.Sprintf("s%d", len(sources)+1)
			sources = append(sources, map[string]any{
				"id": sid, "instrument_id": iid, "url": last["source_url"],
				"source": last["source"], "quote_time": last["ts"],
				"collected_at": last["fetched_at"], "adjustment": last["adjustment"],
			})
			priceDec, pErr := engine.DecFloat(floatVal(last["close"]))
			if pErr != nil {
				reasons = append(reasons, pErr.Error())
			} else {
				est, err := engine.BudgetCheck(priceDec, ParseEngineRules(item), ac, prefs.Fees, budgetDec, nil)
				if err != nil {
					reasons = append(reasons, err.Error())
				} else {
					estimate = &est
					if !est.WithinBudget {
						reasons = append(reasons, "最低合法数量及预计买入费用超过单只预算")
					}
				}
			}
			amt, hasAmt := last["amount"].(float64)
			if !hasAmt || amt < prefs.MinDailyAmount {
				reasons = append(reasons, "成交额不足或流动性字段缺失")
			}
		}
		pts := 0.0
		if len(ebars) > 0 {
			pts = engine.TechnicalScore(ebars, ind.Latest)
		}
		if pts < 60 {
			reasons = append(reasons, "趋势与成交量评分未达到60分（非上涨概率）")
		}
		if len(reasons) > 0 {
			excluded = append(excluded, map[string]any{
				"instrument_id": iid, "name": item["name"], "reasons": reasons,
			})
			continue
		}
		candidates = append(candidates, map[string]any{
			"instrument_id":   iid,
			"symbol":          item["symbol"],
			"name":            item["name"],
			"asset_class":     ac,
			"price":           floatVal(last["close"]),
			"quote_time":      last["ts"],
			"source_url":      last["source_url"],
			"source_ids":      []string{sid},
			"quantity":        estimate.MaxQuantity,
			"budget":          estimate,
			"score":           pts,
			"indicators":      ind.Latest,
			"status":          "verified",
			"rules":           item["rules"],
			"evidence":        item["evidence"],
			"verified_at":     item["verified_at"],
			"rationale":       "趋势、成交量与预算规则同时通过。",
			"counterargument": "历史形态不代表未来表现，费用和跳空会改变可执行性。",
			"invalidation":    "风险、行情或预算条件变化时失效。",
		})
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		return floatVal(candidates[i]["score"]) > floatVal(candidates[j]["score"])
	})
	if len(candidates) > 3 {
		for _, c := range candidates[3:] {
			excluded = append(excluded, map[string]any{
				"instrument_id": c["instrument_id"], "name": c["name"],
				"reasons": []string{"本次排名未进入最多3只的研究名额"},
			})
		}
		candidates = candidates[:3]
	}

	simPortfolio, _ := CloudPortfolio(ctx, store, uid)
	quotes := MetalQuotes(ctx, store)
	missingData := []string{}
	if v, _ := cal["calendar_verified"].(bool); !v {
		missingData = append(missingData, "交易日历未覆盖报告日期")
	}
	summaryText := fmt.Sprintf("本次规则筛选完成：共检查 %d 只自选，保留 %d 只候选，排除 %d 只。", len(watchRows), len(candidates), len(excluded))
	return map[string]any{
		"mode":              mode,
		"report_date":       cal["date"],
		"generated_at":      core.TimestampSec(nowAt),
		"calendar":          cal,
		"budget_limit":      prefs.Budget,
		"candidate_limit":   3,
		"candidates":        candidates,
		"excluded":          excluded,
		"auxiliary_markets": aux,
		"watchlist":         watch,
		"sources":           sources,
		"fees":              prefs.Fees,
		"strategy_version":  StrategyVersion,
		"app_version":       Version,
		"missing_data":      missingData,
		"simulation":        simPortfolio,
		"metals":            quotes,
		"summary":           summaryText,
		"ai_status":         "fallback",
		"ai_error":          nil,
	}, nil
}

// ArchiveReport persists a report's markdown, HTML, SQLite rows, and optionally queues a report email.
func ArchiveReport(ctx context.Context, store *Store, keys *core.Keyring, uid, mode, jobID, parentID string, payload map[string]any) (string, error) {
	reportID := strings.ReplaceAll(uuid.NewString(), "-", "")
	reportDate := strVal(payload["report_date"])
	if reportDate == "" {
		reportDate = core.NowShanghai().Format("2006-01-02")
	}
	genAt := strVal(payload["generated_at"])
	if genAt == "" {
		genAt = core.TimestampSec(core.NowShanghai())
	}

	mdRel := filepath.ToSlash(filepath.Join("reports", uid, reportID+".md"))
	htmlRel := filepath.ToSlash(filepath.Join("reports", uid, reportID+".html"))
	mdContent := renderReportMarkdown(payload)
	htmlContent := "<!doctype html><html lang=\"zh-CN\"><head><meta charset=\"utf-8\"><title>StockAI 研究报告</title></head><body><pre>" + html.EscapeString(mdContent) + "</pre></body></html>"

	mdAbs, err := SafeRelativeFile(store.Cfg.DataDir, mdRel)
	if err != nil {
		return "", err
	}
	htmlAbs, err := SafeRelativeFile(store.Cfg.DataDir, htmlRel)
	if err != nil {
		return "", err
	}
	if err := core.AtomicPrivate(mdAbs, []byte(mdContent)); err != nil {
		return "", err
	}
	if err := core.AtomicPrivate(htmlAbs, []byte(htmlContent)); err != nil {
		return "", err
	}

	payloadBytes, err := core.CanonicalJSON(payload)
	if err != nil {
		return "", err
	}

	err = store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		var seriesID string
		err := tx.QueryRowContext(ctx, `SELECT id FROM report_series WHERE user_id=? AND kind=? AND target_date=?`, uid, mode, reportDate).Scan(&seriesID)
		if errors.Is(err, sql.ErrNoRows) {
			seriesID = strings.ReplaceAll(uuid.NewString(), "-", "")
			if _, err := tx.ExecContext(ctx, `INSERT INTO report_series(id,user_id,kind,target_date) VALUES(?,?,?,?)`, seriesID, uid, mode, reportDate); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		var maxVer int
		_ = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(version),0) FROM personal_reports WHERE series_id=?`, seriesID).Scan(&maxVer)
		ver := maxVer + 1
		var pid, jid any
		if parentID != "" {
			pid = parentID
		}
		if jobID != "" {
			jid = jobID
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO personal_reports(id,user_id,series_id,version,parent_id,job_id,mode,report_date,generated_at,payload_json,markdown_path,html_path)
			 VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
			reportID, uid, seriesID, ver, pid, jid, mode, reportDate, genAt, string(payloadBytes), mdRel, htmlRel,
		); err != nil {
			return err
		}
		if cands, ok := payload["candidates"].([]map[string]any); ok {
			for _, c := range cands {
				cb, _ := core.CanonicalJSON(c)
				_, _ = tx.ExecContext(ctx, `INSERT OR REPLACE INTO personal_candidates(report_id,user_id,instrument_id,payload_json) VALUES(?,?,?,?)`,
					reportID, uid, strVal(c["instrument_id"]), string(cb))
			}
		}
		_ = QueueReport(ctx, store, keys, tx, uid, reportID, core.StampUTC(time.Time{}))
		return nil
	})
	return reportID, err
}

func renderReportMarkdown(payload map[string]any) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("# StockAI 研究报告 (%s · %s)\n\n", strVal(payload["mode"]), strVal(payload["report_date"])))
	b.WriteString(strVal(payload["summary"]) + "\n\n")
	if cands, ok := payload["candidates"].([]map[string]any); ok && len(cands) > 0 {
		b.WriteString("## 候选标的\n")
		for _, c := range cands {
			b.WriteString(fmt.Sprintf("- %s (%s): 价格 %.3f, 评分 %v\n", strVal(c["name"]), strVal(c["instrument_id"]), floatVal(c["price"]), c["score"]))
		}
	}
	return b.String()
}

// NewCloudSimEnv builds an engine.SimEnv scoped to uid for cloud simulation operations.
func NewCloudSimEnv(store *Store, uid string, prefs Preferences) *engine.SimEnv {
	return &engine.SimEnv{
		Pool:        store.Pool,
		UserID:      uid,
		Fees:        prefs.Fees,
		BudgetLimit: prefs.Budget,
		Now:         core.NowShanghai,
		GetItem: func(ctx context.Context, ident string) (engine.Instrument, []string, error) {
			item, err := LoadInstrument(ctx, store, ident)
			if err != nil {
				return engine.Instrument{}, nil, err
			}
			return ToEngineInstrument(item), RiskReasons(item, prefs, core.NowShanghai()), nil
		},
		GetBars: func(ctx context.Context, ident string, limit int) ([]engine.Bar, error) {
			bars, err := BarsFor(ctx, store, ident, "1d", limit)
			if err != nil {
				return nil, err
			}
			return ToEngineBars(bars), nil
		},
		FreshCheck: func(ctx context.Context, bar *engine.Bar) []string {
			cal := MarketCalendar(ctx, store, core.NowShanghai())
			var bMap map[string]any
			if bar != nil {
				bMap = map[string]any{"ts": bar.TS, "quality": bar.Quality}
			}
			return FreshReasons(bMap, cal)
		},
	}
}

// CloudPortfolio reads uid's virtual simulation accounts, orders, positions, ledger, equity, and price rules.
func CloudPortfolio(ctx context.Context, store *Store, uid string) (map[string]any, error) {
	accounts := []map[string]any{}
	aRows, err := store.Pool.ReadDB.QueryContext(ctx, `SELECT id,user_id,name,initial_cash,cash,created_at FROM sim_accounts WHERE user_id=? ORDER BY created_at`, uid)
	if err != nil {
		return nil, err
	}
	for aRows.Next() {
		var id, u, name, ic, cash, ca string
		if err := aRows.Scan(&id, &u, &name, &ic, &cash, &ca); err == nil {
			accounts = append(accounts, map[string]any{"id": id, "user_id": u, "name": name, "initial_cash": ic, "cash": cash, "created_at": ca})
		}
	}
	_ = aRows.Close()

	orders := []map[string]any{}
	oRows, err := store.Pool.ReadDB.QueryContext(ctx,
		`SELECT id,account_id,instrument_id,side,quantity,limit_price,stop_loss,status,created_at,filled_at,fill_price,fees,cost,reason
		 FROM sim_orders WHERE user_id=? ORDER BY created_at DESC LIMIT 200`, uid)
	if err == nil {
		for oRows.Next() {
			var id, aid, iid, side, lp, st, ca string
			var qty int
			var sl, fa, fp, fees, cost, reason sql.NullString
			if err := oRows.Scan(&id, &aid, &iid, &side, &qty, &lp, &sl, &st, &ca, &fa, &fp, &fees, &cost, &reason); err == nil {
				orders = append(orders, map[string]any{
					"id": id, "account_id": aid, "instrument_id": iid, "side": side, "quantity": qty,
					"limit_price": lp, "stop_loss": nullableStr(sl), "status": st, "created_at": ca,
					"filled_at": nullableStr(fa), "fill_price": nullableStr(fp), "fees": nullableStr(fees),
					"cost": nullableStr(cost), "reason": nullableStr(reason),
				})
			}
		}
		_ = oRows.Close()
	}

	positions := []map[string]any{}
	pRows, err := store.Pool.ReadDB.QueryContext(ctx,
		`SELECT account_id,instrument_id,SUM(quantity),MIN(acquired_day) FROM sim_lots WHERE user_id=? AND quantity>0 GROUP BY account_id,instrument_id`, uid)
	if err == nil {
		for pRows.Next() {
			var aid, iid, acq string
			var qty int
			if err := pRows.Scan(&aid, &iid, &qty, &acq); err == nil {
				positions = append(positions, map[string]any{"account_id": aid, "instrument_id": iid, "quantity": qty, "acquired_day": acq})
			}
		}
		_ = pRows.Close()
	}

	rules := []map[string]any{}
	rRows, err := store.Pool.ReadDB.QueryContext(ctx,
		`SELECT id,account_id,instrument_id,kind,params_json,status,armed_at,expires_on,max_orders,success_count,source_kind,source_note,created_at
		 FROM sim_price_rules WHERE user_id=? ORDER BY created_at DESC`, uid)
	if err == nil {
		for rRows.Next() {
			var id, aid, iid, kind, pj, st, armed, sk, sn, ca string
			var exp sql.NullString
			var maxOrd, succ int
			if err := rRows.Scan(&id, &aid, &iid, &kind, &pj, &st, &armed, &exp, &maxOrd, &succ, &sk, &sn, &ca); err == nil {
				var params map[string]any
				_ = json.Unmarshal([]byte(pj), &params)
				rules = append(rules, map[string]any{
					"id": id, "account_id": aid, "instrument_id": iid, "kind": kind, "params": params,
					"status": st, "armed_at": armed, "expires_on": nullableStr(exp), "max_orders": maxOrd,
					"success_count": succ, "source_kind": sk, "source_note": sn, "created_at": ca,
				})
			}
		}
		_ = rRows.Close()
	}

	return map[string]any{
		"accounts":  accounts,
		"orders":    orders,
		"positions": positions,
		"rules":     rules,
	}, nil
}

// CreateSimAccount creates a personal virtual simulation account.
func CreateSimAccount(ctx context.Context, store *Store, uid, name string, initialCash float64) (engine.SimAccount, error) {
	prefs, err := GetPreferences(ctx, store, uid)
	if err != nil {
		return engine.SimAccount{}, err
	}
	ul := store.Pool.UserLock(uid)
	ul.Lock()
	defer ul.Unlock()
	return NewCloudSimEnv(store, uid, prefs).CreateAccount(ctx, name, initialCash)
}

// CreateSimOrder places a personal virtual order using engine.SimEnv.PlaceOrder.
func CreateSimOrder(ctx context.Context, store *Store, uid string, in engine.OrderInput) (engine.SimOrder, error) {
	prefs, err := GetPreferences(ctx, store, uid)
	if err != nil {
		return engine.SimOrder{}, err
	}
	ul := store.Pool.UserLock(uid)
	ul.Lock()
	defer ul.Unlock()
	return NewCloudSimEnv(store, uid, prefs).PlaceOrder(ctx, in)
}

// MatchSimOrders matches pending simulation orders for uid and records an equity snapshot.
func MatchSimOrders(ctx context.Context, store *Store, uid string) ([]engine.MatchFill, error) {
	prefs, err := GetPreferences(ctx, store, uid)
	if err != nil {
		return nil, err
	}
	ul := store.Pool.UserLock(uid)
	ul.Lock()
	defer ul.Unlock()
	env := NewCloudSimEnv(store, uid, prefs)
	fills, err := env.MatchOrders(ctx)
	if err != nil {
		return nil, err
	}
	_ = env.SnapshotEquity(ctx)
	return fills, nil
}

// CancelSimOrder cancels a pending simulation order owned by uid.
func CancelSimOrder(ctx context.Context, store *Store, uid, orderID string) (map[string]any, error) {
	ul := store.Pool.UserLock(uid)
	ul.Lock()
	defer ul.Unlock()
	err := store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		var status string
		if err := tx.QueryRowContext(ctx, `SELECT status FROM sim_orders WHERE id=? AND user_id=?`, orderID, uid).Scan(&status); err != nil {
			return NewAuthError("NOT_FOUND", "记录不存在", 404)
		}
		if status != "pending" {
			return errors.New("只能撤销待成交委托")
		}
		_, err := tx.ExecContext(ctx, `UPDATE sim_orders SET status='cancelled' WHERE id=? AND user_id=?`, orderID, uid)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": orderID, "status": "cancelled"}, nil
}

// CreateSimPriceRule validates and persists a personal simulation price rule.
func CreateSimPriceRule(ctx context.Context, store *Store, uid string, payload map[string]any) (map[string]any, error) {
	accountID := strVal(payload["account_id"])
	instrumentID := strVal(payload["instrument_id"])
	var accExists string
	if err := store.Pool.ReadDB.QueryRowContext(ctx, `SELECT id FROM sim_accounts WHERE id=? AND user_id=?`, accountID, uid).Scan(&accExists); err != nil {
		return nil, NewAuthError("NOT_FOUND", "模拟账户不存在", 404)
	}
	item, err := LoadInstrument(ctx, store, instrumentID)
	if err != nil {
		return nil, err
	}
	prep, err := engine.PreparePriceRule(payload, ToEngineInstrument(item), StrategyVersion)
	if err != nil {
		return nil, err
	}
	ruleID := strings.ReplaceAll(uuid.NewString(), "-", "")
	ts := core.TimestampSec(core.NowShanghai())
	paramsBytes, _ := core.CanonicalJSON(prep.Params)
	var expVal any
	if prep.ExpiresOn != nil && *prep.ExpiresOn != "" {
		expVal = *prep.ExpiresOn
	}
	var srcID any
	if prep.SourceID != nil && *prep.SourceID != "" {
		srcID = *prep.SourceID
	}
	err = store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO sim_price_rules(id,user_id,account_id,instrument_id,kind,params_json,status,armed_at,expires_on,max_orders,success_count,source_kind,source_id,source_note,created_at)
			 VALUES(?,?,?,?,?,?,'active',?,?,?,0,?,?,?,?)`,
			ruleID, uid, accountID, instrumentID, prep.Kind, string(paramsBytes), ts, expVal, prep.MaxOrders, prep.SourceKind, srcID, prep.SourceNote, ts,
		)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"id": ruleID, "account_id": accountID, "instrument_id": instrumentID, "kind": prep.Kind,
		"params": prep.Params, "status": "active", "armed_at": ts, "expires_on": expVal,
		"max_orders": prep.MaxOrders, "success_count": 0, "summary": engine.SummarizePriceRule(prep.Kind, prep.Params),
	}, nil
}

// ChangeSimPriceRule pauses, resumes, or stops a personal price rule.
func ChangeSimPriceRule(ctx context.Context, store *Store, uid, ruleID, action string, cancelPending bool) (map[string]any, error) {
	ul := store.Pool.UserLock(uid)
	ul.Lock()
	defer ul.Unlock()
	var nextStatus string
	err := store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		var curStatus string
		if err := tx.QueryRowContext(ctx, `SELECT status FROM sim_price_rules WHERE id=? AND user_id=?`, ruleID, uid).Scan(&curStatus); err != nil {
			return NewAuthError("NOT_FOUND", "价格规则不存在", 404)
		}
		switch action {
		case "pause":
			if curStatus != "active" {
				return errors.New("只能暂停运行中的价格规则")
			}
			nextStatus = "paused"
			_, err := tx.ExecContext(ctx, `UPDATE sim_price_rules SET status='paused' WHERE id=? AND user_id=?`, ruleID, uid)
			return err
		case "resume":
			if curStatus != "paused" {
				return errors.New("只能恢复已暂停的价格规则")
			}
			nextStatus = "active"
			_, err := tx.ExecContext(ctx, `UPDATE sim_price_rules SET status='active',armed_at=? WHERE id=? AND user_id=?`, core.TimestampSec(core.NowShanghai()), ruleID, uid)
			return err
		case "stop":
			if curStatus == "stopped" || curStatus == "completed" {
				nextStatus = curStatus
				return nil
			}
			nextStatus = "stopped"
			if _, err := tx.ExecContext(ctx, `UPDATE sim_price_rules SET status='stopped' WHERE id=? AND user_id=?`, ruleID, uid); err != nil {
				return err
			}
			if cancelPending {
				_, err := tx.ExecContext(ctx, `UPDATE sim_orders SET status='cancelled' WHERE user_id=? AND status='pending' AND client_key LIKE ?`, uid, "rule:"+ruleID+":%")
				return err
			}
			return nil
		default:
			return errors.New("不支持的价格规则操作")
		}
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": ruleID, "status": nextStatus}, nil
}

// ReproduceBacktest re-runs a stored personal backtest using its archived parameters and verifies data_hash.
func ReproduceBacktest(ctx context.Context, store *Store, uid, ident string) (map[string]any, error) {
	var paramsJSON, resultJSON, dataHash, stratVer string
	err := store.Pool.ReadDB.QueryRowContext(ctx,
		`SELECT params_json,result_json,data_hash,strategy_version FROM personal_backtests WHERE id=? AND user_id=?`, ident, uid,
	).Scan(&paramsJSON, &resultJSON, &dataHash, &stratVer)
	if err != nil {
		return nil, NewAuthError("NOT_FOUND", "记录不存在", 404)
	}
	var params engine.Parameters
	if err := json.Unmarshal([]byte(paramsJSON), &params); err != nil {
		return nil, err
	}
	item, err := LoadInstrument(ctx, store, params.InstrumentID)
	if err != nil {
		return nil, err
	}
	bars, err := BarsFor(ctx, store, params.InstrumentID, "1d", 5000)
	if err != nil {
		return nil, err
	}
	prefs, err := GetPreferences(ctx, store, uid)
	if err != nil {
		return nil, err
	}
	ebars := ToEngineBars(bars)
	res, bh, err := engine.EvaluateWithBuyHold(ebars, params, ToEngineInstrument(item), prefs.Fees, prefs.Budget)
	if err != nil {
		return nil, err
	}
	barsCanon, _ := core.CanonicalJSON(bars)
	curHashSum := sha256.Sum256(barsCanon)
	curHash := hex.EncodeToString(curHashSum[:])
	return map[string]any{
		"id":               ident,
		"matched_hash":     curHash == dataHash,
		"stored_data_hash": dataHash,
		"current_hash":     curHash,
		"strategy_version": stratVer,
		"result":           res,
		"buy_hold":         bh,
	}, nil
}
