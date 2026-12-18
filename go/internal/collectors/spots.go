package collectors

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
)

// SpotTarget identifies a watched security or benchmark index for spot refresh.
type SpotTarget struct {
	ID         string
	Symbol     string
	Market     string
	Name       string
	AssetClass string
}

func spotSecIDs(item SpotTarget) []string {
	switch item.Market {
	case "SH":
		return []string{"1." + item.Symbol}
	case "SZ":
		return []string{"0." + item.Symbol}
	case "HK":
		padded := item.Symbol
		for len(padded) < 5 {
			padded = "0" + padded
		}
		return []string{"116." + padded}
	case "US":
		return []string{"105." + item.Symbol, "106." + item.Symbol, "107." + item.Symbol}
	default:
		return nil
	}
}

// FetchEastMoneySpots fetches a batch of latest quotes from push2.eastmoney.com/api/qt/ulist.np/get.
func (c *NativeClient) FetchEastMoneySpots(ctx context.Context, secids []string) ([]RawRow, error) {
	q := url.Values{
		"fltt":   {"2"},
		"invt":   {"2"},
		"fields": {"f12,f13,f14,f2,f3,f5,f6,f15,f16,f17,f18,f124"},
		"secids": {strings.Join(secids, ",")},
	}
	raw, status, err := c.doGet(ctx, c.Endpoints.EastMoneySpot+"?"+q.Encode(),
		map[string]string{"Referer": "https://quote.eastmoney.com/"}, 4*1024*1024, true)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("东方财富批量最新价失败 %d", status)
	}
	var payload struct {
		Data *struct {
			Diff json.RawMessage `json:"diff"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || payload.Data == nil || len(payload.Data.Diff) == 0 {
		return nil, nil
	}
	var sliceDiff []RawRow
	if err := core.DecodeJSONUseNumber(payload.Data.Diff, &sliceDiff); err == nil {
		return sliceDiff, nil
	}
	var mapDiff map[string]RawRow
	if err := core.DecodeJSONUseNumber(payload.Data.Diff, &mapDiff); err == nil {
		out := make([]RawRow, 0, len(mapDiff))
		for _, v := range mapDiff {
			out = append(out, v)
		}
		return out, nil
	}
	return nil, nil
}

// FetchFundEstimate fetches intraday fund valuation from fundgz.1234567.com.cn/js/{symbol}.js.
func (c *NativeClient) FetchFundEstimate(ctx context.Context, item SpotTarget, fetched string) (map[string]any, error) {
	raw, status, err := c.doGet(ctx, strings.TrimRight(c.Endpoints.FundEstimate, "/")+"/"+item.Symbol+".js",
		map[string]string{"Referer": "https://fund.eastmoney.com/"}, 512*1024, true)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("基金估值请求失败 %d", status)
	}
	text := string(raw)
	l, r := strings.IndexByte(text, '{'), strings.LastIndexByte(text, '}')
	if l < 0 || r <= l {
		return nil, fmt.Errorf("基金估值无数据")
	}
	var data RawRow
	if err := core.DecodeJSONUseNumber([]byte(text[l:r+1]), &data); err != nil {
		return nil, err
	}
	estStr := rowString(data, "gsz")
	navStr := rowString(data, "dwjz")
	estimated := estStr != ""
	price, ok := rowFloat(RawRow{"v": estStr}, "v")
	if !ok {
		estimated = false
		price, ok = rowFloat(RawRow{"v": navStr}, "v")
	}
	if !ok || !isFinite(price) || price <= 0 {
		return nil, fmt.Errorf("基金价格无效")
	}
	var prev any
	if estimated {
		if pv, ok := rowFloat(RawRow{"v": navStr}, "v"); ok && isFinite(pv) && pv > 0 {
			prev = pv
		}
	}
	var change any
	if ch, ok := rowFloat(data, "gszzl"); ok && isFinite(ch) {
		change = ch
	}
	qt := fetched
	rawTime := rowString(data, "gztime")
	if len(rawTime) >= 16 && rawTime[4] == '-' && rawTime[10] == ' ' {
		qt = rawTime[:10] + "T" + rawTime[11:16] + ":00+08:00"
	} else if jz := rowString(data, "jzrq"); len(jz) >= 10 {
		qt = jz[:10] + "T00:00:00+08:00"
	}
	source := "东方财富基金净值"
	basis := "最近公布净值日期"
	if estimated {
		source = "东方财富基金估值"
		basis = "盘中估算时点"
	}
	return map[string]any{
		"id":              item.ID,
		"price":           price,
		"prev_close":      prev,
		"change_pct":      change,
		"quote_time":      qt,
		"fetched_at":      fetched,
		"source":          source,
		"source_url":      fmt.Sprintf("https://fund.eastmoney.com/%s.html", item.Symbol),
		"currency":        "CNY",
		"unit":            "元/份",
		"kind":            "spot",
		"status":          "success",
		"timestamp_basis": basis,
	}, nil
}

func spotTimeFromUnix(raw any, nowT time.Time) string {
	f, ok := rowFloat(RawRow{"v": raw}, "v")
	if !ok {
		return ""
	}
	val := int64(f)
	if val > 1e12 {
		val /= 1000
	}
	if val <= 0 {
		return ""
	}
	moment := time.Unix(val, 0).In(core.ShanghaiTZ)
	if moment.After(nowT.Add(5 * time.Minute)) {
		return ""
	}
	return core.TimestampSec(moment)
}

func foldAlphaNum(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

func preferUSRow(rows []RawRow, item SpotTarget) RawRow {
	priced := make([]RawRow, 0, len(rows))
	for _, r := range rows {
		if p, ok := rowFloat(r, "f2"); ok && isFinite(p) && p > 0 {
			priced = append(priced, r)
		}
	}
	if len(priced) == 0 {
		return nil
	}
	upper := strings.ToUpper(item.Name)
	prefer := ""
	switch {
	case strings.Contains(upper, "NASDAQ") || strings.Contains(item.Name, "纳斯达克"):
		prefer = "105"
	case strings.Contains(upper, "NYSE") || strings.Contains(item.Name, "纽交所"):
		prefer = "106"
	case strings.Contains(upper, "AMEX") || strings.Contains(item.Name, "美交所"):
		prefer = "107"
	}
	folded := foldAlphaNum(item.Name)
	scoreOf := func(r RawRow) (int, int, float64) {
		q := foldAlphaNum(rowString(r, "f14"))
		named := 0
		if folded != "" && q != "" && (strings.Contains(folded, q) || strings.Contains(q, folded)) {
			named = 3
		} else if len(folded) >= 4 && strings.HasPrefix(q, folded[:4]) {
			named = 1
		}
		prefHit := 0
		if prefer != "" && rowString(r, "f13") == prefer {
			prefHit = 2
		}
		amt, _ := rowFloat(r, "f6")
		if !isFinite(amt) || amt < 0 {
			amt = 0
		}
		return named, prefHit, amt
	}
	best := priced[0]
	b1, b2, b3 := scoreOf(best)
	for _, r := range priced[1:] {
		c1, c2, c3 := scoreOf(r)
		if c1 > b1 || (c1 == b1 && c2 > b2) || (c1 == b1 && c2 == b2 && c3 > b3) {
			best, b1, b2, b3 = r, c1, c2, c3
		}
	}
	return best
}

func buildSpotPayload(item SpotTarget, row RawRow, fetched string, nowT time.Time) map[string]any {
	price, ok := rowFloat(row, "f2")
	if !ok || !isFinite(price) || price <= 0 {
		return nil
	}
	code := strings.TrimLeft(rowString(row, "f12"), "0")
	if code != strings.TrimLeft(item.Symbol, "0") {
		return nil
	}
	optPos := func(k string) any {
		if v, ok := rowFloat(row, k); ok && isFinite(v) && v > 0 {
			return v
		}
		return nil
	}
	var change any
	if ch, ok := rowFloat(row, "f3"); ok && isFinite(ch) {
		change = ch
	}
	providerTime := spotTimeFromUnix(row["f124"], nowT)
	unit, srcURL, currency := "元/股", fmt.Sprintf("https://quote.eastmoney.com/%s%s.html", strings.ToLower(item.Market), item.Symbol), "CNY"
	switch {
	case item.AssetClass == "index":
		unit, srcURL, currency = "点", fmt.Sprintf("https://quote.eastmoney.com/zs%s.html", item.Symbol), "CNY"
	case item.Market == "HK":
		padded := item.Symbol
		for len(padded) < 5 {
			padded = "0" + padded
		}
		unit, srcURL, currency = "港元/股", fmt.Sprintf("https://quote.eastmoney.com/hk/%s.html", padded), "HKD"
	case item.Market == "US":
		unit, srcURL, currency = "美元/股", fmt.Sprintf("https://quote.eastmoney.com/us/%s.html", item.Symbol), "USD"
	}
	qt, basis := fetched, "采集时刻，提供方未返回逐笔时间"
	if providerTime != "" {
		qt, basis = providerTime, "提供方最新价时点"
	}
	return map[string]any{
		"id":              item.ID,
		"price":           price,
		"prev_close":      optPos("f18"),
		"change_pct":      change,
		"open":            optPos("f17"),
		"high":            optPos("f15"),
		"low":             optPos("f16"),
		"volume":          optPos("f5"),
		"quote_time":      qt,
		"fetched_at":      fetched,
		"source":          "东方财富最新价",
		"source_url":      srcURL,
		"currency":        currency,
		"unit":            unit,
		"kind":            "spot",
		"status":          "success",
		"timestamp_basis": basis,
	}
}

// SyncSpots refreshes intraday latest quotes for all active watchlist items & SH/SZ indices without mutating daily bars.
func (s *Service) SyncSpots(ctx context.Context) (map[string]any, error) {
	targets, err := s.spotTargets(ctx)
	if err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		return map[string]any{"status": "success", "updated": 0, "errors": []string{}}, nil
	}

	native, ok := s.Dispatcher.Native.(*NativeClient)
	if !ok {
		return map[string]any{"status": "unavailable", "updated": 0, "errors": []string{"未启用原生最新价适配器"}}, nil
	}

	var quoted, funds []SpotTarget
	type mkKey struct{ market, symbol string }
	byKey := make(map[mkKey]SpotTarget)
	byID := make(map[string]SpotTarget)
	for _, t := range targets {
		byID[t.ID] = t
		if t.AssetClass == "fund" {
			funds = append(funds, t)
		} else {
			quoted = append(quoted, t)
			byKey[mkKey{t.Market, t.Symbol}] = t
		}
	}

	seenSec := make(map[string]struct{})
	secids := make([]string, 0, len(quoted))
	for _, item := range quoted {
		for _, sid := range spotSecIDs(item) {
			if _, ok := seenSec[sid]; !ok {
				seenSec[sid] = struct{}{}
				secids = append(secids, sid)
			}
		}
	}

	nowT := s.now()
	fetched := core.TimestampSec(nowT)
	type quotePair struct {
		id      string
		payload map[string]any
	}
	pending := make([]quotePair, 0, len(targets))
	errs := make([]string, 0)

	marketCode := map[string]string{"1": "SH", "0": "SZ", "116": "HK", "105": "US", "106": "US", "107": "US"}
	for start := 0; start < len(secids); start += 40 {
		end := start + 40
		if end > len(secids) {
			end = len(secids)
		}
		rows, err := native.FetchEastMoneySpots(ctx, secids[start:end])
		if err != nil {
			errs = append(errs, truncateStr(err.Error(), 200))
			continue
		}
		usRows := make(map[string][]RawRow)
		for _, row := range rows {
			code := rowString(row, "f12")
			code = strings.TrimSuffix(code, ".0")
			if reDigitsOnly.MatchString(code) && len(code) < 6 {
				code = strings.Repeat("0", 6-len(code)) + code
			}
			mkt := marketCode[rowString(row, "f13")]
			item, found := byKey[mkKey{mkt, code}]
			if !found {
				var matches []SpotTarget
				for k, v := range byKey {
					if k.symbol == code || strings.TrimLeft(k.symbol, "0") == strings.TrimLeft(code, "0") {
						matches = append(matches, v)
					}
				}
				if len(matches) == 1 {
					item, found = matches[0], true
				}
			}
			if !found {
				continue
			}
			if item.Market == "US" {
				usRows[item.ID] = append(usRows[item.ID], row)
				continue
			}
			if pl := buildSpotPayload(item, row, fetched, nowT); pl != nil {
				pending = append(pending, quotePair{id: item.ID, payload: pl})
			}
		}
		for ident, choices := range usRows {
			item := byID[ident]
			if chosen := preferUSRow(choices, item); chosen != nil {
				if pl := buildSpotPayload(item, chosen, fetched, nowT); pl != nil {
					pending = append(pending, quotePair{id: ident, payload: pl})
				}
			}
		}
	}

	if len(funds) > 0 {
		var wg sync.WaitGroup
		var mu sync.Mutex
		sem := make(chan struct{}, 4)
		for _, f := range funds {
			f := f
			wg.Add(1)
			go func() {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				pl, err := native.FetchFundEstimate(ctx, f, fetched)
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					errs = append(errs, truncateStr(err.Error(), 200))
				} else {
					pending = append(pending, quotePair{id: f.ID, payload: pl})
				}
			}()
		}
		wg.Wait()
	}

	if len(pending) > 0 {
		if err := s.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
			for _, qp := range pending {
				raw, err := core.CompactJSON(qp.payload)
				if err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO market_quotes VALUES(?,?) ON CONFLICT(instrument_id) DO UPDATE SET payload_json=excluded.payload_json`,
					qp.id, string(raw)); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}

	status := "success"
	if len(pending) > 0 && len(errs) > 0 {
		status = "partial"
	} else if len(pending) == 0 && len(errs) > 0 {
		status = "unavailable"
	}
	return map[string]any{"status": status, "updated": len(pending), "errors": errs}, nil
}

func (s *Service) spotTargets(ctx context.Context) ([]SpotTarget, error) {
	var hasCloud int
	_ = s.Pool.ReadDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name IN ('user_watchlist','users')`).Scan(&hasCloud)

	var query string
	if hasCloud == 2 {
		query = `SELECT DISTINCT id,symbol,market,name,asset_class FROM (
			SELECT i.id,i.symbol,i.market,i.name,i.asset_class FROM instruments i
			JOIN user_watchlist w ON w.instrument_id=i.id JOIN users u ON u.id=w.user_id
			WHERE u.status='active' AND i.market IN ('SH','SZ','HK','US','FUND') AND i.asset_class IN ('stock','etf','index','fund')
			UNION
			SELECT id,symbol,market,name,asset_class FROM instruments WHERE asset_class='index' AND market IN ('SH','SZ'))`
	} else {
		query = `SELECT id,symbol,market,name,asset_class FROM instruments
			WHERE market IN ('SH','SZ','HK','US','FUND') AND asset_class IN ('stock','etf','index','fund')
			AND (watched=1 OR (asset_class='index' AND market IN ('SH','SZ')))`
	}
	rows, err := s.Pool.ReadDB.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SpotTarget, 0)
	for rows.Next() {
		var t SpotTarget
		if err := rows.Scan(&t.ID, &t.Symbol, &t.Market, &t.Name, &t.AssetClass); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
