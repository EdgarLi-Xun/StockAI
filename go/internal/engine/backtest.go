package engine

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/shopspring/decimal"
)

// BarMetadata captures per-bar evidence, trading status, limits, and corporate actions.
type BarMetadata struct {
	VolumeUnit                string   `json:"volume_unit,omitempty"`
	PriceUnit                 string   `json:"price_unit,omitempty"`
	HistoricalStatusVerified  bool     `json:"historical_status_verified,omitempty"`
	CorporateActionsVerified  bool     `json:"corporate_actions_verified,omitempty"`
	StatusSourceURL           string   `json:"status_source_url,omitempty"`
	CorporateActionsSourceURL string   `json:"corporate_actions_source_url,omitempty"`
	TradingStatus             string   `json:"trading_status,omitempty"`
	RiskFlag                  string   `json:"risk_flag,omitempty"`
	UpperLimit                *float64 `json:"upper_limit,omitempty"`
	LowerLimit                *float64 `json:"lower_limit,omitempty"`
	ReferencePrice            *float64 `json:"reference_price,omitempty"`
	SplitRatio                *float64 `json:"split_ratio,omitempty"`
	CashDividend              *float64 `json:"cash_dividend,omitempty"`
}

// Bar matches the OHLCV bar record structure stored in SQLite and snapshots.
type Bar struct {
	TS         string      `json:"ts"`
	Open       float64     `json:"open"`
	High       float64     `json:"high"`
	Low        float64     `json:"low"`
	Close      float64     `json:"close"`
	Volume     float64     `json:"volume"`
	Amount     *float64    `json:"amount,omitempty"`
	Adjustment string      `json:"adjustment"`
	Source     string      `json:"source"`
	SourceURL  string      `json:"source_url"`
	FetchedAt  string      `json:"fetched_at"`
	Quality    string      `json:"quality"`
	Metadata   BarMetadata `json:"metadata"`
}

// Instrument carries minimal identity and product rules for backtesting.
type Instrument struct {
	ID         string `json:"id"`
	Symbol     string `json:"symbol"`
	Market     string `json:"market"`
	Name       string `json:"name"`
	AssetClass string `json:"asset_class"`
	Rules      Rules  `json:"rules"`
}

// Parameters matches backend/backtest.py Parameters.
type Parameters struct {
	InstrumentID string  `json:"instrument_id"`
	InitialCash  float64 `json:"initial_cash"`
	Fast         int     `json:"fast"`
	Slow         int     `json:"slow"`
	TrainRatio   float64 `json:"train_ratio"`
	StopLossPct  float64 `json:"stop_loss_pct"`
	StartDate    *string `json:"start_date"`
	EndDate      *string `json:"end_date"`
	Strict       bool    `json:"strict"`
}

// Validate checks Parameters constraints identically to Pydantic Parameters.
func (p Parameters) Validate() error {
	if p.InitialCash <= 0 || p.InitialCash > 100000000 || math.IsNaN(p.InitialCash) {
		return errors.New("初始资金范围无效")
	}
	if p.Fast < 2 || p.Fast > 100 || p.Slow < 3 || p.Slow > 250 {
		return errors.New("均线周期范围无效")
	}
	if p.Fast >= p.Slow {
		return errors.New("短均线必须小于长均线")
	}
	if p.TrainRatio < 0.5 || p.TrainRatio > 0.9 || math.IsNaN(p.TrainRatio) {
		return errors.New("训练区间比例无效")
	}
	if p.StopLossPct <= 0 || p.StopLossPct > 0.5 || math.IsNaN(p.StopLossPct) {
		return errors.New("止损比例无效")
	}
	if p.StartDate != nil && *p.StartDate != "" {
		if _, err := time.Parse("2006-01-02", *p.StartDate); err != nil {
			return errors.New("开始日期格式无效")
		}
	}
	if p.EndDate != nil && *p.EndDate != "" {
		if _, err := time.Parse("2006-01-02", *p.EndDate); err != nil {
			return errors.New("结束日期格式无效")
		}
	}
	if p.StartDate != nil && p.EndDate != nil && *p.StartDate != "" && *p.EndDate != "" && *p.StartDate > *p.EndDate {
		return errors.New("开始日期不能晚于结束日期")
	}
	return nil
}

type TradeRecord struct {
	TS       string   `json:"ts"`
	Side     string   `json:"side"`
	Price    float64  `json:"price"`
	Quantity int      `json:"quantity"`
	Fees     float64  `json:"fees"`
	PnL      *float64 `json:"pnl,omitempty"`
	Cash     float64  `json:"cash"`
	SignalTS *string  `json:"signal_ts"`
}

type EquityPoint struct {
	TS       string  `json:"ts"`
	Equity   float64 `json:"equity"`
	Cash     float64 `json:"cash"`
	Quantity int     `json:"quantity"`
	Drawdown float64 `json:"drawdown"`
}

type RejectedSignal struct {
	TS     string `json:"ts"`
	Side   string `json:"side,omitempty"`
	Reason string `json:"reason"`
}

type EngineMetrics struct {
	InitialCash    float64  `json:"initial_cash"`
	FinalEquity    float64  `json:"final_equity"`
	ReturnPct      float64  `json:"return_pct"`
	MaxDrawdownPct float64  `json:"max_drawdown_pct"`
	RoundTrips     int      `json:"round_trips"`
	FillCount      int      `json:"fill_count"`
	WinRatePct     *float64 `json:"win_rate_pct"`
	ProfitFactor   *float64 `json:"profit_factor"`
	Fees           float64  `json:"fees"`
	OpenQuantity   int      `json:"open_quantity"`
	UnrealizedPnL  float64  `json:"unrealized_pnl"`
}

type EngineRun struct {
	Metrics   EngineMetrics    `json:"metrics"`
	Trades    []TradeRecord    `json:"trades"`
	Equity    []EquityPoint    `json:"equity"`
	Rejected  []RejectedSignal `json:"rejected"`
	Execution string           `json:"execution"`
}

type SubperiodRun struct {
	Range [2]string `json:"range"`
	EngineRun
}

type CostSensitivityItem struct {
	FeeMultiplier float64       `json:"fee_multiplier"`
	Metrics       EngineMetrics `json:"metrics"`
}

type EvaluateResult struct {
	Summary         EngineMetrics         `json:"summary"`
	Full            EngineRun             `json:"full"`
	InSample        SubperiodRun          `json:"in_sample"`
	OutOfSample     SubperiodRun          `json:"out_of_sample"`
	CostSensitivity []CostSensitivityItem `json:"cost_sensitivity"`
	Warnings        []string              `json:"warnings"`
	Validated       bool                  `json:"validated"`
	DataRange       [2]string             `json:"data_range"`
	BarsCount       int                   `json:"bars_count"`
}

type BuyHoldMetrics struct {
	InitialCash    float64 `json:"initial_cash"`
	FinalEquity    float64 `json:"final_equity"`
	ReturnPct      float64 `json:"return_pct"`
	MaxDrawdownPct float64 `json:"max_drawdown_pct"`
	FillCount      int     `json:"fill_count"`
	Fees           float64 `json:"fees"`
	OpenQuantity   int     `json:"open_quantity"`
	RemainingCash  float64 `json:"remaining_cash"`
}

type BuyHoldFill struct {
	TS            string  `json:"ts"`
	Side          string  `json:"side"`
	Price         float64 `json:"price"`
	Quantity      int     `json:"quantity"`
	Fees          float64 `json:"fees"`
	RemainingCash float64 `json:"remaining_cash"`
}

type BuyHoldPoint struct {
	TS         string  `json:"ts"`
	Equity     float64 `json:"equity"`
	Normalized float64 `json:"normalized"`
}

type BuyHoldRun struct {
	Metrics   BuyHoldMetrics   `json:"metrics"`
	Trades    []BuyHoldFill    `json:"trades"`
	Equity    []BuyHoldPoint   `json:"equity"`
	Rejected  []RejectedSignal `json:"rejected"`
	Execution string           `json:"execution"`
	Version   string           `json:"version"`
}

type BuyHoldBenchmarks struct {
	Full        BuyHoldRun `json:"full"`
	InSample    BuyHoldRun `json:"in_sample"`
	OutOfSample BuyHoldRun `json:"out_of_sample"`
}

// ExecutablePrice applies directional slippage and rounds adversely to the tick size
// (ROUND_CEILING for buy, ROUND_FLOOR for sell), matching backend/backtest.py executable_price().
func ExecutablePrice(raw decimal.Decimal, side string, tick decimal.Decimal, slippageBps float64) (decimal.Decimal, error) {
	bps, err := DecFloat(slippageBps)
	if err != nil {
		return decimal.Zero, err
	}
	tenK := decimal.NewFromInt(10000)
	one := decimal.NewFromInt(1)
	var factor decimal.Decimal
	if side == "buy" {
		factor = one.Add(bps.Div(tenK))
	} else {
		factor = one.Sub(bps.Div(tenK))
	}
	val := raw.Mul(factor)
	scaled := val.Div(tick)
	if side == "buy" {
		return scaled.Ceil().Mul(tick), nil
	}
	return scaled.Floor().Mul(tick), nil
}

var pow10Table = [...]float64{1, 10, 100, 1000, 10000, 100000, 1000000}

func roundHalfToEven(v float64, places int32) float64 {
	// Fast path avoids decimal.NewFromFloat allocations when v*10^places is unambiguously away from a .5 tie.
	if places >= 0 && int(places) < len(pow10Table) && !math.IsNaN(v) && !math.IsInf(v, 0) {
		scale := pow10Table[places]
		scaled := v * scale
		if math.Abs(scaled) < 1e12 {
			frac := math.Abs(scaled - math.Trunc(scaled))
			if math.Abs(frac-0.5) > 1e-6 {
				return math.RoundToEven(scaled) / scale
			}
		}
	}
	// Exact Python round(float, n) fallback for tie edge cases.
	d := decimal.NewFromFloat(v)
	return decToFloat(d.RoundBank(places))
}

// roundMoneyFastCents computes Money(cash + shares*close) in exact int64 cents when unambiguous,
// falling back to Decimal ROUND_HALF_UP near half-cent boundaries or extreme values.
func roundMoneyFastCents(cashCents int64, shares int, closePrice float64) (int64, bool) {
	if shares == 0 {
		return cashCents, true
	}
	if math.IsNaN(closePrice) || math.IsInf(closePrice, 0) || math.Abs(closePrice) > 1e7 || shares > 1e8 || shares < -1e8 {
		return 0, false
	}
	prod := float64(shares) * closePrice * 100.0
	if math.Abs(prod) > 1e14 {
		return 0, false
	}
	frac := math.Abs(prod - math.Trunc(prod))
	if math.Abs(frac-0.5) < 1e-5 {
		return 0, false
	}
	var add int64
	if prod >= 0 {
		add = int64(math.Floor(prod + 0.5))
	} else {
		add = -int64(math.Floor(-prod + 0.5))
	}
	return cashCents + add, true
}

func decToCentsExact(d decimal.Decimal) (int64, bool) {
	scaled := d.Shift(2)
	if !scaled.IsInteger() {
		return 0, false
	}
	v := scaled.IntPart()
	// Verify no int64 overflow via round-trip string/big check: safe if |v| < 9e15.
	if v > 9e15 || v < -9e15 {
		return 0, false
	}
	return v, true
}

func centsToFloat(c int64) float64 {
	return float64(c) / 100.0
}

func centsToDec(c int64) decimal.Decimal {
	return decimal.New(c, -2)
}

func limitBounds(meta BarMetadata, prev decimal.Decimal, rules Rules, tick decimal.Decimal) (decimal.Decimal, decimal.Decimal, error) {
	one := decimal.NewFromInt(1)
	limitPct, err := DecFloat(rules.LimitPct)
	if err != nil {
		return decimal.Zero, decimal.Zero, err
	}
	var upper, lower decimal.Decimal
	if meta.UpperLimit != nil {
		upper, err = DecFloat(*meta.UpperLimit)
		if err != nil {
			return decimal.Zero, decimal.Zero, err
		}
	} else {
		upper = prev.Mul(one.Add(limitPct)).Div(tick).Round(0).Mul(tick)
	}
	if meta.LowerLimit != nil {
		lower, err = DecFloat(*meta.LowerLimit)
		if err != nil {
			return decimal.Zero, decimal.Zero, err
		}
	} else {
		lower = prev.Mul(one.Sub(limitPct)).Div(tick).Round(0).Mul(tick)
	}
	return upper, lower, nil
}

// RunEngine executes one deterministic MA-cross next-open simulation pass.
// Uses O(1) sliding window sums for fast/slow moving averages (recomputed cleanly on corporate actions).
func RunEngine(bars []Bar, params Parameters, item Instrument, fees Fees, budgetLimit float64, feeMultiplier float64, startIndex int) (EngineRun, error) {
	rules := item.Rules
	tick, err := DecString(rules.PriceTick)
	if err != nil {
		return EngineRun{}, err
	}
	initCashDec, err := DecFloat(params.InitialCash)
	if err != nil {
		return EngineRun{}, err
	}
	cash := Money(initCashDec)
	shares := 0
	basis := decimal.Zero
	entryDay := ""
	entryPrice := decimal.Zero
	cycleIncome := decimal.Zero
	pending := ""

	history := make([]float64, 0, len(bars))
	fastSum := 0.0
	slowSum := 0.0

	trades := make([]TradeRecord, 0)
	equity := make([]EquityPoint, 0, max(0, len(bars)-startIndex))
	rejected := make([]RejectedSignal, 0)
	completed := make([]float64, 0)

	peak := cash
	peakCents, hasCents := decToCentsExact(cash)
	cashCents := peakCents
	maxDD := 0.0
	totalFees := decimal.Zero

	one := decimal.NewFromInt(1)
	multDec, err := DecFloat(feeMultiplier)
	if err != nil {
		return EngineRun{}, err
	}
	stopLossFactor, err := DecFloat(params.StopLossPct)
	if err != nil {
		return EngineRun{}, err
	}
	stopLossMult := one.Sub(stopLossFactor)
	stopLossThresh := 0.0

	budgetCap := budgetLimit
	if budgetCap > 1000 {
		budgetCap = 1000
	}
	budgetCapDec, err := DecFloat(budgetCap)
	if err != nil {
		return EngineRun{}, err
	}
	hardThousand := decimal.NewFromInt(1000)

	syncCents := func() {
		cashCents, hasCents = decToCentsExact(cash)
		if hasCents {
			if pc, ok := decToCentsExact(peak); ok {
				peakCents = pc
			} else {
				hasCents = false
			}
		}
	}

	pushHistory := func(val float64) {
		n := len(history)
		history = append(history, val)
		fastSum += val
		if n >= params.Fast {
			fastSum -= history[n-params.Fast]
		}
		slowSum += val
		if n >= params.Slow {
			slowSum -= history[n-params.Slow]
		}
	}

	recomputeWindowSums := func() {
		fastSum = 0
		slowSum = 0
		n := len(history)
		for j := max(0, n-params.Fast); j < n; j++ {
			fastSum += history[j]
		}
		for j := max(0, n-params.Slow); j < n; j++ {
			slowSum += history[j]
		}
	}

	for i, b := range bars {
		day := b.TS
		if len(day) >= 10 {
			day = day[:10]
		}
		meta := b.Metadata

		split := one
		if meta.SplitRatio != nil {
			split, err = DecFloat(*meta.SplitRatio)
			if err != nil {
				return EngineRun{}, err
			}
		}
		dividend := decimal.Zero
		if meta.CashDividend != nil {
			dividend, err = DecFloat(*meta.CashDividend)
			if err != nil {
				return EngineRun{}, err
			}
		}
		if !split.IsPositive() || dividend.IsNegative() {
			return EngineRun{}, errors.New("公司行动数据不合法")
		}
		if !split.Equal(one) || !dividend.IsZero() {
			if shares > 0 {
				newSharesDec := decimal.NewFromInt(int64(shares)).Mul(split)
				if !newSharesDec.Mod(one).IsZero() {
					return EngineRun{}, errors.New("涉及碎股的公司行动需要专项处理，停止回测")
				}
				divCash := decimal.NewFromInt(int64(shares)).Mul(dividend)
				cash = Money(cash.Add(divCash))
				cycleIncome = cycleIncome.Add(Money(divCash))
				shares = int(newSharesDec.IntPart())
				entryPrice = entryPrice.Sub(dividend).Div(split)
				stopLossThresh = decToFloat(entryPrice.Mul(stopLossMult))
				syncCents()
			}
			for j, x := range history {
				xd, err := DecFloat(x)
				if err != nil {
					return EngineRun{}, err
				}
				adj := decToFloat(xd.Sub(dividend).Div(split))
				if adj <= 0 {
					return EngineRun{}, errors.New("公司行动导致非正调整价格")
				}
				history[j] = adj
			}
			recomputeWindowSums()
		}

		if i < startIndex {
			pushHistory(b.Close)
			continue
		}

		if pending != "" {
			quality := b.Quality
			if quality == "" {
				quality = "valid"
			}
			status := meta.TradingStatus
			if status == "" {
				status = "active"
			}
			riskFlag := meta.RiskFlag
			if riskFlag == "" {
				riskFlag = "clear"
			}
			tradable := b.Volume > 0 && quality == "valid" && status == "active" && riskFlag == "clear"
			if tradable {
				var previous decimal.Decimal
				if meta.ReferencePrice != nil {
					previous, err = DecFloat(*meta.ReferencePrice)
				} else if len(history) > 0 {
					previous, err = DecFloat(history[len(history)-1])
				} else {
					previous, err = DecFloat(b.Open)
				}
				if err != nil {
					return EngineRun{}, err
				}
				upper, lower, err := limitBounds(meta, previous, rules, tick)
				if err != nil {
					return EngineRun{}, err
				}
				openDec, err := DecFloat(b.Open)
				if err != nil {
					return EngineRun{}, err
				}
				lowDec, err := DecFloat(b.Low)
				if err != nil {
					return EngineRun{}, err
				}
				highDec, err := DecFloat(b.High)
				if err != nil {
					return EngineRun{}, err
				}
				side := pending
				settled := rules.SettlementDays == 0 || day > entryDay
				blocked := (side == "buy" && !openDec.LessThan(upper)) || (side == "sell" && !openDec.GreaterThan(lower))
				if side == "sell" && !settled {
					blocked = true
				}
				if !blocked {
					price, err := ExecutablePrice(openDec, side, tick, fees.SlippageBps)
					if err != nil {
						return EngineRun{}, err
					}
					if price.LessThan(lowDec) || price.GreaterThan(highDec) || price.GreaterThan(upper) || price.LessThan(lower) {
						rejected = append(rejected, RejectedSignal{TS: b.TS, Side: side, Reason: "滑点后价格超出OHLC或涨跌停范围"})
						pending = ""
					} else if side == "buy" && shares == 0 {
						est, err := BudgetCheck(price, rules, item.AssetClass, fees, budgetCapDec, nil)
						if err != nil {
							return EngineRun{}, err
						}
						q := est.MaxQuantity
						maxSpend := cash
						if budgetCapDec.LessThan(maxSpend) {
							maxSpend = budgetCapDec
						}
						if hardThousand.LessThan(maxSpend) {
							maxSpend = hardThousand
						}
						for q >= rules.LotSize {
							_, feeT, err := TransactionFees(price, q, item.AssetClass, "buy", fees, multDec)
							if err != nil {
								return EngineRun{}, err
							}
							if !Money(price.Mul(decimal.NewFromInt(int64(q))).Add(feeT)).GreaterThan(maxSpend) {
								break
							}
							q -= rules.QuantityStep
						}
						if q >= rules.LotSize {
							_, f, err := TransactionFees(price, q, item.AssetClass, "buy", fees, multDec)
							if err != nil {
								return EngineRun{}, err
							}
							basis = Money(price.Mul(decimal.NewFromInt(int64(q))).Add(f))
							cash = Money(cash.Sub(basis))
							shares = q
							entryDay = day
							entryPrice = price
							stopLossThresh = decToFloat(entryPrice.Mul(stopLossMult))
							cycleIncome = decimal.Zero
							totalFees = totalFees.Add(f)
							syncCents()
							var sigTS *string
							if i > 0 {
								s := bars[i-1].TS
								sigTS = &s
							}
							trades = append(trades, TradeRecord{
								TS:       b.TS,
								Side:     "buy",
								Price:    decToFloat(price),
								Quantity: q,
								Fees:     decToFloat(f),
								Cash:     decToFloat(cash),
								SignalTS: sigTS,
							})
						} else {
							rejected = append(rejected, RejectedSignal{TS: b.TS, Side: side, Reason: "含费预算或现金不足"})
						}
						pending = ""
					} else if side == "sell" && shares > 0 {
						_, f, err := TransactionFees(price, shares, item.AssetClass, "sell", fees, multDec)
						if err != nil {
							return EngineRun{}, err
						}
						proceeds := Money(price.Mul(decimal.NewFromInt(int64(shares))).Sub(f))
						pnl := Money(proceeds.Add(cycleIncome).Sub(basis))
						cash = Money(cash.Add(proceeds))
						totalFees = totalFees.Add(f)
						syncCents()
						pnlF := decToFloat(pnl)
						var sigTS *string
						if i > 0 {
							s := bars[i-1].TS
							sigTS = &s
						}
						trades = append(trades, TradeRecord{
							TS:       b.TS,
							Side:     "sell",
							Price:    decToFloat(price),
							Quantity: shares,
							Fees:     decToFloat(f),
							PnL:      &pnlF,
							Cash:     decToFloat(cash),
							SignalTS: sigTS,
						})
						completed = append(completed, pnlF)
						shares = 0
						basis = decimal.Zero
						cycleIncome = decimal.Zero
						pending = ""
					}
				} else {
					rejected = append(rejected, RejectedSignal{TS: b.TS, Side: side, Reason: "涨跌停或T+1阻止成交"})
					if side == "buy" {
						pending = ""
					}
				}
			}
		}

		pushHistory(b.Close)

		var valF, cashF, dd float64
		usedFast := false
		if hasCents {
			if valCents, ok := roundMoneyFastCents(cashCents, shares, b.Close); ok {
				if valCents > peakCents {
					peakCents = valCents
					peak = centsToDec(peakCents)
				}
				if peakCents != 0 {
					dd = float64(peakCents-valCents) / float64(peakCents)
				}
				valF = centsToFloat(valCents)
				cashF = centsToFloat(cashCents)
				usedFast = true
			}
		}
		if !usedFast {
			closeDec, err := DecFloat(b.Close)
			if err != nil {
				return EngineRun{}, err
			}
			val := Money(cash.Add(closeDec.Mul(decimal.NewFromInt(int64(shares)))))
			if val.GreaterThan(peak) {
				peak = val
				if pc, ok := decToCentsExact(peak); ok {
					peakCents = pc
				}
			}
			if !peak.IsZero() {
				dd = decToFloat(peak.Sub(val).Div(peak))
			}
			valF = decToFloat(val)
			cashF = decToFloat(cash)
		}
		if dd > maxDD {
			maxDD = dd
		}
		equity = append(equity, EquityPoint{
			TS:       b.TS,
			Equity:   valF,
			Cash:     cashF,
			Quantity: shares,
			Drawdown: roundHalfToEven(dd*100, 4),
		})

		if len(history) >= params.Slow {
			fast := fastSum / float64(params.Fast)
			slow := slowSum / float64(params.Slow)
			if shares > 0 {
				if fast < slow {
					pending = "sell"
				} else {
					if b.Close <= stopLossThresh*(1.0-1e-9) {
						pending = "sell"
					} else if b.Close <= stopLossThresh*(1.0+1e-9) {
						closeDec, err := DecFloat(b.Close)
						if err != nil {
							return EngineRun{}, err
						}
						if !closeDec.GreaterThan(entryPrice.Mul(stopLossMult)) {
							pending = "sell"
						}
					}
				}
			} else if fast > slow {
				pending = "buy"
			}
		}
	}

	last := decToFloat(cash)
	if len(equity) > 0 {
		last = equity[len(equity)-1].Equity
	}
	wins := 0
	profit := 0.0
	loss := 0.0
	for _, x := range completed {
		if x > 0 {
			wins++
			profit += x
		} else if x < 0 {
			loss += -x
		}
	}
	var winRate *float64
	if len(completed) > 0 {
		wr := roundHalfToEven(float64(wins)/float64(len(completed))*100, 2)
		winRate = &wr
	}
	var profitFactor *float64
	if loss > 0 {
		pf := roundHalfToEven(profit/loss, 4)
		profitFactor = &pf
	}
	unrealized := 0.0
	if len(bars) > 0 {
		lastClose, err := DecFloat(bars[len(bars)-1].Close)
		if err != nil {
			return EngineRun{}, err
		}
		unrealized = decToFloat(Money(lastClose.Mul(decimal.NewFromInt(int64(shares))).Sub(basis)))
	}

	return EngineRun{
		Metrics: EngineMetrics{
			InitialCash:    params.InitialCash,
			FinalEquity:    last,
			ReturnPct:      roundHalfToEven((last/params.InitialCash-1)*100, 4),
			MaxDrawdownPct: roundHalfToEven(maxDD*100, 4),
			RoundTrips:     len(completed),
			FillCount:      len(trades),
			WinRatePct:     winRate,
			ProfitFactor:   profitFactor,
			Fees:           decToFloat(totalFees),
			OpenQuantity:   shares,
			UnrealizedPnL:  unrealized,
		},
		Trades:    trades,
		Equity:    equity,
		Rejected:  rejected,
		Execution: "收盘生成信号，下一根开盘撮合；止损按收盘触发并在下一根开盘执行，非盘中止损保证",
	}, nil
}

// BuyHold matches backend/cloud/experiments.py buy_hold().
func BuyHold(bars []Bar, params Parameters, item Instrument, fees Fees, budgetLimit float64, startIndex int) (BuyHoldRun, error) {
	rules := item.Rules
	tick, err := DecString(rules.PriceTick)
	if err != nil {
		return BuyHoldRun{}, err
	}
	initCashDec, err := DecFloat(params.InitialCash)
	if err != nil {
		return BuyHoldRun{}, err
	}
	cash := Money(initCashDec)
	quantity := 0
	paid := decimal.Zero
	fills := make([]BuyHoldFill, 0)
	curve := make([]BuyHoldPoint, 0, max(0, len(bars)-startIndex))
	rejected := make([]RejectedSignal, 0)
	peak := cash
	peakCents, hasCents := decToCentsExact(cash)
	cashCents := peakCents
	initCashCents, hasInitCents := decToCentsExact(initCashDec)
	maxDD := decimal.Zero
	maxDDFloat := 0.0
	usedFastDD := hasCents && hasInitCents && initCashCents > 0

	one := decimal.NewFromInt(1)
	hundred := decimal.NewFromInt(100)
	budgetCap := budgetLimit
	if budgetCap > 1000 {
		budgetCap = 1000
	}
	budgetCapDec, err := DecFloat(budgetCap)
	if err != nil {
		return BuyHoldRun{}, err
	}

	syncBHCents := func() {
		cashCents, hasCents = decToCentsExact(cash)
		if hasCents {
			if pc, ok := decToCentsExact(peak); ok {
				peakCents = pc
			} else {
				hasCents = false
			}
		}
		usedFastDD = usedFastDD && hasCents
	}

	for i, b := range bars {
		if i < startIndex {
			continue
		}
		meta := b.Metadata
		if quantity > 0 {
			split := one
			if meta.SplitRatio != nil {
				split, err = DecFloat(*meta.SplitRatio)
				if err != nil {
					return BuyHoldRun{}, err
				}
			}
			dividend := decimal.Zero
			if meta.CashDividend != nil {
				dividend, err = DecFloat(*meta.CashDividend)
				if err != nil {
					return BuyHoldRun{}, err
				}
			}
			newQ := decimal.NewFromInt(int64(quantity)).Mul(split)
			if !split.IsPositive() || dividend.IsNegative() || !newQ.Mod(one).IsZero() {
				return BuyHoldRun{}, errors.New("基准公司行动无法可靠处理")
			}
			cash = Money(cash.Add(decimal.NewFromInt(int64(quantity)).Mul(dividend)))
			quantity = int(newQ.IntPart())
			syncBHCents()
		}
		if quantity == 0 {
			var previous decimal.Decimal
			if meta.ReferencePrice != nil {
				previous, err = DecFloat(*meta.ReferencePrice)
			} else if i > 0 {
				previous, err = DecFloat(bars[i-1].Close)
			} else {
				previous, err = DecFloat(b.Open)
			}
			if err != nil {
				return BuyHoldRun{}, err
			}
			upper, lower, err := limitBounds(meta, previous, rules, tick)
			if err != nil {
				return BuyHoldRun{}, err
			}
			openDec, err := DecFloat(b.Open)
			if err != nil {
				return BuyHoldRun{}, err
			}
			lowDec, err := DecFloat(b.Low)
			if err != nil {
				return BuyHoldRun{}, err
			}
			highDec, err := DecFloat(b.High)
			if err != nil {
				return BuyHoldRun{}, err
			}
			price, err := ExecutablePrice(openDec, "buy", tick, fees.SlippageBps)
			if err != nil {
				return BuyHoldRun{}, err
			}
			status := meta.TradingStatus
			if status == "" {
				status = "active"
			}
			riskFlag := meta.RiskFlag
			if riskFlag == "" {
				riskFlag = "clear"
			}
			valid := b.Volume > 0 && b.Quality == "valid" && status == "active" && riskFlag == "clear" &&
				openDec.LessThan(upper) && !price.LessThan(lower) && !price.GreaterThan(upper) &&
				!price.LessThan(lowDec) && !price.GreaterThan(highDec)
			if valid {
				est, err := BudgetCheck(price, rules, item.AssetClass, fees, budgetCapDec, nil)
				if err != nil {
					return BuyHoldRun{}, err
				}
				q := est.MaxQuantity
				for q >= rules.LotSize {
					_, feeT, err := TransactionFees(price, q, item.AssetClass, "buy", fees, one)
					if err != nil {
						return BuyHoldRun{}, err
					}
					if !price.Mul(decimal.NewFromInt(int64(q))).Add(feeT).GreaterThan(cash) {
						break
					}
					q -= rules.QuantityStep
				}
				if q >= rules.LotSize {
					_, feeT, err := TransactionFees(price, q, item.AssetClass, "buy", fees, one)
					if err != nil {
						return BuyHoldRun{}, err
					}
					paid = feeT
					cash = Money(cash.Sub(price.Mul(decimal.NewFromInt(int64(q)))).Sub(paid))
					quantity = q
					syncBHCents()
					fills = append(fills, BuyHoldFill{
						TS:            b.TS,
						Side:          "buy",
						Price:         decToFloat(price),
						Quantity:      q,
						Fees:          decToFloat(paid),
						RemainingCash: decToFloat(cash),
					})
				} else {
					rejected = append(rejected, RejectedSignal{TS: b.TS, Reason: "预算、最小申报数量或费用后现金不足"})
				}
			} else {
				rejected = append(rejected, RejectedSignal{TS: b.TS, Reason: "停牌、交易状态、成交量、限价或滑点阻断"})
			}
		}

		if usedFastDD {
			if eqCents, ok := roundMoneyFastCents(cashCents, quantity, b.Close); ok {
				if eqCents > peakCents {
					peakCents = eqCents
					peak = centsToDec(peakCents)
				}
				if peakCents > 0 {
					dd := float64(peakCents-eqCents) / float64(peakCents)
					if dd > maxDDFloat {
						maxDDFloat = dd
						maxDD = peak.Sub(centsToDec(eqCents)).Div(peak)
					}
				}
				curve = append(curve, BuyHoldPoint{
					TS:         b.TS,
					Equity:     centsToFloat(eqCents),
					Normalized: float64(eqCents) / float64(initCashCents) * 100.0,
				})
				continue
			}
			usedFastDD = false
		}
		closeDec, err := DecFloat(b.Close)
		if err != nil {
			return BuyHoldRun{}, err
		}
		eq := Money(cash.Add(closeDec.Mul(decimal.NewFromInt(int64(quantity)))))
		if eq.GreaterThan(peak) {
			peak = eq
		}
		if peak.IsPositive() {
			dd := peak.Sub(eq).Div(peak)
			if dd.GreaterThan(maxDD) {
				maxDD = dd
			}
		}
		curve = append(curve, BuyHoldPoint{
			TS:         b.TS,
			Equity:     decToFloat(eq),
			Normalized: decToFloat(eq.Div(initCashDec).Mul(hundred)),
		})
	}

	finalEq := params.InitialCash
	if len(curve) > 0 {
		finalEq = curve[len(curve)-1].Equity
	}
	finalDec, err := DecFloat(finalEq)
	if err != nil {
		return BuyHoldRun{}, err
	}
	retPct := decToFloat(finalDec.Div(initCashDec).Sub(one).Mul(hundred))

	return BuyHoldRun{
		Metrics: BuyHoldMetrics{
			InitialCash:    params.InitialCash,
			FinalEquity:    finalEq,
			ReturnPct:      retPct,
			MaxDrawdownPct: decToFloat(maxDD.Mul(hundred)),
			FillCount:      len(fills),
			Fees:           decToFloat(paid),
			OpenQuantity:   quantity,
			RemainingCash:  decToFloat(cash),
		},
		Trades:    fills,
		Equity:    curve,
		Rejected:  rejected,
		Execution: "区间首个可执行开盘买入，遵守单只含费预算、产品规则及历史可成交性；保留未投入现金；期末仍持有，不虚构卖出",
		Version:   "buy-hold-open/1",
	}, nil
}

// Evaluate validates bars & evidence and executes full, in-sample, out-of-sample,
// and 3 cost-sensitivity runs concurrently using goroutines.
func Evaluate(bars []Bar, params Parameters, item Instrument, fees Fees, budgetLimit float64) (EvaluateResult, error) {
	if err := params.Validate(); err != nil {
		return EvaluateResult{}, err
	}
	if len(bars) < params.Slow+20 {
		return EvaluateResult{}, fmt.Errorf("数据不足：至少需要%d根日线", params.Slow+20)
	}
	tsSet := make(map[string]struct{}, len(bars))
	daySet := make(map[string]struct{}, len(bars))
	for i, b := range bars {
		if b.Adjustment != "none" {
			return EvaluateResult{}, errors.New("撮合必须使用明确标记的不复权成交价，不能用前复权价格买卖")
		}
		if i > 0 && b.TS <= bars[i-1].TS {
			return EvaluateResult{}, errors.New("历史行情必须严格升序且不重复")
		}
		tsSet[b.TS] = struct{}{}
		day := b.TS
		if len(day) >= 10 {
			day = day[:10]
		}
		daySet[day] = struct{}{}
	}
	if len(tsSet) != len(bars) {
		return EvaluateResult{}, errors.New("历史行情必须严格升序且不重复")
	}
	if len(daySet) != len(bars) {
		return EvaluateResult{}, errors.New("日线回测每个交易日只允许一根K线")
	}

	gaps := make([]string, 0)
	if !item.Rules.Verified {
		gaps = append(gaps, "产品交易规则尚未核验")
	}
	allStatusOK := true
	allCorpOK := true
	for _, b := range bars {
		m := b.Metadata
		if !m.HistoricalStatusVerified || !OfficialURL(m.StatusSourceURL) ||
			m.TradingStatus == "" || m.RiskFlag == "" || m.UpperLimit == nil || m.LowerLimit == nil {
			allStatusOK = false
		}
		if !m.CorporateActionsVerified || !OfficialURL(m.CorporateActionsSourceURL) {
			allCorpOK = false
		}
	}
	if !allStatusOK {
		gaps = append(gaps, "缺少逐日历史交易状态、风险警示与限价核验证据")
	}
	if !allCorpOK {
		gaps = append(gaps, "缺少逐日公司行动核验，分红送转可能使结果失真")
	}
	if params.Strict && len(gaps) > 0 {
		msg := "可靠性门槛未通过："
		for i, g := range gaps {
			if i > 0 {
				msg += "；"
			}
			msg += g
		}
		msg += "。可导入已核验的历史数据，或显式选择未验证实验模式。"
		return EvaluateResult{}, errors.New(msg)
	}

	split := int(float64(len(bars)) * params.TrainRatio)
	if len(bars)-split < 10 {
		return EvaluateResult{}, errors.New("样本外数据不足10根")
	}

	// Execute all 6 deterministic simulation passes concurrently.
	var (
		fullRun, trainRun, testRun EngineRun
		sensRuns                   [3]EngineRun
		errs                       [6]error
		wg                         sync.WaitGroup
	)
	mults := [3]float64{0.5, 1, 2}

	wg.Add(6)
	go func() {
		defer wg.Done()
		fullRun, errs[0] = RunEngine(bars, params, item, fees, budgetLimit, 1, 0)
	}()
	go func() {
		defer wg.Done()
		trainRun, errs[1] = RunEngine(bars[:split], params, item, fees, budgetLimit, 1, 0)
	}()
	go func() {
		defer wg.Done()
		testRun, errs[2] = RunEngine(bars, params, item, fees, budgetLimit, 1, split)
	}()
	for idx, mult := range mults {
		idx, mult := idx, mult
		go func() {
			defer wg.Done()
			sensRuns[idx], errs[3+idx] = RunEngine(bars, params, item, fees, budgetLimit, mult, 0)
		}()
	}
	wg.Wait()

	for _, e := range errs {
		if e != nil {
			return EvaluateResult{}, e
		}
	}

	sensitivity := make([]CostSensitivityItem, 3)
	for i, mult := range mults {
		sensitivity[i] = CostSensitivityItem{
			FeeMultiplier: mult,
			Metrics:       sensRuns[i].Metrics,
		}
	}

	warnings := make([]string, 0, len(gaps)+4)
	warnings = append(warnings, gaps...)
	warnings = append(warnings,
		"固定自选池存在幸存者偏差，单一证券实验不是全市场策略验证。",
		"费用为配置假设，历史实际费率变化未自动还原。",
		"不在样本外数据上调参；历史结果不代表未来。",
	)
	if len(bars) < 400 {
		warnings = append(warnings, "数据不足约两年交易样本，长期结论未验证。")
	}

	return EvaluateResult{
		Summary: fullRun.Metrics,
		Full:    fullRun,
		InSample: SubperiodRun{
			Range:     [2]string{bars[0].TS, bars[split-1].TS},
			EngineRun: trainRun,
		},
		OutOfSample: SubperiodRun{
			Range:     [2]string{bars[split].TS, bars[len(bars)-1].TS},
			EngineRun: testRun,
		},
		CostSensitivity: sensitivity,
		Warnings:        warnings,
		Validated:       len(gaps) == 0,
		DataRange:       [2]string{bars[0].TS, bars[len(bars)-1].TS},
		BarsCount:       len(bars),
	}, nil
}

// EvaluateWithBuyHold executes Evaluate (6 runs) and BuyHold (3 runs) all concurrently (9 goroutines).
func EvaluateWithBuyHold(bars []Bar, params Parameters, item Instrument, fees Fees, budgetLimit float64) (EvaluateResult, BuyHoldBenchmarks, error) {
	var (
		evalRes EvaluateResult
		bh      BuyHoldBenchmarks
		evalErr error
		bhErrs  [3]error
		wg      sync.WaitGroup
	)

	// Validate quickly before spawning buy_hold goroutines.
	if err := params.Validate(); err != nil {
		return EvaluateResult{}, BuyHoldBenchmarks{}, err
	}
	split := int(float64(len(bars)) * params.TrainRatio)
	if len(bars) < params.Slow+20 || len(bars)-split < 10 {
		// Delegate exact error message to Evaluate.
		res, err := Evaluate(bars, params, item, fees, budgetLimit)
		return res, BuyHoldBenchmarks{}, err
	}

	wg.Add(4)
	go func() {
		defer wg.Done()
		evalRes, evalErr = Evaluate(bars, params, item, fees, budgetLimit)
	}()
	go func() {
		defer wg.Done()
		bh.Full, bhErrs[0] = BuyHold(bars, params, item, fees, budgetLimit, 0)
	}()
	go func() {
		defer wg.Done()
		bh.InSample, bhErrs[1] = BuyHold(bars[:split], params, item, fees, budgetLimit, 0)
	}()
	go func() {
		defer wg.Done()
		bh.OutOfSample, bhErrs[2] = BuyHold(bars, params, item, fees, budgetLimit, split)
	}()
	wg.Wait()

	if evalErr != nil {
		return EvaluateResult{}, BuyHoldBenchmarks{}, evalErr
	}
	for _, e := range bhErrs {
		if e != nil {
			return EvaluateResult{}, BuyHoldBenchmarks{}, e
		}
	}
	return evalRes, bh, nil
}

// SortBarsAscending returns a copy of bars sorted by TS ascending.
func SortBarsAscending(bars []Bar) []Bar {
	cp := make([]Bar, len(bars))
	copy(cp, bars)
	sort.Slice(cp, func(i, j int) bool { return cp[i].TS < cp[j].TS })
	return cp
}
