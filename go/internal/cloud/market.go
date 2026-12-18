package cloud

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/EdgarLi-Xun/StockAI/go/internal/engine"
)

var (
	sixDigitRe    = regexp.MustCompile(`^\d{6}$`)
	officialHosts = map[string]bool{
		"www.sse.com.cn":        true,
		"www.szse.cn":           true,
		"www.cninfo.com.cn":     true,
		"www.hkex.com.hk":       true,
		"www.hkexnews.hk":       true,
		"www.sec.gov":           true,
		"www.sge.com.cn":        true,
		"www.shfe.com.cn":       true,
		"www.csrc.gov.cn":       true,
		"www.csindex.com.cn":    true,
		"www.cnindex.com.cn":    true,
		"www.chinaclear.cn":     true,
		"www.chinamoney.com.cn": true,
	}
)

// OfficialURL verifies that raw is an HTTPS URL belonging to a whitelisted official exchange/regulator domain.
func OfficialURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return false
	}
	return officialHosts[strings.ToLower(u.Hostname())]
}

// NameRisk checks whether an instrument name contains ST / delisting risk markers.
func NameRisk(name string) bool {
	upper := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(name), " ", ""))
	return strings.Contains(upper, "*ST") || strings.Contains(upper, "ST") || strings.Contains(name, "退市") || strings.Contains(name, "风险警示")
}

// DefaultRules returns default A-share rules matching backend/instruments.py Rules.
func DefaultRules(assetClass string) engine.Rules {
	tick := "0.01"
	if assetClass == "etf" {
		tick = "0.001"
	}
	return engine.Rules{
		LotSize:        100,
		QuantityStep:   100,
		PriceTick:      tick,
		SettlementDays: 1,
		LimitPct:       0.1,
		Verified:       false,
	}
}

func extractTradingStatusEvents(ev map[string]any) []engine.TradingStatusEvent {
	raw, ok := ev["trading_status_events"]
	if !ok || raw == nil {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var events []engine.TradingStatusEvent
	_ = json.Unmarshal(b, &events)
	return events
}

func applyTradingStatusView(item map[string]any, at time.Time) {
	ev := mapVal(item["evidence"])
	events := extractTradingStatusEvents(ev)
	manual := strVal(ev["manual_status_reviewed_at"])
	cur, selected := engine.CurrentStatus(strVal(item["status"]), events, manual, at)
	item["status"] = cur
	if selected != nil {
		item["trading_status_event"] = selected
	}
	if halt := engine.ScheduledHalt(events, at); halt != nil {
		item["scheduled_halt"] = halt
	}
}

// LoadInstrument reads a shared instrument from SQLite and decodes rules/evidence/trading status view.
func LoadInstrument(ctx context.Context, store *Store, ident string) (map[string]any, error) {
	row := store.Pool.ReadDB.QueryRowContext(ctx,
		`SELECT id,symbol,market,name,asset_class,status,risk_flag,source_url,verified_at,rules_json,evidence_json
		 FROM instruments WHERE id=?`, ident)
	item, err := scanInstrumentRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, NewAuthError("NOT_FOUND", "证券不存在", 404)
		}
		return nil, err
	}
	return item, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanInstrumentRow(s rowScanner) (map[string]any, error) {
	var id, symbol, market, name, assetClass, status, riskFlag, rulesJSON, evidenceJSON string
	var sourceURL, verifiedAt sql.NullString
	if err := s.Scan(&id, &symbol, &market, &name, &assetClass, &status, &riskFlag, &sourceURL, &verifiedAt, &rulesJSON, &evidenceJSON); err != nil {
		return nil, err
	}
	var rules map[string]any
	_ = json.Unmarshal([]byte(rulesJSON), &rules)
	if rules == nil {
		rules = map[string]any{}
	}
	var evidence map[string]any
	_ = json.Unmarshal([]byte(evidenceJSON), &evidence)
	if evidence == nil {
		evidence = map[string]any{}
	}
	item := map[string]any{
		"id":          id,
		"symbol":      symbol,
		"market":      market,
		"name":        name,
		"asset_class": assetClass,
		"status":      status,
		"risk_flag":   riskFlag,
		"source_url":  sourceURL.String,
		"verified_at": nullableStr(verifiedAt),
		"rules":       rules,
		"evidence":    evidence,
	}
	applyTradingStatusView(item, core.NowShanghai())
	return item, nil
}

func nullableStr(ns sql.NullString) any {
	if ns.Valid {
		return ns.String
	}
	return nil
}

// BarsFor loads bars ascending by timestamp for an instrument and timeframe.
func BarsFor(ctx context.Context, store *Store, ident, timeframe string, limit int) ([]map[string]any, error) {
	if timeframe == "" {
		timeframe = "1d"
	}
	if timeframe != "1d" && timeframe != "15m" && timeframe != "60m" {
		return nil, errors.New("不支持的K线周期")
	}
	if limit <= 0 {
		limit = 2000
	}
	if limit > 5000 {
		limit = 5000
	}
	rows, err := store.Pool.ReadDB.QueryContext(ctx,
		`SELECT instrument_id,timeframe,ts,open,high,low,close,volume,amount,adjustment,source,source_url,fetched_at,quality,metadata_json
		 FROM (SELECT * FROM bars WHERE instrument_id=? AND timeframe=? ORDER BY ts DESC LIMIT ?)
		 ORDER BY ts`, ident, timeframe, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []map[string]any{}
	for rows.Next() {
		var iid, tf, ts, adj, source, sourceURL, fetchedAt, quality, metaJSON string
		var o, h, l, c, vol float64
		var amount sql.NullFloat64
		if err := rows.Scan(&iid, &tf, &ts, &o, &h, &l, &c, &vol, &amount, &adj, &source, &sourceURL, &fetchedAt, &quality, &metaJSON); err != nil {
			return nil, err
		}
		var meta map[string]any
		_ = json.Unmarshal([]byte(metaJSON), &meta)
		if meta == nil {
			meta = map[string]any{}
		}
		var amtVal any
		if amount.Valid {
			amtVal = amount.Float64
		}
		out = append(out, map[string]any{
			"instrument_id": iid,
			"timeframe":     tf,
			"ts":            ts,
			"open":          o,
			"high":          h,
			"low":           l,
			"close":         c,
			"volume":        vol,
			"amount":        amtVal,
			"adjustment":    adj,
			"source":        source,
			"source_url":    sourceURL,
			"fetched_at":    fetchedAt,
			"quality":       quality,
			"metadata":      meta,
		})
	}
	return out, rows.Err()
}

// ToEngineBars converts map bars into engine.Bar slices for indicators/backtest.
func ToEngineBars(bars []map[string]any) []engine.Bar {
	out := make([]engine.Bar, 0, len(bars))
	for _, b := range bars {
		var meta engine.BarMetadata
		if rawMeta, ok := b["metadata"]; ok && rawMeta != nil {
			if mb, err := json.Marshal(rawMeta); err == nil {
				_ = json.Unmarshal(mb, &meta)
			}
		}
		eb := engine.Bar{
			TS:         strVal(b["ts"]),
			Open:       floatVal(b["open"]),
			High:       floatVal(b["high"]),
			Low:        floatVal(b["low"]),
			Close:      floatVal(b["close"]),
			Volume:     floatVal(b["volume"]),
			Adjustment: strVal(b["adjustment"]),
			Source:     strVal(b["source"]),
			SourceURL:  strVal(b["source_url"]),
			FetchedAt:  strVal(b["fetched_at"]),
			Quality:    strVal(b["quality"]),
			Metadata:   meta,
		}
		if a, ok := b["amount"].(float64); ok {
			eb.Amount = &a
		}
		out = append(out, eb)
	}
	return out
}

// ToEngineInstrument converts an instrument map into engine.Instrument.
func ToEngineInstrument(item map[string]any) engine.Instrument {
	return engine.Instrument{
		ID:         strVal(item["id"]),
		Symbol:     strVal(item["symbol"]),
		Market:     strVal(item["market"]),
		Name:       strVal(item["name"]),
		AssetClass: strVal(item["asset_class"]),
		Rules:      ParseEngineRules(item),
	}
}

// MarketCalendar computes verified trading day context matching backend/cloud/market.py calendar().
func MarketCalendar(ctx context.Context, store *Store, at time.Time) map[string]any {
	if at.IsZero() {
		at = core.NowShanghai()
	} else {
		at = at.In(core.ShanghaiTZ)
	}
	day := at.Format("2006-01-02")
	var first, last sql.NullString
	_ = store.Pool.ReadDB.QueryRowContext(ctx, `SELECT MIN(day),MAX(day) FROM calendar`).Scan(&first, &last)
	known := first.Valid && last.Valid && first.String <= day && day <= last.String
	var isTrading any
	if known {
		var d string
		err := store.Pool.ReadDB.QueryRowContext(ctx, `SELECT day FROM calendar WHERE day=?`, day).Scan(&d)
		isTrading = err == nil
	}
	var latest sql.NullString
	_ = store.Pool.ReadDB.QueryRowContext(ctx, `SELECT MAX(day) FROM calendar WHERE day<? OR (day=? AND ?>='15:00')`, day, day, at.Format("15:04")).Scan(&latest)
	note := "交易日历未覆盖当前日期，禁止按工作日推算交易日"
	if known {
		note = "日线为已完成交易日收盘数据"
	}
	return map[string]any{
		"date":                   day,
		"timezone":               "Asia/Shanghai",
		"is_trading_day":         isTrading,
		"calendar_verified":      known,
		"last_completed_session": nullableStr(latest),
		"note":                   note,
	}
}

// RiskReasons computes candidate admissibility risk obstacles matching backend/cloud/market.py risk_reasons().
func RiskReasons(item map[string]any, prefs Preferences, at time.Time) []string {
	if at.IsZero() {
		at = core.NowShanghai()
	}
	var reasons []string
	seen := map[string]bool{}
	add := func(s string) {
		if !seen[s] {
			seen[s] = true
			reasons = append(reasons, s)
		}
	}
	mkt := strVal(item["market"])
	ac := strVal(item["asset_class"])
	if (mkt != "SH" && mkt != "SZ") || (ac != "stock" && ac != "etf") {
		add("仅供观察，不支持普通模拟买入")
	}
	st := strVal(item["status"])
	ev := mapVal(item["evidence"])
	if st != "active" {
		switch st {
		case "unknown":
			add("交易状态未核验")
		case "suspended":
			add("停牌")
		case "delisted":
			add("已退市")
		default:
			add("交易状态不允许买入")
		}
	} else if engine.ScheduledHalt(extractTradingStatusEvents(ev), at) != nil {
		add("今日已有官方公告安排停牌")
	}
	if strVal(item["risk_flag"]) != "clear" || NameRisk(strVal(item["name"])) {
		add("风险警示或公告尚未核验")
	}
	if verStr := strVal(item["verified_at"]); verStr == "" {
		add("缺少有效风险核验时间")
	} else if verified, err := core.ParseISO8601(verStr, nil); err != nil {
		add("缺少有效风险核验时间")
	} else if verified.After(at) || at.Sub(verified) > time.Duration(prefs.MaxRiskAgeHours)*time.Hour {
		add("风险核验已过期或时间无效")
	}
	if !OfficialURL(strVal(ev["listing_url"])) || !OfficialURL(strVal(ev["status_url"])) || !OfficialURL(strVal(ev["announcement_url"])) {
		add("缺少上市、停复牌或公告的官方核验证据")
	}
	rules := mapVal(item["rules"])
	verBool, _ := rules["verified"].(bool)
	if !verBool || !OfficialURL(strVal(rules["source_url"])) {
		add("产品交易规则未核验")
	}
	return reasons
}

// FreshReasons checks whether the latest daily bar matches the latest completed trading session.
func FreshReasons(lastBar map[string]any, cal map[string]any) []string {
	var reasons []string
	if verified, _ := cal["calendar_verified"].(bool); !verified {
		reasons = append(reasons, "交易日历未覆盖当前日期")
	}
	if lastBar == nil {
		reasons = append(reasons, "缺少已确认日线收盘价")
		return reasons
	}
	if strVal(lastBar["quality"]) != "valid" {
		reasons = append(reasons, "最新行情质量未通过校验")
	}
	if lastSess := strVal(cal["last_completed_session"]); lastSess != "" {
		ts := strVal(lastBar["ts"])
		if len(ts) < 10 || ts[:10] < lastSess {
			reasons = append(reasons, "行情未更新至最近已完成交易日")
		}
	}
	return reasons
}

// ParseEngineRules converts an instrument's rules map into engine.Rules.
func ParseEngineRules(item map[string]any) engine.Rules {
	raw, _ := json.Marshal(item["rules"])
	r := DefaultRules(strVal(item["asset_class"]))
	_ = json.Unmarshal(raw, &r)
	return r
}

// WatchRows returns uid's personal watchlist enriched with latest bar, observation quote, budget, and risk reasons.
func WatchRows(ctx context.Context, store *Store, uid string) ([]map[string]any, error) {
	prefs, err := GetPreferences(ctx, store, uid)
	if err != nil {
		return nil, err
	}
	rows, err := store.Pool.ReadDB.QueryContext(ctx,
		`SELECT w.instrument_id,w.group_name,w.pinned,w.cost_price,w.quantity,
		        i.id,i.symbol,i.market,i.name,i.asset_class,i.status,i.risk_flag,i.source_url,i.verified_at,i.rules_json,i.evidence_json
		 FROM user_watchlist w JOIN instruments i ON i.id=w.instrument_id
		 WHERE w.user_id=? ORDER BY w.pinned DESC,w.created_at,i.id`, uid)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	type watchRec struct {
		item      map[string]any
		groupName string
		pinned    bool
		costPrice any
		quantity  any
	}
	var list []watchRec
	for rows.Next() {
		var wiid, groupName string
		var pinned int
		var costPrice sql.NullString
		var qty sql.NullInt64
		var id, symbol, market, name, assetClass, status, riskFlag, rulesJSON, evidenceJSON string
		var sourceURL, verifiedAt sql.NullString
		if err := rows.Scan(&wiid, &groupName, &pinned, &costPrice, &qty,
			&id, &symbol, &market, &name, &assetClass, &status, &riskFlag, &sourceURL, &verifiedAt, &rulesJSON, &evidenceJSON); err != nil {
			return nil, err
		}
		var rules, evidence map[string]any
		_ = json.Unmarshal([]byte(rulesJSON), &rules)
		_ = json.Unmarshal([]byte(evidenceJSON), &evidence)
		item := map[string]any{
			"id": id, "symbol": symbol, "market": market, "name": name, "asset_class": assetClass,
			"status": status, "risk_flag": riskFlag, "source_url": sourceURL.String,
			"verified_at": nullableStr(verifiedAt), "rules": rules, "evidence": evidence,
		}
		applyTradingStatusView(item, core.NowShanghai())
		var qtyVal any
		if qty.Valid {
			qtyVal = qty.Int64
		}
		list = append(list, watchRec{
			item: item, groupName: groupName, pinned: pinned != 0,
			costPrice: nullableStr(costPrice), quantity: qtyVal,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]map[string]any, 0, len(list))
	nowAt := core.NowShanghai()
	budgetDec, _ := engine.DecFloat(prefs.Budget)
	for _, rec := range list {
		id := strVal(rec.item["id"])
		bars, _ := BarsFor(ctx, store, id, "1d", 2)
		var lastBar map[string]any
		if len(bars) > 0 {
			lastBar = bars[len(bars)-1]
		}
		var obs map[string]any
		var obsJSON string
		if err := store.Pool.ReadDB.QueryRowContext(ctx, `SELECT payload_json FROM market_quotes WHERE instrument_id=?`, id).Scan(&obsJSON); err == nil {
			_ = json.Unmarshal([]byte(obsJSON), &obs)
		}
		var budget any
		if lastBar != nil && (strVal(rec.item["market"]) == "SH" || strVal(rec.item["market"]) == "SZ") {
			if priceDec, err := engine.DecFloat(floatVal(lastBar["close"])); err == nil {
				if b, err := engine.BudgetCheck(priceDec, ParseEngineRules(rec.item), strVal(rec.item["asset_class"]), prefs.Fees, budgetDec, nil); err == nil {
					budget = b
				}
			}
		}
		row := map[string]any{}
		for k, v := range rec.item {
			row[k] = v
		}
		row["group_name"] = rec.groupName
		row["pinned"] = rec.pinned
		row["cost_price"] = rec.costPrice
		row["quantity"] = rec.quantity
		row["quote"] = lastBar
		row["observation"] = obs
		row["budget"] = budget
		row["exclusion_reasons"] = RiskReasons(rec.item, prefs, nowAt)
		out = append(out, row)
	}
	return out, nil
}

// AddWatch validates an instrument input and adds it to uid's personal watchlist.
func AddWatch(ctx context.Context, store *Store, uid string, payload map[string]any) (map[string]any, error) {
	symbol := strings.ToUpper(strings.TrimSpace(strVal(payload["symbol"])))
	market := strings.ToUpper(strings.TrimSpace(strVal(payload["market"])))
	assetClass := strings.ToLower(strings.TrimSpace(strVal(payload["asset_class"])))
	if assetClass == "" {
		assetClass = "stock"
	}
	groupName := strings.TrimSpace(strVal(payload["group_name"]))
	if groupName == "" {
		groupName = "默认"
	}
	if symbol == "" || len(symbol) > 24 {
		return nil, errors.New("证券代码无效")
	}
	validMkt := map[string]bool{"SH": true, "SZ": true, "HK": true, "US": true, "FUND": true, "SHFE": true, "FX": true}
	if !validMkt[market] {
		return nil, errors.New("不支持的市场")
	}
	if (market == "SH" || market == "SZ" || market == "FUND") && !sixDigitRe.MatchString(symbol) {
		return nil, errors.New("境内证券代码须为六位数字")
	}
	validAC := map[string]bool{"stock": true, "etf": true, "index": true, "fund": true, "metal": true, "future": true, "fx": true}
	if !validAC[assetClass] {
		return nil, errors.New("不支持的资产类型")
	}

	ident := market + ":" + symbol
	rules := DefaultRules(assetClass)
	rulesBytes, _ := json.Marshal(rules)

	ul := store.Pool.UserLock(uid)
	ul.Lock()
	defer ul.Unlock()
	err := store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, ok := store.ActiveUser(ctx, tx, uid); !ok {
			return NewAuthError("ACCOUNT_DISABLED", "账号不可用", 403)
		}
		var cnt, exists int
		_ = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_watchlist WHERE user_id=?`, uid).Scan(&cnt)
		_ = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_watchlist WHERE user_id=? AND instrument_id=?`, uid, ident).Scan(&exists)
		if cnt >= 300 && exists == 0 {
			return errors.New("个人自选最多300只")
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO instruments(id,symbol,market,name,asset_class,group_name,watched,rules_json) VALUES(?,?,?,?,?,'',0,?)`,
			ident, symbol, market, "名称待核验", assetClass, string(rulesBytes),
		); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO user_watchlist(user_id,instrument_id,group_name,pinned,created_at) VALUES(?,?,?,0,?)
			 ON CONFLICT(user_id,instrument_id) DO UPDATE SET group_name=excluded.group_name`,
			uid, ident, groupName, core.StampUTC(time.Time{}),
		)
		return err
	})
	if err != nil {
		return nil, err
	}
	item, err := LoadInstrument(ctx, store, ident)
	if err != nil {
		return nil, err
	}
	item["group_name"] = groupName
	item["pinned"] = false
	return item, nil
}

// PatchWatch updates uid's personal group_name, pinned, cost_price, or quantity on an owned watchlist item.
func PatchWatch(ctx context.Context, store *Store, uid, ident string, payload map[string]any) (map[string]any, error) {
	ul := store.Pool.UserLock(uid)
	ul.Lock()
	defer ul.Unlock()
	err := store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		var groupName string
		var pinned int
		var costPrice sql.NullString
		var qty sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT group_name,pinned,cost_price,quantity FROM user_watchlist WHERE user_id=? AND instrument_id=?`, uid, ident).Scan(&groupName, &pinned, &costPrice, &qty)
		if err != nil {
			return NewAuthError("NOT_FOUND", "记录不存在", 404)
		}
		if v, ok := payload["group_name"]; ok {
			g := strings.TrimSpace(strVal(v))
			if g == "" || len([]rune(g)) > 40 {
				return errors.New("分组名称无效")
			}
			groupName = g
		}
		if v, ok := payload["pinned"]; ok {
			if b, okB := v.(bool); okB {
				pinned = boolToInt(b)
			}
		}
		if v, ok := payload["cost_price"]; ok {
			if v == nil || strVal(v) == "" {
				costPrice = sql.NullString{}
			} else {
				costPrice = sql.NullString{String: fmt.Sprint(v), Valid: true}
			}
		}
		if v, ok := payload["quantity"]; ok {
			if v == nil {
				qty = sql.NullInt64{}
			} else if n, okN := parseIntAny(v); okN && n >= 0 {
				qty = sql.NullInt64{Int64: int64(n), Valid: true}
			} else {
				return errors.New("持仓数量须为非负整数")
			}
		}
		_, err = tx.ExecContext(ctx,
			`UPDATE user_watchlist SET group_name=?,pinned=?,cost_price=?,quantity=? WHERE user_id=? AND instrument_id=?`,
			groupName, pinned, costPrice, qty, uid, ident,
		)
		return err
	})
	if err != nil {
		return nil, err
	}
	return LoadInstrument(ctx, store, ident)
}

// RemoveWatch removes an instrument from uid's watchlist and disables alerts referencing it.
func RemoveWatch(ctx context.Context, store *Store, uid, ident string) (map[string]any, error) {
	ul := store.Pool.UserLock(uid)
	ul.Lock()
	defer ul.Unlock()
	disabled := 0
	err := store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM user_watchlist WHERE user_id=? AND instrument_id=?`, uid, ident)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return NewAuthError("NOT_FOUND", "记录不存在", 404)
		}
		rows, err := tx.QueryContext(ctx, `SELECT id,version,payload_json FROM research_objects WHERE user_id=? AND kind='alert' AND status='active'`, uid)
		if err != nil {
			return err
		}
		type aRow struct {
			id, payload string
			ver         int
		}
		var list []aRow
		for rows.Next() {
			var r aRow
			if err := rows.Scan(&r.id, &r.ver, &r.payload); err != nil {
				_ = rows.Close()
				return err
			}
			list = append(list, r)
		}
		_ = rows.Close()
		ts := core.StampUTC(time.Time{})
		for _, r := range list {
			var data map[string]any
			if err := json.Unmarshal([]byte(r.payload), &data); err != nil {
				continue
			}
			if strVal(data["instrument_id"]) != ident {
				continue
			}
			data["enabled"] = false
			nextVer := r.ver + 1
			enc, _ := core.CanonicalJSON(data)
			if _, err := tx.ExecContext(ctx, `UPDATE research_objects SET status='disabled',version=?,updated_at=?,payload_json=? WHERE id=? AND user_id=?`,
				nextVer, ts, string(enc), r.id, uid); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO research_versions(object_id,user_id,version,created_at,payload_json) VALUES(?,?,?,?,?)`,
				r.id, uid, nextVer, ts, string(enc)); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE alert_events SET state='cancelled' WHERE rule_id=? AND user_id=? AND state IN('pending','pending_dnd')`, r.id, uid); err != nil {
				return err
			}
			disabled++
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"removed": true, "disabled_alerts": disabled}, nil
}

// ImportWatch atomically validates and imports 1..300 watchlist items for uid.
func ImportWatch(ctx context.Context, store *Store, uid string, items []map[string]any) (map[string]any, error) {
	if len(items) < 1 || len(items) > 300 {
		return nil, errors.New("须导入1至300只证券")
	}
	type parsedRow struct {
		ident, symbol, market, assetClass, groupName string
		pinned                                       bool
	}
	dedup := map[string]parsedRow{}
	for _, row := range items {
		symbol := strings.ToUpper(strings.TrimSpace(strVal(row["symbol"])))
		market := strings.ToUpper(strings.TrimSpace(strVal(row["market"])))
		ac := strings.ToLower(strings.TrimSpace(strVal(row["asset_class"])))
		if ac == "" {
			ac = "stock"
		}
		g := strings.TrimSpace(strVal(row["group_name"]))
		if g == "" {
			g = "默认"
		}
		if symbol == "" || market == "" {
			return nil, errors.New("证券代码和市场不能为空")
		}
		if (market == "SH" || market == "SZ" || market == "FUND") && !sixDigitRe.MatchString(symbol) {
			return nil, errors.New("境内证券代码须为六位数字")
		}
		pinned := false
		if rawP, ok := row["pinned"]; ok && rawP != nil {
			switch v := rawP.(type) {
			case bool:
				pinned = v
			case float64:
				pinned = v == 1
			case string:
				pinned = v == "1" || strings.EqualFold(v, "true")
			default:
				return nil, errors.New("置顶字段格式无效")
			}
		}
		ident := market + ":" + symbol
		dedup[ident] = parsedRow{ident: ident, symbol: symbol, market: market, assetClass: ac, groupName: g, pinned: pinned}
	}

	ul := store.Pool.UserLock(uid)
	ul.Lock()
	defer ul.Unlock()
	err := store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, ok := store.ActiveUser(ctx, tx, uid); !ok {
			return NewAuthError("ACCOUNT_DISABLED", "账号不可用", 403)
		}
		existing := map[string]bool{}
		rows, err := tx.QueryContext(ctx, `SELECT instrument_id FROM user_watchlist WHERE user_id=?`, uid)
		if err != nil {
			return err
		}
		for rows.Next() {
			var iid string
			if err := rows.Scan(&iid); err == nil {
				existing[iid] = true
			}
		}
		_ = rows.Close()
		total := len(existing)
		for k := range dedup {
			if !existing[k] {
				total++
			}
		}
		if total > 300 {
			return errors.New("个人自选最多300只；本次未导入任何证券")
		}
		ts := core.StampUTC(time.Time{})
		for _, r := range dedup {
			rulesBytes, _ := json.Marshal(DefaultRules(r.assetClass))
			if _, err := tx.ExecContext(ctx,
				`INSERT OR IGNORE INTO instruments(id,symbol,market,name,asset_class,group_name,watched,rules_json) VALUES(?,?,?,?,?,'',0,?)`,
				r.ident, r.symbol, r.market, "名称待核验", r.assetClass, string(rulesBytes),
			); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO user_watchlist(user_id,instrument_id,group_name,pinned,created_at) VALUES(?,?,?,?,?)
				 ON CONFLICT(user_id,instrument_id) DO UPDATE SET group_name=excluded.group_name,pinned=excluded.pinned`,
				uid, r.ident, r.groupName, boolToInt(r.pinned), ts,
			); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"imported": len(dedup), "duplicates": len(items) - len(dedup)}, nil
}

// SeedPresetWatch adds the default seeded instruments from instruments table into uid's watchlist without overwriting existing rows.
func SeedPresetWatch(ctx context.Context, store *Store, uid string) (map[string]any, error) {
	ul := store.Pool.UserLock(uid)
	ul.Lock()
	defer ul.Unlock()
	added := 0
	existing := 0
	err := store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, ok := store.ActiveUser(ctx, tx, uid); !ok {
			return NewAuthError("ACCOUNT_DISABLED", "账号不可用", 403)
		}
		rows, err := tx.QueryContext(ctx, `SELECT id,group_name FROM instruments WHERE watched=1 ORDER BY id`)
		if err != nil {
			return err
		}
		type item struct{ id, g string }
		var seeds []item
		for rows.Next() {
			var it item
			if err := rows.Scan(&it.id, &it.g); err == nil {
				seeds = append(seeds, it)
			}
		}
		_ = rows.Close()
		ts := core.StampUTC(time.Time{})
		for _, s := range seeds {
			g := s.g
			if g == "" {
				g = "默认"
			}
			res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO user_watchlist(user_id,instrument_id,group_name,pinned,created_at) VALUES(?,?,?,0,?)`, uid, s.id, g, ts)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				added++
			} else {
				existing++
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"added": added, "existing": existing}, nil
}

// MetalQuotes returns the canonical ordered metal quotes list matching engine.MetalNames.
func MetalQuotes(ctx context.Context, store *Store) []map[string]any {
	byID := map[string]map[string]any{}
	rows, err := store.Pool.ReadDB.QueryContext(ctx, `SELECT instrument_id,payload_json FROM market_quotes`)
	if err == nil {
		for rows.Next() {
			var id, raw string
			if err := rows.Scan(&id, &raw); err == nil {
				var q map[string]any
				if json.Unmarshal([]byte(raw), &q) == nil {
					q["id"] = id
					byID[id] = q
				}
			}
		}
		_ = rows.Close()
	}
	out := make([]map[string]any, 0, len(engine.MetalNames))
	for _, entry := range engine.MetalNames {
		if q, ok := byID[entry.ID]; ok {
			out = append(out, q)
		} else {
			out = append(out, map[string]any{
				"id": entry.ID, "name": entry.Name, "price": nil,
				"status": "unavailable", "stale": true, "message": "没有已确认行情",
			})
		}
	}
	return out
}

// IndexQuotes returns major shared index observations.
func IndexQuotes(ctx context.Context, store *Store) []map[string]any {
	rows, err := store.Pool.ReadDB.QueryContext(ctx, `SELECT id,name,symbol,market FROM instruments WHERE asset_class='index' ORDER BY id`)
	if err != nil {
		return []map[string]any{}
	}
	defer func() { _ = rows.Close() }()
	out := []map[string]any{}
	for rows.Next() {
		var id, name, sym, mkt string
		if err := rows.Scan(&id, &name, &sym, &mkt); err != nil {
			continue
		}
		bars, _ := BarsFor(ctx, store, id, "1d", 2)
		var last map[string]any
		if len(bars) > 0 {
			last = bars[len(bars)-1]
		}
		out = append(out, map[string]any{
			"id": id, "name": name, "symbol": sym, "market": mkt, "quote": last,
		})
	}
	return out
}

// VerifyInstrument allows an admin to record official verification evidence on a shared instrument.
func VerifyInstrument(ctx context.Context, store *Store, ident string, payload map[string]any) (map[string]any, error) {
	item, err := LoadInstrument(ctx, store, ident)
	if err != nil {
		return nil, err
	}
	status := strVal(payload["status"])
	if status == "" {
		status = strVal(item["status"])
	}
	riskFlag := strVal(payload["risk_flag"])
	if riskFlag == "" {
		riskFlag = strVal(item["risk_flag"])
	}
	name := strings.TrimSpace(strVal(payload["name"]))
	if name == "" {
		name = strVal(item["name"])
	}
	ev := mapVal(item["evidence"])
	if ev == nil {
		ev = map[string]any{}
	}
	if incomingEv := mapVal(payload["evidence"]); incomingEv != nil {
		for k, v := range incomingEv {
			ev[k] = v
		}
	}
	for _, k := range []string{"listing_url", "status_url", "announcement_url"} {
		if v := strVal(payload[k]); v != "" {
			ev[k] = v
		}
	}
	rules := mapVal(item["rules"])
	if rules == nil {
		rules = map[string]any{}
	}
	if incomingRules := mapVal(payload["rules"]); incomingRules != nil {
		for k, v := range incomingRules {
			rules[k] = v
		}
	}
	if src := strVal(payload["rules_source_url"]); src != "" {
		rules["source_url"] = src
		if OfficialURL(src) {
			rules["verified"] = true
		}
	}
	evBytes, _ := json.Marshal(ev)
	rulesBytes, _ := json.Marshal(rules)
	verAt := core.TimestampSec(core.NowShanghai())
	srcURL := strVal(payload["source_url"])
	if srcURL == "" {
		srcURL = strVal(ev["listing_url"])
	}

	if err := store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE instruments SET name=?,status=?,risk_flag=?,source_url=?,verified_at=?,rules_json=?,evidence_json=? WHERE id=?`,
			name, status, riskFlag, srcURL, verAt, string(rulesBytes), string(evBytes), ident,
		)
		return err
	}); err != nil {
		return nil, err
	}
	return LoadInstrument(ctx, store, ident)
}

// ImportBars allows an admin to import validated OHLCV bars into shared bars table.
func ImportBars(ctx context.Context, store *Store, ident string, payload map[string]any) (map[string]any, error) {
	if _, err := LoadInstrument(ctx, store, ident); err != nil {
		return nil, err
	}
	tf := strVal(payload["timeframe"])
	if tf == "" {
		tf = "1d"
	}
	if tf != "1d" && tf != "15m" && tf != "60m" {
		return nil, errors.New("不支持的K线周期")
	}
	rawBars, ok := payload["bars"].([]any)
	if !ok || len(rawBars) == 0 || len(rawBars) > 5000 {
		return nil, errors.New("请提供1至5000条行情记录")
	}
	source := strVal(payload["source"])
	if source == "" {
		source = "admin_import"
	}
	defaultSourceURL := strVal(payload["source_url"])
	fetchedAt := core.TimestampSec(core.NowShanghai())

	imported := 0
	err := store.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		for _, rb := range rawBars {
			m := mapVal(rb)
			if m == nil {
				return errors.New("K线记录必须为对象")
			}
			ts := strVal(m["ts"])
			o, h, l, c := floatVal(m["open"]), floatVal(m["high"]), floatVal(m["low"]), floatVal(m["close"])
			vol := floatVal(m["volume"])
			if ts == "" || o <= 0 || h <= 0 || l <= 0 || c <= 0 || h < l || vol < 0 || math.IsNaN(c) {
				return errors.New("K线价格、成交量或时间戳无效")
			}
			adj := strVal(m["adjustment"])
			if adj == "" {
				adj = "none"
			}
			qual := strVal(m["quality"])
			if qual == "" {
				qual = "valid"
			}
			sURL := strVal(m["source_url"])
			if sURL == "" {
				sURL = defaultSourceURL
			}
			var amt any
			if a, ok := m["amount"].(float64); ok {
				amt = a
			}
			meta := mapVal(m["metadata"])
			if meta == nil {
				meta = map[string]any{}
			}
			metaBytes, _ := json.Marshal(meta)
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO bars(instrument_id,timeframe,ts,open,high,low,close,volume,amount,adjustment,source,source_url,fetched_at,quality,metadata_json)
				 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
				 ON CONFLICT(instrument_id,timeframe,ts) DO UPDATE SET
				 open=excluded.open,high=excluded.high,low=excluded.low,close=excluded.close,volume=excluded.volume,
				 amount=excluded.amount,adjustment=excluded.adjustment,source=excluded.source,source_url=excluded.source_url,
				 fetched_at=excluded.fetched_at,quality=excluded.quality,metadata_json=excluded.metadata_json`,
				ident, tf, ts, o, h, l, c, vol, amt, adj, source, sURL, fetchedAt, qual, string(metaBytes),
			); err != nil {
				return err
			}
			imported++
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"imported": imported, "instrument_id": ident, "timeframe": tf}, nil
}

// ResampleWeekly aggregates daily bars into ISO-week bars.
func ResampleWeekly(daily []map[string]any) []map[string]any {
	if len(daily) == 0 {
		return []map[string]any{}
	}
	var order []string
	groups := map[string]map[string]any{}
	for _, b := range daily {
		ts := strVal(b["ts"])
		if len(ts) < 10 {
			continue
		}
		dt, err := time.Parse("2006-01-02", ts[:10])
		if err != nil {
			continue
		}
		y, w := dt.ISOWeek()
		key := fmt.Sprintf("%04d-W%02d", y, w)
		cur, exists := groups[key]
		if !exists {
			cp := map[string]any{}
			for k, v := range b {
				cp[k] = v
			}
			cp["timeframe"] = "1w"
			groups[key] = cp
			order = append(order, key)
			continue
		}
		if h := floatVal(b["high"]); h > floatVal(cur["high"]) {
			cur["high"] = h
		}
		if l := floatVal(b["low"]); l < floatVal(cur["low"]) {
			cur["low"] = l
		}
		cur["close"] = floatVal(b["close"])
		cur["ts"] = ts
		cur["volume"] = floatVal(cur["volume"]) + floatVal(b["volume"])
		if a, ok := b["amount"].(float64); ok {
			prevA, _ := cur["amount"].(float64)
			cur["amount"] = prevA + a
		}
	}
	sort.Strings(order)
	out := make([]map[string]any, 0, len(order))
	for _, k := range order {
		out = append(out, groups[k])
	}
	return out
}

func strVal(v any) string {
	s, _ := v.(string)
	return s
}

func floatVal(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case json.Number:
		f, _ := x.Float64()
		return f
	default:
		return 0
	}
}

func mapVal(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}
