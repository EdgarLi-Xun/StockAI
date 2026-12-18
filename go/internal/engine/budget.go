package engine

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"

	"github.com/shopspring/decimal"
)

const StrategyVersion = "ma-cross-next-open/2.0.0"

// Fees matches backend/config.py Fees.
type Fees struct {
	StockCommission float64 `json:"stock_commission"`
	StockMinimum    float64 `json:"stock_minimum"`
	ETFCommission   float64 `json:"etf_commission"`
	ETFMinimum      float64 `json:"etf_minimum"`
	StockTransfer   float64 `json:"stock_transfer"`
	StockStampSell  float64 `json:"stock_stamp_sell"`
	SlippageBps     float64 `json:"slippage_bps"`
	Confirmed       bool    `json:"confirmed"`
	Note            string  `json:"note"`
}

func DefaultFees() Fees {
	return Fees{
		StockCommission: 0.0003,
		StockMinimum:    5,
		ETFCommission:   0.0003,
		ETFMinimum:      5,
		StockTransfer:   0.00001,
		StockStampSell:  0.0005,
		SlippageBps:     5,
		Confirmed:       false,
		Note:            "默认费率仅为模拟假设，尚未核对券商交割单。ETF不套用股票印花税和过户费。",
	}
}

// Rules matches backend/instruments.py Rules.
type Rules struct {
	LotSize        int     `json:"lot_size"`
	QuantityStep   int     `json:"quantity_step"`
	PriceTick      string  `json:"price_tick"`
	SettlementDays int     `json:"settlement_days"`
	LimitPct       float64 `json:"limit_pct"`
	Verified       bool    `json:"verified"`
	SourceURL      string  `json:"source_url"`
}

// FeeBreakdown matches backend/budget.py transaction_fees() output.
type FeeBreakdown struct {
	Commission         float64 `json:"commission"`
	Transfer           float64 `json:"transfer"`
	StampTax           float64 `json:"stamp_tax"`
	Total              float64 `json:"total"`
	StampApplicable    bool    `json:"stamp_applicable"`
	TransferApplicable bool    `json:"transfer_applicable"`
	Assumption         bool    `json:"assumption"`
}

// SensitivityPoint matches backend/budget.py sensitivity items.
type SensitivityPoint struct {
	MinimumCommission int     `json:"minimum_commission"`
	Total             float64 `json:"total"`
}

// BudgetResult matches backend/budget.py budget_check() output.
type BudgetResult struct {
	Price         float64            `json:"price"`
	Quantity      int                `json:"quantity"`
	MaxQuantity   int                `json:"max_quantity"`
	Gross         float64            `json:"gross"`
	Fees          FeeBreakdown       `json:"fees"`
	Total         float64            `json:"total"`
	Budget        float64            `json:"budget"`
	WithinBudget  bool               `json:"within_budget"`
	MinimumTotal  float64            `json:"minimum_total"`
	RulesVerified bool               `json:"rules_verified"`
	FeeNote       string             `json:"fee_note"`
	Sensitivity   []SensitivityPoint `json:"sensitivity"`
}

// DecFloat converts a finite float64 into a Decimal using shortest decimal representation
// matching Python's Decimal(str(value)).
func DecFloat(v float64) (decimal.Decimal, error) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return decimal.Zero, errors.New("金额必须是有限数值")
	}
	return decimal.NewFromString(strconv.FormatFloat(v, 'g', -1, 64))
}

// DecString parses a finite decimal string matching Python's dec(value).
func DecString(s string) (decimal.Decimal, error) {
	d, err := decimal.NewFromString(strings.TrimSpace(s))
	if err != nil {
		return decimal.Zero, errors.New("金额必须是有限数值")
	}
	return d, nil
}

// Money rounds to 2 decimal places using ROUND_HALF_UP (away from zero),
// matching Python's dec(value).quantize(Decimal("0.01"), rounding=ROUND_HALF_UP).
func Money(d decimal.Decimal) decimal.Decimal {
	return d.Round(2)
}

func decToFloat(d decimal.Decimal) float64 {
	f, _ := d.Float64()
	return f
}

// TransactionFees computes commission, transfer fee, and sell stamp tax.
func TransactionFees(price decimal.Decimal, quantity int, asset, side string, fees Fees, multiplier decimal.Decimal) (FeeBreakdown, decimal.Decimal, error) {
	gross := price.Mul(decimal.NewFromInt(int64(quantity)))
	isETF := asset == "etf"

	var commRateF, minCommF float64
	if isETF {
		commRateF, minCommF = fees.ETFCommission, fees.ETFMinimum
	} else {
		commRateF, minCommF = fees.StockCommission, fees.StockMinimum
	}
	commRate, err := DecFloat(commRateF)
	if err != nil {
		return FeeBreakdown{}, decimal.Zero, err
	}
	minComm, err := DecFloat(minCommF)
	if err != nil {
		return FeeBreakdown{}, decimal.Zero, err
	}
	rawComm := gross.Mul(commRate)
	if minComm.GreaterThan(rawComm) {
		rawComm = minComm
	}
	commission := Money(rawComm.Mul(multiplier))

	transfer := decimal.Zero
	if !isETF {
		trRate, err := DecFloat(fees.StockTransfer)
		if err != nil {
			return FeeBreakdown{}, decimal.Zero, err
		}
		transfer = Money(gross.Mul(trRate).Mul(multiplier))
	}

	stamp := decimal.Zero
	if side == "sell" && !isETF {
		stRate, err := DecFloat(fees.StockStampSell)
		if err != nil {
			return FeeBreakdown{}, decimal.Zero, err
		}
		stamp = Money(gross.Mul(stRate).Mul(multiplier))
	}

	total := commission.Add(transfer).Add(stamp)
	return FeeBreakdown{
		Commission:         decToFloat(commission),
		Transfer:           decToFloat(transfer),
		StampTax:           decToFloat(stamp),
		Total:              decToFloat(total),
		StampApplicable:    side == "sell" && !isETF,
		TransferApplicable: !isETF,
		Assumption:         !fees.Confirmed,
	}, total, nil
}

// BuyCost computes total cash required to buy quantity shares including fees.
func BuyCost(price decimal.Decimal, quantity int, asset string, fees Fees, multiplier decimal.Decimal) (decimal.Decimal, error) {
	_, feeTotal, err := TransactionFees(price, quantity, asset, "buy", fees, multiplier)
	if err != nil {
		return decimal.Zero, err
	}
	return Money(price.Mul(decimal.NewFromInt(int64(quantity))).Add(feeTotal)), nil
}

func buyTerms(price decimal.Decimal, rules Rules) (decimal.Decimal, int, int, error) {
	if !price.IsPositive() {
		return decimal.Zero, 0, 0, errors.New("价格与预算须为正数")
	}
	tick, err := DecString(rules.PriceTick)
	if err != nil || !tick.IsPositive() {
		return decimal.Zero, 0, 0, errors.New("价格步长不合法")
	}
	if !price.Mod(tick).IsZero() {
		return decimal.Zero, 0, 0, errors.New("价格不符合该产品最小变动单位")
	}
	return price, rules.LotSize, rules.QuantityStep, nil
}

// BudgetCheck matches backend/budget.py budget_check().
func BudgetCheck(price decimal.Decimal, rules Rules, asset string, fees Fees, budgetLimit decimal.Decimal, quantity *int) (BudgetResult, error) {
	hardCap := decimal.NewFromInt(1000)
	capDec := budgetLimit
	if hardCap.LessThan(capDec) {
		capDec = hardCap
	}
	if !capDec.IsPositive() {
		return BudgetResult{}, errors.New("价格与预算须为正数")
	}
	p, lot, step, err := buyTerms(price, rules)
	if err != nil {
		return BudgetResult{}, err
	}
	if quantity != nil && (*quantity < lot || (*quantity-lot)%step != 0) {
		return BudgetResult{}, errors.New("数量不符合该产品最小申报数量和阶梯")
	}

	q := int(capDec.Div(p).Floor().IntPart())
	if q >= lot {
		q = lot + ((q-lot)/step)*step
	} else {
		q = 0
	}
	one := decimal.NewFromInt(1)
	for q >= lot {
		c, err := BuyCost(p, q, asset, fees, one)
		if err != nil {
			return BudgetResult{}, err
		}
		if !c.GreaterThan(capDec) {
			break
		}
		q -= step
	}
	if q < 0 {
		q = 0
	}

	selected := q
	if quantity != nil {
		selected = *quantity
	} else if selected == 0 {
		selected = lot
	}

	amount, err := BuyCost(p, selected, asset, fees, one)
	if err != nil {
		return BudgetResult{}, err
	}
	feeBreakdown, _, err := TransactionFees(p, selected, asset, "buy", fees, one)
	if err != nil {
		return BudgetResult{}, err
	}
	minTotal, err := BuyCost(p, lot, asset, fees, one)
	if err != nil {
		return BudgetResult{}, err
	}

	sens := make([]SensitivityPoint, 0, 3)
	for _, m := range []int{0, 5, 10} {
		fCopy := fees
		if asset == "etf" {
			fCopy.ETFMinimum = float64(m)
		} else {
			fCopy.StockMinimum = float64(m)
		}
		tot, err := BuyCost(p, selected, asset, fCopy, one)
		if err != nil {
			return BudgetResult{}, err
		}
		sens = append(sens, SensitivityPoint{
			MinimumCommission: m,
			Total:             decToFloat(tot),
		})
	}

	return BudgetResult{
		Price:         decToFloat(p),
		Quantity:      selected,
		MaxQuantity:   q,
		Gross:         decToFloat(Money(p.Mul(decimal.NewFromInt(int64(selected))))),
		Fees:          feeBreakdown,
		Total:         decToFloat(amount),
		Budget:        decToFloat(capDec),
		WithinBudget:  !amount.GreaterThan(capDec),
		MinimumTotal:  decToFloat(minTotal),
		RulesVerified: rules.Verified,
		FeeNote:       fees.Note,
		Sensitivity:   sens,
	}, nil
}

var officialHosts = []string{"sse.com.cn", "szse.cn", "cninfo.com.cn", "sge.com.cn", "shfe.com.cn"}

// OfficialURL matches backend/instruments.py official_url().
func OfficialURL(raw string) bool {
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if u.Scheme != "https" || u.User != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, h := range officialHosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}

// ValidateRules checks Rules fields.
func ValidateRules(r Rules) error {
	if r.LotSize < 1 || r.LotSize > 100000 || r.QuantityStep < 1 || r.QuantityStep > 100000 {
		return errors.New("申报数量或步长超出范围")
	}
	tick, err := DecString(r.PriceTick)
	if err != nil || !tick.IsPositive() || tick.GreaterThan(decimal.NewFromInt(1)) {
		return errors.New("价格步长不合法")
	}
	if r.SettlementDays < 0 || r.SettlementDays > 1 {
		return errors.New("结算周期不合法")
	}
	if r.LimitPct <= 0 || r.LimitPct > 0.5 || math.IsNaN(r.LimitPct) {
		return fmt.Errorf("涨跌幅限制不合法: %v", r.LimitPct)
	}
	return nil
}
