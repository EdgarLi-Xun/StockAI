package engine

import (
	"math"

	"github.com/shopspring/decimal"
)

const CandidateScoreVersion = "candidate-ranking/1"

type IndicatorRow struct {
	TS    string   `json:"ts"`
	MA5   *float64 `json:"ma5"`
	MA10  *float64 `json:"ma10"`
	MA20  *float64 `json:"ma20"`
	MA60  *float64 `json:"ma60"`
	RSI14 *float64 `json:"rsi14"`
	ATR14 *float64 `json:"atr14"`
	DIF   *float64 `json:"dif"`
	DEA   *float64 `json:"dea"`
	MACD  *float64 `json:"macd"`
}

type IndicatorLatest struct {
	IndicatorRow
	Support20    float64  `json:"support20"`
	Resistance20 float64  `json:"resistance20"`
	VolumeRatio  *float64 `json:"volume_ratio"`
	Return20     *float64 `json:"return20"`
	Volatility20 *float64 `json:"volatility20"`
}

type IndicatorSummary struct {
	Series  []IndicatorRow   `json:"series"`
	Latest  *IndicatorLatest `json:"latest"`
	Missing []string         `json:"missing"`
}

func fptr(v float64) *float64 { return &v }

// ComputeIndicators matches backend/analytics.py indicators().
func ComputeIndicators(bars []Bar) IndicatorSummary {
	if len(bars) == 0 {
		return IndicatorSummary{Series: []IndicatorRow{}, Missing: []string{"尚无行情"}}
	}
	n := len(bars)
	closeVals := make([]float64, n)
	for i, b := range bars {
		closeVals[i] = b.Close
	}
	ema12 := closeVals[0]
	ema26 := closeVals[0]
	signal := 0.0
	gains := make([]float64, n)
	losses := make([]float64, n)
	tr := make([]float64, n)
	series := make([]IndicatorRow, n)

	for i, b := range bars {
		c := closeVals[i]
		ema12 = c*2.0/13.0 + ema12*11.0/13.0
		ema26 = c*2.0/27.0 + ema26*25.0/27.0
		dif := ema12 - ema26
		signal = dif*2.0/10.0 + signal*8.0/10.0

		delta := 0.0
		if i > 0 {
			delta = c - closeVals[i-1]
		}
		if delta > 0 {
			gains[i] = delta
		} else {
			losses[i] = -delta
		}
		hl := b.High - b.Low
		if i > 0 {
			hc := math.Abs(b.High - closeVals[i-1])
			lc := math.Abs(b.Low - closeVals[i-1])
			if hc > hl {
				hl = hc
			}
			if lc > hl {
				hl = lc
			}
		}
		tr[i] = hl

		gStart := i - 13
		if gStart < 1 {
			gStart = 1
		}
		sumG, sumL := 0.0, 0.0
		for j := gStart; j <= i; j++ {
			sumG += gains[j]
			sumL += losses[j]
		}
		avgG := sumG / 14.0
		avgL := sumL / 14.0
		rsi := 50.0
		if avgL > 0 {
			rsi = 100.0 - 100.0/(1.0+avgG/avgL)
		} else if avgG > 0 {
			rsi = 100.0
		}

		row := IndicatorRow{TS: b.TS}
		if i >= 4 {
			row.MA5 = fptr(roundHalfToEven(sliceMean(closeVals[i-4:i+1]), 5))
		}
		if i >= 9 {
			row.MA10 = fptr(roundHalfToEven(sliceMean(closeVals[i-9:i+1]), 5))
		}
		if i >= 19 {
			row.MA20 = fptr(roundHalfToEven(sliceMean(closeVals[i-19:i+1]), 5))
		}
		if i >= 59 {
			row.MA60 = fptr(roundHalfToEven(sliceMean(closeVals[i-59:i+1]), 5))
		}
		if i >= 14 {
			row.RSI14 = fptr(roundHalfToEven(rsi, 2))
		}
		if i >= 13 {
			row.ATR14 = fptr(roundHalfToEven(sliceMean(tr[i-13:i+1]), 5))
		}
		if i >= 25 {
			row.DIF = fptr(roundHalfToEven(dif, 5))
		}
		if i >= 33 {
			row.DEA = fptr(roundHalfToEven(signal, 5))
			row.MACD = fptr(roundHalfToEven((dif-signal)*2.0, 5))
		}
		series[i] = row
	}

	latest := &IndicatorLatest{IndicatorRow: series[n-1]}
	start20 := n - 20
	if start20 < 0 {
		start20 = 0
	}
	sup, res := bars[start20].Low, bars[start20].High
	for j := start20 + 1; j < n; j++ {
		if bars[j].Low < sup {
			sup = bars[j].Low
		}
		if bars[j].High > res {
			res = bars[j].High
		}
	}
	latest.Support20 = sup
	latest.Resistance20 = res

	if n > 20 {
		volSum := 0.0
		for j := n - 21; j < n-1; j++ {
			volSum += bars[j].Volume
		}
		if volSum > 0 {
			latest.VolumeRatio = fptr(roundHalfToEven(bars[n-1].Volume/(volSum/20.0), 2))
		}
		latest.Return20 = fptr(roundHalfToEven((closeVals[n-1]/closeVals[n-21]-1.0)*100.0, 2))
	}
	retStart := n - 20
	if retStart < 1 {
		retStart = 1
	}
	if n-retStart >= 20 {
		rets := make([]float64, 0, 20)
		sumR := 0.0
		for j := retStart; j < n; j++ {
			r := closeVals[j]/closeVals[j-1] - 1.0
			rets = append(rets, r)
			sumR += r
		}
		mean := sumR / float64(len(rets))
		sq := 0.0
		for _, x := range rets {
			d := x - mean
			sq += d * d
		}
		vol := math.Sqrt(sq/float64(len(rets)-1)) * math.Sqrt(252.0) * 100.0
		latest.Volatility20 = fptr(roundHalfToEven(vol, 2))
	}

	missing := []string{}
	if n < 60 {
		missing = []string{"至少需要60根K线以完整计算指标"}
	}
	return IndicatorSummary{Series: series, Latest: latest, Missing: missing}
}

func sliceMean(xs []float64) float64 {
	s := 0.0
	for _, x := range xs {
		s += x
	}
	return s / float64(len(xs))
}

// TechnicalScore matches backend/analytics.py score().
func TechnicalScore(bars []Bar, stats *IndicatorLatest) float64 {
	if len(bars) < 60 || stats == nil {
		return 0
	}
	c := bars[len(bars)-1].Close
	total := 0.0
	if stats.MA20 != nil && c > *stats.MA20 {
		total += 20
	}
	if stats.MA5 != nil && stats.MA20 != nil && stats.MA60 != nil && *stats.MA5 > *stats.MA20 && *stats.MA20 > *stats.MA60 {
		total += 20
	}
	if stats.DIF != nil && stats.DEA != nil && *stats.DIF > *stats.DEA {
		total += 15
	}
	if stats.RSI14 != nil && *stats.RSI14 >= 40 && *stats.RSI14 <= 70 {
		total += 15
	}
	if stats.VolumeRatio != nil && *stats.VolumeRatio >= 1 && *stats.VolumeRatio <= 3 {
		total += 15
	}
	if stats.Return20 != nil && *stats.Return20 > 0 {
		total += 15
	}
	return total
}

type RelativeStrength struct {
	InstrumentID       string  `json:"instrument_id"`
	StartDate          string  `json:"start_date"`
	EndDate            string  `json:"end_date"`
	BenchmarkReturnPct float64 `json:"benchmark_return_pct"`
	ExcessPct          float64 `json:"excess_pct"`
}

type ProfitSummary struct {
	Period         string  `json:"period"`
	Profit         float64 `json:"profit"`
	ReportedProfit string  `json:"reported_profit"`
	SourceURL      string  `json:"source_url"`
	Source         string  `json:"source"`
	FetchedAt      string  `json:"fetched_at"`
	SourceID       string  `json:"source_id,omitempty"`
}

type ResearchScoreResult struct {
	Version          string             `json:"version"`
	Total            float64            `json:"total"`
	TechnicalScore   float64            `json:"technical_score"`
	Components       map[string]float64 `json:"components"`
	RelativeStrength *RelativeStrength  `json:"relative_strength"`
	Risk             map[string]any     `json:"risk"`
	RoundTripCostPct float64            `json:"round_trip_cost_pct"`
	FeeAssumption    bool               `json:"fee_assumption"`
	Scenario         map[string]any     `json:"scenario"`
}

// ComputeResearchScore matches backend/analytics.py research_score().
func ComputeResearchScore(technical float64, price float64, quantity int, asset string, budgetRes BudgetResult, ind *IndicatorLatest, rel *RelativeStrength, officialEvidence map[string]string, financials *ProfitSummary, fees Fees) ResearchScoreResult {
	pDec, _ := DecFloat(price)
	sellBreakdown, _, _ := TransactionFees(pDec, quantity, asset, "sell", fees, decimal.NewFromInt(1))
	costPct := (budgetRes.Fees.Total+sellBreakdown.Total)/budgetRes.Gross*100.0 + fees.SlippageBps*2.0/100.0
	support, resistance := ind.Support20, ind.Resistance20
	upside := (resistance/price-1.0)*100.0 - costPct
	downside := (1.0-support/price)*100.0 + costPct
	var ratio *float64
	if downside > 0 {
		r := math.Max(0.0, upside) / downside
		ratio = &r
	}
	finOK := asset == "etf" || (financials != nil && financials.Profit >= 0)
	relScore := 0.0
	if rel != nil {
		relScore = roundHalfToEven(math.Min(10, math.Max(0, 5+rel.ExcessPct)), 2)
	}
	riskScore := 0.0
	if len(officialEvidence) == 3 {
		riskScore += 5
	}
	if finOK {
		riskScore += 5
	}
	ratioVal := 0.0
	if ratio != nil {
		ratioVal = *ratio
	}
	components := map[string]float64{
		"technical":         roundHalfToEven(technical*0.65, 2),
		"relative_strength": relScore,
		"risk":              riskScore,
		"cost":              roundHalfToEven(math.Max(0, 10-2*costPct), 2),
		"reward_risk":       roundHalfToEven(math.Min(5, 2.5*ratioVal), 2),
	}
	total := roundHalfToEven(components["technical"]+components["relative_strength"]+components["risk"]+components["cost"]+components["reward_risk"], 2)

	finStatus := "unavailable"
	if asset == "etf" {
		finStatus = "not_applicable"
	} else if financials != nil && financials.Profit < 0 {
		finStatus = "reported_loss"
	} else if financials != nil {
		finStatus = "available"
	}

	var ratioRounded any
	if ratio != nil {
		ratioRounded = roundHalfToEven(*ratio, 2)
	}
	return ResearchScoreResult{
		Version:          CandidateScoreVersion,
		Total:            total,
		TechnicalScore:   technical,
		Components:       components,
		RelativeStrength: rel,
		Risk: map[string]any{
			"official_evidence": officialEvidence,
			"financials":        financials,
			"financial_status":  finStatus,
		},
		RoundTripCostPct: roundHalfToEven(costPct, 4),
		FeeAssumption:    !fees.Confirmed,
		Scenario: map[string]any{
			"support":          support,
			"resistance":       resistance,
			"net_upside_pct":   roundHalfToEven(upside, 2),
			"net_downside_pct": roundHalfToEven(downside, 2),
			"ratio":            ratioRounded,
		},
	}
}
