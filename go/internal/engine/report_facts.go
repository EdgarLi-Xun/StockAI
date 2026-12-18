package engine

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
)

const (
	MetalReturnWindow = 20
	MinMetalSamples   = 10
)

var MetalNames = []struct {
	ID   string
	Name string
}{
	{"FX:XAUUSD", "伦敦金现货"},
	{"FX:XAGUSD", "伦敦银现货"},
	{"SHFE:AU0", "沪金主力连续"},
	{"SHFE:AG0", "沪银主力连续"},
	{"SGE:AU99.99", "上金所 Au99.99"},
	{"SH:518880", "华安黄金 ETF"},
}

type SourceRef struct {
	ID           string `json:"id"`
	InstrumentID string `json:"instrument_id"`
	URL          string `json:"url"`
	Source       string `json:"source"`
	QuoteTime    string `json:"quote_time"`
	CollectedAt  string `json:"collected_at"`
}

func AddSource(sources *[]SourceRef, instrumentID, rawURL, source, quoteTime, collectedAt string) string {
	id := fmt.Sprintf("s%d", len(*sources)+1)
	*sources = append(*sources, SourceRef{
		ID:           id,
		InstrumentID: instrumentID,
		URL:          rawURL,
		Source:       source,
		QuoteTime:    quoteTime,
		CollectedAt:  collectedAt,
	})
	return id
}

type MarketQuote struct {
	ID        string   `json:"id"`
	Name      string   `json:"name,omitempty"`
	Price     float64  `json:"price"`
	QuoteTime string   `json:"quote_time"`
	FetchedAt string   `json:"fetched_at"`
	Source    string   `json:"source"`
	SourceURL string   `json:"source_url"`
	Currency  string   `json:"currency"`
	Unit      string   `json:"unit"`
	Kind      string   `json:"kind"`
	Status    string   `json:"status"`
	Stale     bool     `json:"stale"`
	SourceIDs []string `json:"source_ids,omitempty"`
}

type GoldSilverRatio struct {
	Value           float64  `json:"value"`
	GoldQuoteTime   string   `json:"gold_quote_time"`
	SilverQuoteTime string   `json:"silver_quote_time"`
	Stale           bool     `json:"stale"`
	SourceIDs       []string `json:"source_ids"`
}

// ParseQuoteTime matches backend/report_facts.py quote_time().
func ParseQuoteTime(q MarketQuote) (time.Time, error) {
	if q.Kind == "sge_daily" && len(q.QuoteTime) == 10 {
		return time.ParseInLocation("2006-01-02", q.QuoteTime, core.ShanghaiTZ)
	}
	return core.ParseISO8601(q.QuoteTime, core.ShanghaiTZ)
}

// QuoteStale matches backend/report_facts.py quote_stale().
func QuoteStale(q MarketQuote, at time.Time, spotHours float64) bool {
	if spotHours <= 0 {
		spotHours = 1
	}
	qt, err := ParseQuoteTime(q)
	if err != nil {
		return true
	}
	seconds := at.Sub(qt).Seconds()
	cutoff := spotHours
	if q.Kind == "sge_daily" || q.Kind == "etf_close" {
		cutoff = 24
	}
	return seconds < 0 || seconds > cutoff*3600
}

// ComputeGoldSilverRatio matches backend/report_facts.py gold_silver_ratio().
func ComputeGoldSilverRatio(quotes []MarketQuote, at time.Time) *GoldSilverRatio {
	var gold, silver *MarketQuote
	for i := range quotes {
		switch quotes[i].ID {
		case "FX:XAUUSD":
			gold = &quotes[i]
		case "FX:XAGUSD":
			silver = &quotes[i]
		}
	}
	if gold == nil || silver == nil {
		return nil
	}
	for _, q := range []*MarketQuote{gold, silver} {
		if q.Price <= 0 || math.IsNaN(q.Price) || math.IsInf(q.Price, 0) ||
			q.QuoteTime == "" || q.SourceURL == "" || q.Kind != "spot" ||
			q.Currency != "USD" || q.Unit != "美元/金衡盎司" {
			return nil
		}
	}
	gt, err1 := core.ParseISO8601(gold.QuoteTime, core.ShanghaiTZ)
	st, err2 := core.ParseISO8601(silver.QuoteTime, core.ShanghaiTZ)
	if err1 != nil || err2 != nil {
		return nil
	}
	if gt.After(at) || st.After(at) || math.Abs(gt.Sub(st).Seconds()) > 60 {
		return nil
	}
	ids := make([]string, 0, len(gold.SourceIDs)+len(silver.SourceIDs))
	ids = append(ids, gold.SourceIDs...)
	ids = append(ids, silver.SourceIDs...)
	return &GoldSilverRatio{
		Value:           roundHalfToEven(gold.Price/silver.Price, 2),
		GoldQuoteTime:   gold.QuoteTime,
		SilverQuoteTime: silver.QuoteTime,
		Stale:           gold.Stale || silver.Stale,
		SourceIDs:       ids,
	}
}

// AttachMetals validates metal quotes, attaches source IDs, computes gold/silver ratio, and lists gaps.
func AttachMetals(quotes []MarketQuote, sources *[]SourceRef, at time.Time) (metals []MarketQuote, ratio *GoldSilverRatio, missing []string) {
	byID := make(map[string]MarketQuote, len(quotes))
	for _, q := range quotes {
		byID[q.ID] = q
	}
	metals = make([]MarketQuote, 0, len(MetalNames))
	missing = make([]string, 0)
	for _, entry := range MetalNames {
		q, ok := byID[entry.ID]
		if !ok {
			missing = append(missing, entry.Name)
			continue
		}
		qt, err := ParseQuoteTime(q)
		status := q.Status
		if status == "" {
			status = "success"
		}
		if err != nil || math.IsNaN(q.Price) || math.IsInf(q.Price, 0) || q.Price <= 0 || qt.After(at) ||
			q.Source == "" || q.SourceURL == "" || q.FetchedAt == "" || q.Currency == "" || q.Unit == "" ||
			status != "success" {
			missing = append(missing, entry.Name)
			continue
		}
		sid := AddSource(sources, entry.ID, q.SourceURL, q.Source, q.QuoteTime, q.FetchedAt)
		q.Name = entry.Name
		q.SourceIDs = []string{sid}
		q.Stale = QuoteStale(q, at, 1)
		metals = append(metals, q)
	}
	ratio = ComputeGoldSilverRatio(metals, at)
	return metals, ratio, missing
}

// SessionLogReturns computes adjacent trading session log returns ln(close[end]) - ln(close[start]).
func SessionLogReturns(sessions []string, closes map[string]float64) map[string]float64 {
	out := make(map[string]float64)
	for i := 0; i+1 < len(sessions); i++ {
		s0, s1 := sessions[i], sessions[i+1]
		c0, ok0 := closes[s0]
		c1, ok1 := closes[s1]
		if ok0 && ok1 && c0 > 0 && c1 > 0 {
			out[s1] = math.Log(c1) - math.Log(c0)
		}
	}
	return out
}

type CorrelationStat struct {
	Coefficient  *float64 `json:"coefficient"`
	SampleCount  int      `json:"sample_count"`
	FirstSession *string  `json:"first_session"`
	LastSession  *string  `json:"last_session"`
}

// PearsonCorrelation matches backend/report_facts.py _correlation().
func PearsonCorrelation(metalRet, equityRet map[string]float64, pairs [][2]string) CorrelationStat {
	xs := make([]float64, 0, len(pairs))
	ys := make([]float64, 0, len(pairs))
	days := make([]string, 0, len(pairs))
	for _, p := range pairs {
		x, okX := metalRet[p[0]]
		y, okY := equityRet[p[1]]
		if okX && okY {
			xs = append(xs, x)
			ys = append(ys, y)
			days = append(days, p[1])
		}
	}
	stat := CorrelationStat{SampleCount: len(xs)}
	if len(days) > 0 {
		first, last := days[0], days[len(days)-1]
		stat.FirstSession = &first
		stat.LastSession = &last
	}
	if len(xs) >= MinMetalSamples {
		if r, ok := pearson(xs, ys); ok {
			v := roundHalfToEven(r, 4)
			stat.Coefficient = &v
		}
	}
	return stat
}

func pearson(x, y []float64) (float64, bool) {
	n := float64(len(x))
	if n < 2 {
		return 0, false
	}
	mx, my := 0.0, 0.0
	for i := range x {
		mx += x[i]
		my += y[i]
	}
	mx /= n
	my /= n
	num, dx2, dy2 := 0.0, 0.0, 0.0
	for i := range x {
		dx := x[i] - mx
		dy := y[i] - my
		num += dx * dy
		dx2 += dx * dx
		dy2 += dy * dy
	}
	den := math.Sqrt(dx2 * dy2)
	if den == 0 || math.IsNaN(den) {
		return 0, false
	}
	return num / den, true
}

// AnnualizedVolatilityPct computes sample stdev * sqrt(252) * 100 rounded to 4 decimals.
func AnnualizedVolatilityPct(samples []float64) *float64 {
	if len(samples) < MinMetalSamples {
		return nil
	}
	mean := sliceMean(samples)
	sq := 0.0
	for _, x := range samples {
		d := x - mean
		sq += d * d
	}
	stdev := math.Sqrt(sq / float64(len(samples)-1))
	v := roundHalfToEven(stdev*math.Sqrt(252.0)*100.0, 4)
	return &v
}

// ParseChineseProfit parses strings like "12.34亿元", "-5,600万", "3.2万亿" into CNY float64.
func ParseChineseProfit(raw string) (float64, bool) {
	s := strings.TrimSpace(strings.TrimSuffix(strings.ReplaceAll(strings.TrimSpace(raw), ",", ""), "元"))
	if s == "" {
		return 0, false
	}
	mult := 1.0
	for _, u := range []struct {
		suffix string
		scale  float64
	}{
		{"万亿", 1e12},
		{"亿", 1e8},
		{"万", 1e4},
	} {
		if strings.HasSuffix(s, u.suffix) {
			s = strings.TrimSuffix(s, u.suffix)
			mult = u.scale
			break
		}
	}
	val, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
		return 0, false
	}
	res := val * mult
	if math.IsNaN(res) || math.IsInf(res, 0) {
		return 0, false
	}
	return res, true
}
