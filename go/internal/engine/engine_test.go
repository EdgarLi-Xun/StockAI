package engine

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

type engineGolden struct {
	StrategyVersion string `json:"strategy_version"`
	DefaultFees     Fees   `json:"default_fees"`
	FeeCases        []struct {
		Asset      string       `json:"asset"`
		Side       string       `json:"side"`
		Price      string       `json:"price"`
		Quantity   int          `json:"quantity"`
		Multiplier float64      `json:"multiplier"`
		Result     FeeBreakdown `json:"result"`
	} `json:"fee_cases"`
	BudgetCases []struct {
		Asset    string       `json:"asset"`
		Rules    Rules        `json:"rules"`
		Price    string       `json:"price"`
		Budget   float64      `json:"budget"`
		Quantity *int         `json:"quantity"`
		Result   BudgetResult `json:"result"`
	} `json:"budget_cases"`
	ExecutablePriceCases []struct {
		Raw         string  `json:"raw"`
		Side        string  `json:"side"`
		Tick        string  `json:"tick"`
		SlippageBps float64 `json:"slippage_bps"`
		Expected    string  `json:"expected"`
	} `json:"executable_price_cases"`
	BacktestCases []struct {
		Name     string            `json:"name"`
		Bars     []Bar             `json:"bars"`
		Params   Parameters        `json:"params"`
		Item     Instrument        `json:"item"`
		Fees     Fees              `json:"fees"`
		Budget   float64           `json:"budget"`
		DataHash string            `json:"data_hash"`
		Evaluate EvaluateResult    `json:"evaluate"`
		BuyHold  BuyHoldBenchmarks `json:"buy_hold"`
	} `json:"backtest_cases"`
}

func loadEngineGolden(t *testing.T) engineGolden {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "golden", "engine.json"))
	if err != nil {
		t.Fatalf("read golden engine.json: %v", err)
	}
	var g engineGolden
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatalf("unmarshal golden engine.json: %v", err)
	}
	return g
}

func approxEqual(a, b, tol float64) bool {
	return math.Abs(a-b) <= tol
}

func compareFloatPtr(t *testing.T, label string, got, want *float64) {
	t.Helper()
	if got == nil && want == nil {
		return
	}
	if got == nil || want == nil {
		t.Fatalf("%s nil mismatch: got=%v want=%v", label, got, want)
	}
	if !approxEqual(*got, *want, 1e-9) {
		t.Fatalf("%s mismatch: got=%v want=%v", label, *got, *want)
	}
}

func compareMetrics(t *testing.T, label string, got, want EngineMetrics) {
	t.Helper()
	if !approxEqual(got.InitialCash, want.InitialCash, 1e-9) ||
		!approxEqual(got.FinalEquity, want.FinalEquity, 1e-9) ||
		!approxEqual(got.ReturnPct, want.ReturnPct, 1e-9) ||
		!approxEqual(got.MaxDrawdownPct, want.MaxDrawdownPct, 1e-9) ||
		got.RoundTrips != want.RoundTrips ||
		got.FillCount != want.FillCount ||
		!approxEqual(got.Fees, want.Fees, 1e-9) ||
		got.OpenQuantity != want.OpenQuantity ||
		!approxEqual(got.UnrealizedPnL, want.UnrealizedPnL, 1e-9) {
		t.Fatalf("%s metrics mismatch:\n got: %+v\nwant: %+v", label, got, want)
	}
	compareFloatPtr(t, label+".win_rate_pct", got.WinRatePct, want.WinRatePct)
	compareFloatPtr(t, label+".profit_factor", got.ProfitFactor, want.ProfitFactor)
}

func compareEngineRun(t *testing.T, label string, got, want EngineRun) {
	t.Helper()
	compareMetrics(t, label, got.Metrics, want.Metrics)
	if len(got.Trades) != len(want.Trades) {
		t.Fatalf("%s trades len mismatch: got %d want %d", label, len(got.Trades), len(want.Trades))
	}
	for i := range want.Trades {
		gt, wt := got.Trades[i], want.Trades[i]
		if gt.TS != wt.TS || gt.Side != wt.Side || !approxEqual(gt.Price, wt.Price, 1e-9) ||
			gt.Quantity != wt.Quantity || !approxEqual(gt.Fees, wt.Fees, 1e-9) || !approxEqual(gt.Cash, wt.Cash, 1e-9) {
			t.Fatalf("%s trade[%d] mismatch:\n got: %+v\nwant: %+v", label, i, gt, wt)
		}
		compareFloatPtr(t, label+".trade.pnl", gt.PnL, wt.PnL)
	}
	if len(got.Equity) != len(want.Equity) {
		t.Fatalf("%s equity len mismatch: got %d want %d", label, len(got.Equity), len(want.Equity))
	}
	for i := range want.Equity {
		ge, we := got.Equity[i], want.Equity[i]
		if ge.TS != we.TS || !approxEqual(ge.Equity, we.Equity, 1e-9) || !approxEqual(ge.Cash, we.Cash, 1e-9) ||
			ge.Quantity != we.Quantity || !approxEqual(ge.Drawdown, we.Drawdown, 1e-9) {
			t.Fatalf("%s equity[%d] mismatch:\n got: %+v\nwant: %+v", label, i, ge, we)
		}
	}
	if len(got.Rejected) != len(want.Rejected) {
		t.Fatalf("%s rejected len mismatch: got %d want %d", label, len(got.Rejected), len(want.Rejected))
	}
	for i := range want.Rejected {
		if got.Rejected[i] != want.Rejected[i] {
			t.Fatalf("%s rejected[%d] mismatch: got=%+v want=%+v", label, i, got.Rejected[i], want.Rejected[i])
		}
	}
}

func compareBuyHold(t *testing.T, label string, got, want BuyHoldRun) {
	t.Helper()
	if !approxEqual(got.Metrics.InitialCash, want.Metrics.InitialCash, 1e-9) ||
		!approxEqual(got.Metrics.FinalEquity, want.Metrics.FinalEquity, 1e-9) ||
		!approxEqual(got.Metrics.ReturnPct, want.Metrics.ReturnPct, 1e-9) ||
		!approxEqual(got.Metrics.MaxDrawdownPct, want.Metrics.MaxDrawdownPct, 1e-9) ||
		got.Metrics.FillCount != want.Metrics.FillCount ||
		!approxEqual(got.Metrics.Fees, want.Metrics.Fees, 1e-9) ||
		got.Metrics.OpenQuantity != want.Metrics.OpenQuantity ||
		!approxEqual(got.Metrics.RemainingCash, want.Metrics.RemainingCash, 1e-9) {
		t.Fatalf("%s buy_hold metrics mismatch:\n got: %+v\nwant: %+v", label, got.Metrics, want.Metrics)
	}
	if len(got.Trades) != len(want.Trades) {
		t.Fatalf("%s buy_hold trades len mismatch: got %d want %d", label, len(got.Trades), len(want.Trades))
	}
	if len(got.Equity) != len(want.Equity) {
		t.Fatalf("%s buy_hold equity len mismatch: got %d want %d", label, len(got.Equity), len(want.Equity))
	}
	for i := range want.Equity {
		if got.Equity[i].TS != want.Equity[i].TS ||
			!approxEqual(got.Equity[i].Equity, want.Equity[i].Equity, 1e-9) ||
			!approxEqual(got.Equity[i].Normalized, want.Equity[i].Normalized, 1e-9) {
			t.Fatalf("%s buy_hold equity[%d] mismatch:\n got: %+v\nwant: %+v", label, i, got.Equity[i], want.Equity[i])
		}
	}
}

func TestGoldenFeesBudgetAndExecPrice(t *testing.T) {
	g := loadEngineGolden(t)
	if g.StrategyVersion != StrategyVersion {
		t.Fatalf("strategy version mismatch: got %s want %s", StrategyVersion, g.StrategyVersion)
	}
	for i, tc := range g.FeeCases {
		p, _ := DecString(tc.Price)
		m, _ := DecFloat(tc.Multiplier)
		got, _, err := TransactionFees(p, tc.Quantity, tc.Asset, tc.Side, g.DefaultFees, m)
		if err != nil {
			t.Fatalf("fee case %d error: %v", i, err)
		}
		if got != tc.Result {
			t.Fatalf("fee case %d mismatch:\n got: %+v\nwant: %+v", i, got, tc.Result)
		}
	}

	for i, tc := range g.BudgetCases {
		p, _ := DecString(tc.Price)
		capDec, _ := DecFloat(tc.Budget)
		got, err := BudgetCheck(p, tc.Rules, tc.Asset, g.DefaultFees, capDec, tc.Quantity)
		if err != nil {
			t.Fatalf("budget case %d error: %v", i, err)
		}
		gotJSON, _ := json.Marshal(got)
		wantJSON, _ := json.Marshal(tc.Result)
		if string(gotJSON) != string(wantJSON) {
			t.Fatalf("budget case %d mismatch:\n got: %s\nwant: %s", i, gotJSON, wantJSON)
		}
	}

	for i, tc := range g.ExecutablePriceCases {
		raw, _ := DecString(tc.Raw)
		tick, _ := DecString(tc.Tick)
		got, err := ExecutablePrice(raw, tc.Side, tick, tc.SlippageBps)
		if err != nil {
			t.Fatalf("exec price case %d error: %v", i, err)
		}
		want, _ := DecString(tc.Expected)
		if !got.Equal(want) {
			t.Fatalf("exec price case %d mismatch: got %s want %s", i, got.String(), want.String())
		}
	}
}

func TestGoldenBacktestAndBuyHoldExactMatch(t *testing.T) {
	g := loadEngineGolden(t)
	for _, tc := range g.BacktestCases {
		t.Run(tc.Name, func(t *testing.T) {
			evalGot, bhGot, err := EvaluateWithBuyHold(tc.Bars, tc.Params, tc.Item, tc.Fees, tc.Budget)
			if err != nil {
				t.Fatalf("EvaluateWithBuyHold failed: %v", err)
			}
			compareMetrics(t, "summary", evalGot.Summary, tc.Evaluate.Summary)
			compareEngineRun(t, "full", evalGot.Full, tc.Evaluate.Full)
			compareEngineRun(t, "in_sample", evalGot.InSample.EngineRun, tc.Evaluate.InSample.EngineRun)
			compareEngineRun(t, "out_of_sample", evalGot.OutOfSample.EngineRun, tc.Evaluate.OutOfSample.EngineRun)
			if len(evalGot.CostSensitivity) != len(tc.Evaluate.CostSensitivity) {
				t.Fatalf("cost sensitivity len mismatch")
			}
			for i := range tc.Evaluate.CostSensitivity {
				compareMetrics(t, "cost_sensitivity", evalGot.CostSensitivity[i].Metrics, tc.Evaluate.CostSensitivity[i].Metrics)
			}
			if evalGot.Validated != tc.Evaluate.Validated || evalGot.BarsCount != tc.Evaluate.BarsCount || evalGot.DataRange != tc.Evaluate.DataRange {
				t.Fatalf("meta mismatch: got validated=%v bars=%d range=%v", evalGot.Validated, evalGot.BarsCount, evalGot.DataRange)
			}
			compareBuyHold(t, "buy_hold.full", bhGot.Full, tc.BuyHold.Full)
			compareBuyHold(t, "buy_hold.in_sample", bhGot.InSample, tc.BuyHold.InSample)
			compareBuyHold(t, "buy_hold.out_of_sample", bhGot.OutOfSample, tc.BuyHold.OutOfSample)
		})
	}
}

func makeBenchBars(n int) []Bar {
	bars := make([]Bar, 0, n)
	day := time.Date(2005, 1, 3, 15, 0, 0, 0, time.FixedZone("Asia/Shanghai", 8*3600))
	price := 5.0
	for len(bars) < n {
		if day.Weekday() == time.Saturday || day.Weekday() == time.Sunday {
			day = day.AddDate(0, 0, 1)
			continue
		}
		phase := len(bars) % 30
		delta := 0.05
		if phase >= 10 && phase < 18 {
			delta = -0.07
		} else if phase >= 24 {
			delta = -0.04
		}
		o := math.Round(math.Max(1.5, price)*100) / 100
		c := math.Round(math.Max(1.5, o+delta)*100) / 100
		h := math.Round((math.Max(o, c)+0.05)*100) / 100
		l := math.Round(math.Max(1.0, math.Min(o, c)-0.05)*100) / 100
		ref := o
		if len(bars) > 0 {
			ref = bars[len(bars)-1].Close
		}
		up := math.Round(ref*1.1*100) / 100
		lo := math.Round(ref*0.9*100) / 100
		bars = append(bars, Bar{
			TS:         day.Format(time.RFC3339),
			Open:       o,
			High:       h,
			Low:        l,
			Close:      c,
			Volume:     100000,
			Adjustment: "none",
			Source:     "bench",
			SourceURL:  "https://www.sse.com.cn/",
			FetchedAt:  "2026-01-01T00:00:00+08:00",
			Quality:    "valid",
			Metadata: BarMetadata{
				HistoricalStatusVerified:  true,
				CorporateActionsVerified:  true,
				StatusSourceURL:           "https://www.sse.com.cn/",
				CorporateActionsSourceURL: "https://www.cninfo.com.cn/",
				TradingStatus:             "active",
				RiskFlag:                  "clear",
				UpperLimit:                &up,
				LowerLimit:                &lo,
				ReferencePrice:            &ref,
			},
		})
		price = c
		day = day.AddDate(0, 0, 1)
	}
	return bars
}

func BenchmarkEvaluateWithBuyHold5000Bars(b *testing.B) {
	bars := makeBenchBars(5000)
	item := Instrument{
		ID:         "SH:600000",
		Symbol:     "600000",
		Market:     "SH",
		Name:       "基准测试",
		AssetClass: "stock",
		Rules: Rules{
			LotSize:        100,
			QuantityStep:   100,
			PriceTick:      "0.01",
			SettlementDays: 1,
			LimitPct:       0.1,
			Verified:       true,
			SourceURL:      "https://www.sse.com.cn/",
		},
	}
	params := Parameters{
		InstrumentID: "SH:600000",
		InitialCash:  10000,
		Fast:         5,
		Slow:         20,
		TrainRatio:   0.7,
		StopLossPct:  0.05,
		Strict:       true,
	}
	fees := DefaultFees()
	_ = decimal.Zero
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := EvaluateWithBuyHold(bars, params, item, fees, 1000); err != nil {
			b.Fatal(err)
		}
	}
}
