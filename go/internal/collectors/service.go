package collectors

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/EdgarLi-Xun/StockAI/go/internal/db"
	"github.com/EdgarLi-Xun/StockAI/go/internal/engine"
)

// InstrumentMeta holds minimal instrument metadata used during collection.
type InstrumentMeta struct {
	ID         string
	Symbol     string
	Market     string
	Name       string
	AssetClass string
	Status     string
	RiskFlag   string
	Evidence   map[string]any
}

// Service coordinates concurrent market data, metals, disclosure, and reference data synchronization.
type Service struct {
	Pool       *db.Pool
	Dispatcher *Dispatcher
	Now        func() time.Time
	Log        func(msg string)
}

func NewService(pool *db.Pool, dispatcher *Dispatcher) *Service {
	return &Service{
		Pool:       pool,
		Dispatcher: dispatcher,
		Now:        core.NowShanghai,
		Log:        func(string) {},
	}
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().In(core.ShanghaiTZ)
	}
	return core.NowShanghai()
}

func (s *Service) log(msg string) {
	if s.Log != nil {
		s.Log(msg)
	}
}

// SyncInstrument fetches and persists bars or fund NAV for a single instrument with automatic backup failover.
func (s *Service) SyncInstrument(ctx context.Context, item InstrumentMeta, timeframe string) map[string]any {
	if timeframe == "" {
		timeframe = "1d"
	}
	nowT := s.now()

	if item.AssetClass == "fund" {
		rows, err := s.Dispatcher.Call(ctx, "fund_nav", map[string]any{"symbol": item.Symbol}, 20*time.Second)
		if err != nil {
			return map[string]any{"id": item.ID, "status": "unavailable", "message": truncateStr(err.Error(), 400)}
		}
		sort.Slice(rows, func(i, j int) bool { return rowString(rows[i], "净值日期") < rowString(rows[j], "净值日期") })
		latest := rows[len(rows)-1]
		day := rowString(latest, "净值日期")
		if len(day) > 10 {
			day = day[:10]
		}
		val, ok := rowFloat(latest, "单位净值")
		if !ok || !isFinite(val) || val <= 0 || day > nowT.Format("2006-01-02") {
			return map[string]any{"id": item.ID, "status": "unavailable", "message": "单位净值或估值日期无效"}
		}
		payload := map[string]any{
			"id":              item.ID,
			"price":           val,
			"quote_time":      day + "T00:00:00+08:00",
			"valuation_date":  day,
			"timestamp_basis": "净值估值日期，具体披露时刻未知",
			"fetched_at":      core.TimestampSec(nowT),
			"source":          "东方财富基金净值",
			"source_url":      fmt.Sprintf("https://fund.eastmoney.com/%s.html", item.Symbol),
			"currency":        "CNY",
			"unit":            "元/基金份额净值",
			"kind":            "nav",
			"status":          "success",
		}
		rawPayload, _ := core.CompactJSON(payload)
		if err := s.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx,
				`INSERT INTO market_quotes VALUES(?,?) ON CONFLICT(instrument_id) DO UPDATE SET payload_json=excluded.payload_json`,
				item.ID, string(rawPayload))
			return err
		}); err != nil {
			return map[string]any{"id": item.ID, "status": "unavailable", "message": truncateStr(err.Error(), 400)}
		}
		return map[string]any{"id": item.ID, "status": "success", "valuation_date": day, "message": "场外净值独立观察，不可按场内股票规则模拟买卖"}
	}

	if item.AssetClass == "metal" || item.AssetClass == "future" {
		return map[string]any{"id": item.ID, "status": "observed", "message": "独立观察渠道"}
	}

	existing, _ := BarsFor(ctx, s.Pool, item.ID, timeframe, 1)
	start := nowT.AddDate(0, 0, -800).Format("20060102")
	if len(existing) > 0 {
		if dt, err := core.ParseISO8601(existing[len(existing)-1].TS, core.ShanghaiTZ); err == nil {
			start = dt.AddDate(0, 0, -3).Format("20060102")
		}
	}
	args := map[string]any{
		"symbol":      item.Symbol,
		"market":      item.Market,
		"asset_class": item.AssetClass,
		"start":       start,
		"end":         nowT.Format("20060102"),
	}

	source := "东方财富"
	srcURL := fmt.Sprintf("https://quote.eastmoney.com/%s%s.html", strings.ToLower(item.Market), item.Symbol)
	if item.Market == "US" {
		source = "新浪财经"
		srcURL = fmt.Sprintf("https://finance.sina.com.cn/stock/usstock/cn/%s.shtml", strings.ToLower(item.Symbol))
	}

	var raw []RawRow
	var err error
	usedBackup := false
	if timeframe == "15m" || timeframe == "60m" {
		args["period"] = strings.TrimSuffix(timeframe, "m")
		raw, err = s.Dispatcher.Call(ctx, "minute", args, 20*time.Second)
	} else {
		raw, err = s.Dispatcher.Call(ctx, "daily", args, 20*time.Second)
		if err != nil && ctx.Err() == nil {
			backupRaw, bErr := s.Dispatcher.Call(ctx, "daily_backup", args, 20*time.Second)
			if bErr != nil {
				err = fmt.Errorf("主源：%v；备用源：%v", err, bErr)
			} else {
				raw = backupRaw
				err = nil
				usedBackup = true
				source = "新浪财经（备用）"
				srcURL = fmt.Sprintf("https://finance.sina.com.cn/realstock/company/%s%s/nc.shtml", strings.ToLower(item.Market), item.Symbol)
			}
		}
	}
	if err != nil {
		return map[string]any{"id": item.ID, "status": "unavailable", "message": truncateStr(err.Error(), 400)}
	}

	if timeframe == "1d" && len(start) == 8 {
		firstDay := start[:4] + "-" + start[4:6] + "-" + start[6:8]
		filtered := make([]RawRow, 0, len(raw))
		for _, r := range raw {
			d := rowString(r, "date", "日期", "day")
			if len(d) >= 10 {
				d = d[:10]
			}
			if d >= firstDay {
				filtered = append(filtered, r)
			}
		}
		raw = filtered
	}

	volUnit := "lot"
	if usedBackup || item.Market == "US" {
		volUnit = "share"
	}
	bars, err := NormalizeBars(raw, source, srcURL, timeframe, volUnit, item.Market, nowT)
	if err != nil {
		return map[string]any{"id": item.ID, "status": "unavailable", "message": truncateStr(err.Error(), 400)}
	}
	if len(bars) == 0 {
		return map[string]any{"id": item.ID, "status": "unavailable", "message": "没有已完成的有效K线"}
	}
	if err := SaveBars(ctx, s.Pool, item.ID, bars, timeframe, item.Market, item.AssetClass, nowT); err != nil {
		return map[string]any{"id": item.ID, "status": "unavailable", "message": truncateStr(err.Error(), 400)}
	}
	return map[string]any{
		"id":              item.ID,
		"status":          "success",
		"bars":            len(bars),
		"last_quote_time": bars[len(bars)-1].TS,
		"source":          source,
	}
}

// SyncReferenceData synchronizes calendar, listing/delisting tables, ETF names, and SSE suspensions.
func (s *Service) SyncReferenceData(ctx context.Context, actions []string) map[string]any {
	sources := make([]map[string]any, 0, len(actions))
	errs := make([]map[string]any, 0)
	nowT := s.now()
	ts := core.TimestampSec(nowT)

	for _, action := range actions {
		var args map[string]any
		if action == "sse_suspensions" {
			args = map[string]any{
				"start": nowT.AddDate(0, 0, -30).Format("20060102"),
				"end":   nowT.Format("20060102"),
			}
		}
		raw, err := s.Dispatcher.Call(ctx, action, args, 25*time.Second)
		if err != nil {
			errs = append(errs, map[string]any{"source": action, "error": truncateStr(err.Error(), 300)})
			s.log(fmt.Sprintf("%s 不可用：%s；保留缓存并标记缺失", action, truncateStr(err.Error(), 250)))
			continue
		}
		var storeErr error
		switch action {
		case "calendar":
			storeErr = s.storeCalendar(ctx, raw, ts)
		case "etf_names":
			storeErr = s.storeETFNames(ctx, raw)
		case "master_sh", "master_sz":
			storeErr = s.storeListings(ctx, action, raw, nowT)
		case "delist_sh", "delist_sz":
			storeErr = s.storeDelistings(ctx, action, raw, ts)
		case "sse_suspensions":
			storeErr = s.storeSSESuspensions(ctx, raw, nowT)
		}
		if storeErr != nil {
			errs = append(errs, map[string]any{"source": action, "error": truncateStr(storeErr.Error(), 300)})
			continue
		}
		sources = append(sources, map[string]any{"name": action, "status": "success", "count": len(raw)})
		s.log(fmt.Sprintf("%s 已同步 %d 条记录", action, len(raw)))
	}

	status := "success"
	if len(errs) > 0 {
		if len(sources) > 0 {
			status = "partial"
		} else {
			status = "unavailable"
		}
	}
	return map[string]any{"sources": sources, "errors": errs, "status": status}
}

func (s *Service) storeCalendar(ctx context.Context, raw []RawRow, ts string) error {
	daySet := make(map[string]struct{}, len(raw))
	days := make([]string, 0, len(raw))
	for _, r := range raw {
		d := rowString(r, "trade_date", "day", "日期")
		if len(d) >= 10 {
			d = d[:10]
		}
		if _, err := time.Parse("2006-01-02", d); err != nil {
			return fmt.Errorf("交易日历日期无效: %q", d)
		}
		if _, ok := daySet[d]; !ok {
			daySet[d] = struct{}{}
			days = append(days, d)
		}
	}
	sort.Strings(days)
	return s.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO calendar(day,source,fetched_at) VALUES(?,?,?) ON CONFLICT(day) DO UPDATE SET fetched_at=excluded.fetched_at`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, d := range days {
			if _, err := stmt.ExecContext(ctx, d, "新浪财经交易日历", ts); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Service) storeETFNames(ctx context.Context, raw []RawRow) error {
	return s.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `UPDATE instruments SET name=? WHERE symbol=? AND asset_class='etf' AND verified_at IS NULL`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, r := range raw {
			sym := pad6(rowString(r, "代码", "基金代码"))
			name := rowString(r, "名称", "基金简称")
			if sym != "" && name != "" {
				if _, err := stmt.ExecContext(ctx, name, sym); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

var reShortCode = regexp.MustCompile(`^\d{1,6}$`)

func (s *Service) storeListings(ctx context.Context, action string, raw []RawRow, nowT time.Time) error {
	market := "SZ"
	srcURL := "https://www.szse.cn/market/product/stock/list/index.html"
	if action == "master_sh" {
		market = "SH"
		srcURL = "https://www.sse.com.cn/assortment/stock/list/share/"
	}
	today := nowT.Format("2006-01-02")
	return s.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		for _, r := range raw {
			sym := pad6(rowString(r, "证券代码", "A股代码"))
			name := rowString(r, "证券简称", "A股简称")
			if sym == "" || name == "" || name == "None" {
				continue
			}
			var id, curStatus, curRisk, evRaw string
			var verifiedAt sql.NullString
			err := tx.QueryRowContext(ctx,
				`SELECT id,status,risk_flag,verified_at,evidence_json FROM instruments WHERE market=? AND symbol=? AND asset_class='stock'`,
				market, sym).Scan(&id, &curStatus, &curRisk, &verifiedAt, &evRaw)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			ev := map[string]any{}
			_ = json.Unmarshal([]byte(evRaw), &ev)
			listed := rowString(r, "上市日期", "A股上市日期")
			if len(listed) >= 10 {
				listed = listed[:10]
			}
			risk := nameRisk(name)
			if risk == "" {
				risk = curRisk
			}
			if reDateISO.MatchString(listed) && listed <= today {
				ev["exchange_listing_date"] = listed
				if del, ok := ev["exchange_delisting"].(map[string]any); ok {
					if eff, _ := del["effective_date"].(string); eff != "" && listed > eff {
						delete(ev, "exchange_delisting")
						delete(ev, "trading_status_events")
						delete(ev, "manual_trading_status_at")
						curStatus = "unknown"
						verifiedAt = sql.NullString{}
						risk = nameRisk(name)
						if risk == "" {
							risk = "unknown"
						}
					}
				}
			}
			newEv, _ := core.CompactJSON(ev)
			if _, err := tx.ExecContext(ctx,
				`UPDATE instruments SET name=?,source_url=?,status=?,risk_flag=?,verified_at=?,evidence_json=? WHERE id=?`,
				name, srcURL, curStatus, risk, verifiedAt, string(newEv), id); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Service) storeDelistings(ctx context.Context, action string, raw []RawRow, at string) error {
	market := "SZ"
	srcURL := "https://www.szse.cn/market/stock/suspend/index.html"
	codeKey, dateKey, nameKey := "证券代码", "终止上市日期", "证券简称"
	if action == "delist_sh" {
		market = "SH"
		srcURL = "https://www.sse.com.cn/assortment/stock/list/delisting/"
		codeKey, dateKey, nameKey = "公司代码", "暂停上市日期", "公司简称"
	}
	today := at[:10]
	return s.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		for _, r := range raw {
			sym := rowString(r, codeKey)
			eff := rowString(r, dateKey)
			if len(eff) >= 10 {
				eff = eff[:10]
			}
			if !reShortCode.MatchString(sym) || !reDateISO.MatchString(eff) || eff > today {
				continue
			}
			ident := market + ":" + pad6(sym)
			var curName, curStatus, evRaw string
			err := tx.QueryRowContext(ctx, `SELECT name,status,evidence_json FROM instruments WHERE id=? AND asset_class='stock'`, ident).
				Scan(&curName, &curStatus, &evRaw)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			ev := map[string]any{}
			_ = json.Unmarshal([]byte(evRaw), &ev)
			if listed, _ := ev["exchange_listing_date"].(string); listed > eff {
				continue
			}
			if prior, ok := ev["exchange_delisting"].(map[string]any); ok {
				if pEff, _ := prior["effective_date"].(string); pEff == eff && curStatus == "delisted" {
					continue
				}
			}
			delObj := map[string]any{"url": srcURL, "effective_date": eff, "fetched_at": at}
			ev["exchange_delisting"] = delObj
			name := rowString(r, nameKey)
			if name == "" {
				name = curName
			}
			evJSON, _ := core.CompactJSON(ev)
			delJSON, _ := core.CompactJSON(delObj)
			if _, err := tx.ExecContext(ctx, `UPDATE instruments SET name=?,status='delisted',evidence_json=? WHERE id=?`,
				name, string(evJSON), ident); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO risk_events(instrument_id,event_type,severity,title,source_url,verified_at,payload_json) VALUES(?,?,?,?,?,?,?)`,
				ident, "exchange_delisting", "warning", "交易所终止上市名单 · "+eff, srcURL, at, string(delJSON)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Service) storeSSESuspensions(ctx context.Context, raw []RawRow, at time.Time) error {
	return s.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		nextSession := func(day string) string {
			var next sql.NullString
			_ = tx.QueryRowContext(ctx, `SELECT MIN(day) FROM calendar WHERE day>?`, day).Scan(&next)
			return next.String
		}
		grouped := make(map[string][]engine.TradingStatusEvent)
		for _, r := range raw {
			evs := engine.SSEEvents(engine.SSERow{
				StartStopDate: rowString(r, "startStopDate"),
				EndStopDate:   rowString(r, "endStopDate"),
				ProductCode:   rowString(r, "productCode"),
				Type:          rowString(r, "type"),
				ControlType:   rowString(r, "controlType"),
				StopTime:      rowString(r, "stopTime"),
				EndStopReason: rowString(r, "endStopReason"),
			}, nextSession)
			if len(evs) > 0 {
				ident := "SH:" + rowString(r, "productCode")
				grouped[ident] = append(grouped[ident], evs...)
			}
		}
		for ident, evs := range grouped {
			var exists int
			if err := tx.QueryRowContext(ctx, `SELECT 1 FROM instruments WHERE id=? AND asset_class IN ('stock','etf')`, ident).Scan(&exists); err != nil {
				continue
			}
			if err := s.storeTradingEventsTx(ctx, tx, ident, evs, at); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Service) storeTradingEventsTx(ctx context.Context, tx *sql.Tx, ident string, updates []engine.TradingStatusEvent, at time.Time) error {
	var curStatus, evRaw string
	if err := tx.QueryRowContext(ctx, `SELECT status,evidence_json FROM instruments WHERE id=?`, ident).Scan(&curStatus, &evRaw); err != nil {
		return err
	}
	evMap := map[string]any{}
	_ = json.Unmarshal([]byte(evRaw), &evMap)

	var prev []engine.TradingStatusEvent
	if rawPrev, ok := evMap["trading_status_events"]; ok {
		if b, err := json.Marshal(rawPrev); err == nil {
			_ = json.Unmarshal(b, &prev)
		}
	}
	ts := core.TimestampSec(at)
	replacedKeys := make(map[string]struct{})
	verified := make([]engine.TradingStatusEvent, 0, len(updates))
	for _, ev := range updates {
		if (ev.Status != "active" && ev.Status != "suspended") || !engine.OfficialURL(ev.URL) {
			continue
		}
		if _, err := core.ParseISO8601(ev.EffectiveAt, core.ShanghaiTZ); err != nil {
			continue
		}
		ev.FetchedAt = ts
		replacedKeys[ev.NoticeKey] = struct{}{}
		verified = append(verified, ev)
	}
	if len(verified) > 0 {
		merged := make([]engine.TradingStatusEvent, 0, len(prev)+len(verified))
		for _, old := range prev {
			if _, drop := replacedKeys[old.NoticeKey]; !drop {
				merged = append(merged, old)
			}
		}
		merged = append(merged, verified...)
		sort.Slice(merged, func(i, j int) bool { return merged[i].EffectiveAt < merged[j].EffectiveAt })
		if len(merged) > 24 {
			merged = merged[len(merged)-24:]
		}
		evMap["trading_status_events"] = merged
		prev = merged
	}
	manualAt, _ := evMap["manual_trading_status_at"].(string)
	newStatus, _ := engine.CurrentStatus(curStatus, prev, manualAt, at)
	newEv, _ := core.CompactJSON(evMap)
	_, err := tx.ExecContext(ctx, `UPDATE instruments SET status=?,evidence_json=? WHERE id=?`, newStatus, string(newEv), ident)
	return err
}

// SyncMetals fetches international & domestic metal quotes and updates market_quotes.
func (s *Service) SyncMetals(ctx context.Context) []map[string]any {
	nowT := s.now()
	ts := core.TimestampSec(nowT)
	results := make([]map[string]any, 0)

	for _, action := range []string{"international_metals", "domestic_metals"} {
		rows, err := s.Dispatcher.Call(ctx, action, nil, 20*time.Second)
		if err != nil {
			results = append(results, map[string]any{"source": action, "status": "unavailable", "error": truncateStr(err.Error(), 300)})
			s.log(action + " 不可用：缺失数据不填造")
			continue
		}
		for _, row := range rows {
			name := rowString(row, "名称", "symbol", "name")
			upper := strings.ToUpper(name)
			ident := ""
			switch {
			case strings.Contains(name, "伦敦金") || upper == "XAU":
				ident = "FX:XAUUSD"
			case strings.Contains(name, "伦敦银") || upper == "XAG":
				ident = "FX:XAGUSD"
			case strings.Contains(name, "黄金") || strings.Contains(upper, "AU"):
				ident = "SHFE:AU0"
			case strings.Contains(name, "白银") || strings.Contains(upper, "AG"):
				ident = "SHFE:AG0"
			default:
				continue
			}
			price, ok := rowFloat(row, "最新价", "current_price", "price")
			day := rowString(row, "日期", "date")
			tm := rowString(row, "行情时间", "时间", "time")
			if !ok || !isFinite(price) || price <= 0 || len(day) < 10 || tm == "" {
				continue
			}
			quoteTS, err := ParseTS(day[:10]+"T"+tm, false, "CN")
			if err != nil {
				continue
			}
			if qt, err := core.ParseISO8601(quoteTS, core.ShanghaiTZ); err != nil || qt.After(nowT) {
				continue
			}
			currency, unit, kind, srcURL := "CNY", "元/千克", "continuous_future", "https://finance.sina.com.cn/futures/"
			if strings.HasPrefix(ident, "FX:") {
				currency, unit, kind, srcURL = "USD", "美元/金衡盎司", "spot", "https://finance.sina.com.cn/money/future/hf.html"
			} else if strings.Contains(ident, "AU") {
				unit = "元/克"
			}
			payload := map[string]any{
				"id": ident, "price": price, "quote_time": quoteTS, "fetched_at": ts,
				"source": "新浪财经", "source_url": srcURL,
				"currency": currency, "unit": unit, "kind": kind, "status": "success",
			}
			raw, _ := core.CompactJSON(payload)
			_ = s.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx,
					`INSERT INTO market_quotes VALUES(?,?) ON CONFLICT(instrument_id) DO UPDATE SET payload_json=excluded.payload_json`,
					ident, string(raw))
				return err
			})
			results = append(results, payload)
		}
	}
	return results
}

// SyncAll synchronizes reference data, all watched instruments concurrently, and metals.
func (s *Service) SyncAll(ctx context.Context) map[string]any {
	ref := s.SyncReferenceData(ctx, []string{"calendar", "master_sh", "master_sz", "etf_names", "delist_sh", "delist_sz"})
	items := s.watchedInstruments(ctx)

	instResults := make([]map[string]any, len(items))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for i, item := range items {
		i, item := i, item
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			instResults[i] = s.SyncInstrument(ctx, item, "1d")
		}()
	}
	wg.Wait()

	metals := s.SyncMetals(ctx)
	ref["instruments"] = instResults
	ref["metals"] = metals

	succeeded := 0
	complete := true
	for _, r := range append(append([]map[string]any{}, instResults...), metals...) {
		if r["status"] == "success" {
			succeeded++
		}
		if r["status"] == "unavailable" {
			complete = false
		}
	}
	refErrs, _ := ref["errors"].([]map[string]any)
	status := "unavailable"
	if succeeded > 0 && len(refErrs) == 0 && complete {
		status = "success"
	} else if succeeded > 0 {
		status = "partial"
	}
	ref["status"] = status
	return ref
}

func (s *Service) watchedInstruments(ctx context.Context) []InstrumentMeta {
	rows, err := s.Pool.ReadDB.QueryContext(ctx,
		`SELECT id,symbol,market,name,asset_class,status,risk_flag,evidence_json FROM instruments WHERE watched=1`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := make([]InstrumentMeta, 0)
	for rows.Next() {
		var m InstrumentMeta
		var evRaw string
		if rows.Scan(&m.ID, &m.Symbol, &m.Market, &m.Name, &m.AssetClass, &m.Status, &m.RiskFlag, &evRaw) == nil {
			m.Evidence = map[string]any{}
			_ = json.Unmarshal([]byte(evRaw), &m.Evidence)
			out = append(out, m)
		}
	}
	return out
}

func pad6(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	for len(s) < 6 {
		s = "0" + s
	}
	return s
}

func nameRisk(name string) string {
	u := strings.ToUpper(strings.TrimSpace(name))
	if strings.HasPrefix(u, "ST") || strings.HasPrefix(u, "*ST") || strings.HasPrefix(u, "SST") || strings.HasPrefix(u, "S*ST") {
		return "st"
	}
	if strings.HasPrefix(u, "退市") || strings.HasSuffix(u, "退") {
		return "warning"
	}
	return ""
}

func truncateStr(s string, maxLen int) string {
	rs := []rune(s)
	if len(rs) <= maxLen {
		return s
	}
	return string(rs[:maxLen])
}
