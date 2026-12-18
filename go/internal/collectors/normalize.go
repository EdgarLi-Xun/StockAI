package collectors

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // Embed IANA tzdata for America/New_York on minimal Windows/Linux images.

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/EdgarLi-Xun/StockAI/go/internal/db"
	"github.com/EdgarLi-Xun/StockAI/go/internal/engine"
)

const (
	SGEHistorySource = "上海黄金交易所 · 日行情"
	SGEHistoryURL    = "https://www.sge.com.cn/sjzx/quotation_daily_new"
	BLSCPIURL        = "https://api.bls.gov/publicAPI/v2/timeseries/data/CUUR0000SA0"
	BLSCPISeries     = "CUUR0000SA0"
)

type SGEContract struct {
	Symbol string
	Unit   string
}

var SGEHistory = map[string]SGEContract{
	"SGE:AU99.99": {Symbol: "Au99.99", Unit: "元/克"},
	"SGE:AGTD":    {Symbol: "Ag(T+D)", Unit: "元/千克"},
}

var MetalLinkedSecurities = map[string]string{
	"SH:601899": "紫金矿业",
	"SH:600547": "山东黄金",
	"SH:600489": "中金黄金",
	"SZ:000603": "盛达资源",
	"SZ:002716": "湖南白银",
	"SZ:000426": "兴业银锡",
	"SH:518880": "华安黄金 ETF",
}

var nyLoc = func() *time.Location {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		return time.FixedZone("EST", -5*3600)
	}
	return loc
}()

// ParseTS parses a bar date/timestamp according to market close time and local timezone,
// then converts to Asia/Shanghai ISO-8601 seconds, matching backend/collectors.py parse_ts().
func ParseTS(raw string, daily bool, market string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("缺少行情时间")
	}
	parsed, err := core.ParseISO8601(s, core.ShanghaiTZ)
	if err != nil {
		return "", err
	}
	if daily {
		y, m, d := parsed.Year(), parsed.Month(), parsed.Day()
		switch market {
		case "US":
			parsed = time.Date(y, m, d, 16, 0, 0, 0, nyLoc)
		case "HK":
			parsed = time.Date(y, m, d, 16, 0, 0, 0, core.ShanghaiTZ)
		default:
			parsed = time.Date(y, m, d, 15, 0, 0, 0, core.ShanghaiTZ)
		}
	}
	return core.TimestampSec(parsed), nil
}

// RawRow is a generic key-value record returned by native or Python collectors.
type RawRow map[string]any

func rowVal(row RawRow, keys ...string) any {
	for _, k := range keys {
		if v, ok := row[k]; ok && v != nil {
			return v
		}
	}
	return nil
}

func rowString(row RawRow, keys ...string) string {
	v := rowVal(row, keys...)
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case json.Number:
		return x.String()
	case float64:
		if math.Trunc(x) == x {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'g', -1, 64)
	default:
		return strings.TrimSpace(fmt.Sprintf("%v", v))
	}
}

func rowFloat(row RawRow, keys ...string) (float64, bool) {
	v := rowVal(row, keys...)
	if v == nil {
		return 0, false
	}
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case string:
		s := strings.TrimSpace(strings.ReplaceAll(x, ",", ""))
		if s == "" || s == "-" || s == "--" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		return f, err == nil
	default:
		return 0, false
	}
}

func isFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

// NormalizeBars validates OHLCV integrity, drops future/unclosed bars, converts lots to shares,
// checks duplicate timestamps, and returns bars sorted ascending by timestamp.
func NormalizeBars(rows []RawRow, source, sourceURL, timeframe, volumeUnit, market string, nowT time.Time) ([]engine.Bar, error) {
	if nowT.IsZero() {
		nowT = core.NowShanghai()
	}
	fetchedAt := core.TimestampSec(nowT)
	if timeframe == "" {
		timeframe = "1d"
	}
	if volumeUnit == "" {
		volumeUnit = "lot"
	}
	if market == "" {
		market = "CN"
	}

	tsBasis := "提供方分钟K线时点"
	if timeframe == "1d" {
		tsBasis = "交易日及该市场常规收盘时点，非逐笔时间"
	}

	seen := make(map[string]struct{}, len(rows))
	out := make([]engine.Bar, 0, len(rows))

	for _, row := range rows {
		rawTS := rowString(row, "date", "日期", "时间", "day")
		ts, err := ParseTS(rawTS, timeframe == "1d", market)
		if err != nil {
			return nil, fmt.Errorf("解析行情时间失败 %q: %w", rawTS, err)
		}
		barTime, _ := core.ParseISO8601(ts, core.ShanghaiTZ)
		if barTime.After(nowT) {
			continue // Drop incomplete future bar.
		}

		openV, okO := rowFloat(row, "open", "开盘")
		highV, okH := rowFloat(row, "high", "最高")
		lowV, okL := rowFloat(row, "low", "最低")
		closeV, okC := rowFloat(row, "close", "收盘")
		volV, okV := rowFloat(row, "volume", "成交量")
		if !okO || !okH || !okL || !okC || !okV {
			return nil, fmt.Errorf("行情数据校验失败 %s：零值、缺失或 OHLC 冲突", ts)
		}
		if !isFinite(openV) || !isFinite(highV) || !isFinite(lowV) || !isFinite(closeV) || !isFinite(volV) ||
			openV <= 0 || highV <= 0 || lowV <= 0 || closeV <= 0 || volV < 0 ||
			lowV > math.Min(openV, closeV) || highV < math.Max(openV, closeV) || lowV > highV {
			return nil, fmt.Errorf("行情数据校验失败 %s：零值、缺失或 OHLC 冲突", ts)
		}
		if volumeUnit == "lot" {
			volV *= 100
		}

		var amtPtr *float64
		if rawAmt := rowVal(row, "amount", "成交额"); rawAmt != nil {
			amt, ok := rowFloat(row, "amount", "成交额")
			if !ok || !isFinite(amt) || amt < 0 {
				return nil, errors.New("成交额无效")
			}
			amtPtr = &amt
		}

		if _, dup := seen[ts]; dup {
			return nil, errors.New("行情含有重复时间戳")
		}
		seen[ts] = struct{}{}

		out = append(out, engine.Bar{
			TS:         ts,
			Open:       openV,
			High:       highV,
			Low:        lowV,
			Close:      closeV,
			Volume:     volV,
			Amount:     amtPtr,
			Adjustment: "none",
			Source:     source,
			SourceURL:  sourceURL,
			FetchedAt:  fetchedAt,
			Quality:    "valid",
			Metadata: engine.BarMetadata{
				VolumeUnit:               "share",
				PriceUnit:                "CNY/share",
				HistoricalStatusVerified: false,
				CorporateActionsVerified: false,
			},
		})
		_ = tsBasis // preserved in raw metadata map when persisting
	}

	sort.Slice(out, func(i, j int) bool { return out[i].TS < out[j].TS })
	return out, nil
}

// SaveBars validates the entire batch before persisting atomically inside one write transaction.
func SaveBars(ctx context.Context, pool *db.Pool, ident string, bars []engine.Bar, timeframe, market, assetClass string, nowT time.Time) error {
	if nowT.IsZero() {
		nowT = core.NowShanghai()
	}
	if timeframe == "" {
		timeframe = "1d"
	}
	currency := "CNY"
	switch market {
	case "HK":
		currency = "HKD"
	case "US":
		currency = "USD"
	}
	priceUnit := currency + "/share"
	if assetClass == "index" {
		priceUnit = "index_points"
	}
	tsBasis := "提供方分钟K线时点"
	if timeframe == "1d" {
		tsBasis = "交易日及该市场常规收盘时点，非逐笔时间"
	}

	type prepared struct {
		bar      engine.Bar
		metaJSON string
	}
	batch := make([]prepared, 0, len(bars))
	for _, b := range bars {
		dt, err := core.ParseISO8601(b.TS, core.ShanghaiTZ)
		if err != nil || dt.After(nowT) ||
			(b.Adjustment != "none" && b.Adjustment != "qfq" && b.Adjustment != "hfq") ||
			b.Source == "" {
			return errors.New("缺少复权口径、来源或有效报价时间")
		}
		u, err := url.Parse(b.SourceURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return errors.New("缺少复权口径、来源或有效报价时间")
		}
		if !isFinite(b.Open) || !isFinite(b.High) || !isFinite(b.Low) || !isFinite(b.Close) || !isFinite(b.Volume) ||
			b.Open <= 0 || b.High <= 0 || b.Low <= 0 || b.Close <= 0 || b.Volume < 0 ||
			b.Low > math.Min(b.Open, b.Close) || b.High < math.Max(b.Open, b.Close) || b.High < b.Low {
			return errors.New("OHLCV 数据不合法")
		}
		if b.FetchedAt == "" {
			b.FetchedAt = core.TimestampSec(nowT)
		}
		if b.Quality == "" {
			b.Quality = "valid"
		}
		metaMap := map[string]any{
			"volume_unit":                "share",
			"price_unit":                 priceUnit,
			"currency":                   currency,
			"historical_status_verified": b.Metadata.HistoricalStatusVerified,
			"corporate_actions_verified": b.Metadata.CorporateActionsVerified,
			"timestamp_basis":            tsBasis,
		}
		if b.Metadata.TradingStatus != "" {
			metaMap["trading_status"] = b.Metadata.TradingStatus
		}
		if b.Metadata.RiskFlag != "" {
			metaMap["risk_flag"] = b.Metadata.RiskFlag
		}
		rawMeta, err := core.CompactJSON(metaMap)
		if err != nil {
			return err
		}
		batch = append(batch, prepared{bar: b, metaJSON: string(rawMeta)})
	}

	return pool.WriteTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO bars(instrument_id,timeframe,ts,open,high,low,close,volume,amount,adjustment,source,source_url,fetched_at,quality,metadata_json)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(instrument_id,timeframe,ts) DO UPDATE SET
			open=excluded.open,high=excluded.high,low=excluded.low,close=excluded.close,volume=excluded.volume,
			amount=excluded.amount,adjustment=excluded.adjustment,source=excluded.source,source_url=excluded.source_url,
			fetched_at=excluded.fetched_at,quality=excluded.quality,metadata_json=excluded.metadata_json`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, item := range batch {
			b := item.bar
			if _, err := stmt.ExecContext(ctx, ident, timeframe, b.TS, b.Open, b.High, b.Low, b.Close, b.Volume,
				b.Amount, b.Adjustment, b.Source, b.SourceURL, b.FetchedAt, b.Quality, item.metaJSON); err != nil {
				return err
			}
		}
		return nil
	})
}

// BarsFor reads the latest limit bars for (ident, timeframe) in ascending timestamp order.
func BarsFor(ctx context.Context, pool *db.Pool, ident, timeframe string, limit int) ([]engine.Bar, error) {
	if timeframe == "" {
		timeframe = "1d"
	}
	if limit <= 0 {
		limit = 2000
	}
	rows, err := pool.ReadDB.QueryContext(ctx,
		`SELECT ts,open,high,low,close,volume,amount,adjustment,source,source_url,fetched_at,quality,metadata_json
		 FROM (SELECT * FROM bars WHERE instrument_id=? AND timeframe=? ORDER BY ts DESC LIMIT ?) ORDER BY ts`,
		ident, timeframe, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]engine.Bar, 0)
	for rows.Next() {
		var b engine.Bar
		var amt sql.NullFloat64
		var metaRaw string
		if err := rows.Scan(&b.TS, &b.Open, &b.High, &b.Low, &b.Close, &b.Volume, &amt,
			&b.Adjustment, &b.Source, &b.SourceURL, &b.FetchedAt, &b.Quality, &metaRaw); err != nil {
			return nil, err
		}
		if amt.Valid {
			v := amt.Float64
			b.Amount = &v
		}
		if metaRaw != "" {
			_ = json.Unmarshal([]byte(metaRaw), &b.Metadata)
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// CalendarContext queries the persisted trading calendar and reports whether today is verified and the last completed session.
func CalendarContext(ctx context.Context, pool *db.Pool, at time.Time) (engine.CalendarContext, error) {
	if at.IsZero() {
		at = core.NowShanghai()
	}
	at = at.In(core.ShanghaiTZ)
	day := at.Format("2006-01-02")

	var first, last sql.NullString
	if err := pool.ReadDB.QueryRowContext(ctx, `SELECT MIN(day), MAX(day) FROM calendar`).Scan(&first, &last); err != nil {
		return engine.CalendarContext{}, err
	}
	known := first.Valid && last.Valid && first.String <= day && day <= last.String
	var isTrading *bool
	if known {
		var found string
		err := pool.ReadDB.QueryRowContext(ctx, `SELECT day FROM calendar WHERE day=?`, day).Scan(&found)
		v := err == nil
		isTrading = &v
	}
	hm := at.Format("15:04")
	var latest sql.NullString
	if err := pool.ReadDB.QueryRowContext(ctx,
		`SELECT MAX(day) FROM calendar WHERE day<? OR (day=? AND ?>='15:00')`, day, day, hm).Scan(&latest); err != nil {
		return engine.CalendarContext{}, err
	}
	note := "交易日历未覆盖当前日期，禁止按工作日推算交易日"
	if known {
		note = "日线为已完成交易日收盘数据"
	}
	return engine.CalendarContext{
		Date:                 day,
		Timezone:             "Asia/Shanghai",
		IsTradingDay:         isTrading,
		CalendarVerified:     known,
		LastCompletedSession: latest.String,
		Note:                 note,
	}, nil
}

// FreshReasons checks bar freshness against the verified calendar, matching backend/collectors.py fresh_reasons().
func FreshReasons(bar *engine.Bar, cal engine.CalendarContext, at time.Time) []string {
	if bar == nil {
		return []string{"没有已确认行情"}
	}
	if at.IsZero() {
		at = core.NowShanghai()
	}
	errs := make([]string, 0)
	if !cal.CalendarVerified || cal.LastCompletedSession == "" {
		errs = append(errs, "交易日历未核验")
	} else if len(bar.TS) < 10 || bar.TS[:10] != cal.LastCompletedSession {
		errs = append(errs, "行情不是最近已完成交易日，已过期")
	}
	if bar.Quality != "valid" || bar.Adjustment != "none" {
		errs = append(errs, "行情质量或成交价格复权口径不合格")
	}
	if bar.SourceURL == "" || bar.Source == "" {
		errs = append(errs, "缺少价格来源")
	}
	if bt, err := core.ParseISO8601(bar.TS, core.ShanghaiTZ); err == nil && bt.After(at) {
		errs = append(errs, "行情时间在未来")
	}
	return errs
}

// SGELastClosedDay returns today if at >= 15:30 Shanghai time, else yesterday.
func SGELastClosedDay(at time.Time) string {
	if at.IsZero() {
		at = core.NowShanghai()
	}
	at = at.In(core.ShanghaiTZ)
	if at.Hour() > 15 || (at.Hour() == 15 && at.Minute() >= 30) {
		return at.Format("2006-01-02")
	}
	return at.AddDate(0, 0, -1).Format("2006-01-02")
}

// NewerSpot returns spot only when it is valid and strictly newer than barTS.
func NewerSpot(barTS string, spot *engine.MarketQuote) *engine.MarketQuote {
	if spot == nil || spot.Kind != "spot" || spot.QuoteTime == "" || !isFinite(spot.Price) || spot.Price <= 0 {
		return nil
	}
	if barTS != "" && spot.QuoteTime <= barTS {
		return nil
	}
	return spot
}
