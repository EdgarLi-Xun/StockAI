package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/shopspring/decimal"
)

var (
	PriceRuleKinds   = map[string]bool{"close_at_or_below": true, "close_at_or_above": true, "close_stop": true, "ma_forward": true}
	PriceRuleSources = map[string]bool{"manual": true, "candidate": true, "idea": true, "backtest": true}
)

const (
	CalendarReasonUnverified = "交易日历未核验"
	CalendarReasonNoSession  = "没有最近已完成交易日"
)

type CalendarContext struct {
	Date                 string `json:"date"`
	Timezone             string `json:"timezone"`
	IsTradingDay         *bool  `json:"is_trading_day"`
	CalendarVerified     bool   `json:"calendar_verified"`
	LastCompletedSession string `json:"last_completed_session"`
	Note                 string `json:"note"`
}

type PriceRuleEvent struct {
	BarDate string `json:"bar_date"`
	Result  string `json:"result"`
	Reason  string `json:"reason"`
}

type PreparedPriceRule struct {
	Kind       string         `json:"kind"`
	Params     map[string]any `json:"params"`
	ExpiresOn  *string        `json:"expires_on"`
	MaxOrders  int            `json:"max_orders"`
	SourceKind string         `json:"source_kind"`
	SourceID   *string        `json:"source_id"`
	SourceNote string         `json:"source_note"`
}

type PriceRuleView struct {
	ID      string         `json:"id"`
	Kind    string         `json:"kind"`
	ArmedAt string         `json:"armed_at"`
	Params  map[string]any `json:"params"`
}

type RulePosition struct {
	Quantity  int             `json:"quantity"`
	Available int             `json:"available"`
	Cost      decimal.Decimal `json:"cost"`
}

type RuleDecision struct {
	BarDate    string  `json:"bar_date"`
	Result     string  `json:"result"`
	Reason     string  `json:"reason"`
	Side       *string `json:"side"`
	Quantity   *int    `json:"quantity"`
	LimitPrice *string `json:"limit_price"`
	StopLoss   *string `json:"stop_loss"`
	ClientKey  *string `json:"client_key"`
}

// SessionUsable matches backend/price_rules.py session_usable():
// rules armed at or after 15:00 Shanghai time cannot use that same day's close.
func SessionUsable(armedAt, barDay string) bool {
	armed, err := core.ParseISO8601(armedAt, core.ShanghaiTZ)
	if err != nil {
		return false
	}
	armed = armed.In(core.ShanghaiTZ)
	armedDay := armed.Format("2006-01-02")
	if barDay < armedDay {
		return false
	}
	if barDay > armedDay {
		return true
	}
	return armed.Hour() < 15
}

func CalendarBlock(cal CalendarContext) string {
	if !cal.CalendarVerified {
		return CalendarReasonUnverified
	}
	if cal.LastCompletedSession == "" {
		return CalendarReasonNoSession
	}
	return ""
}

func EvaluatedDays(events []PriceRuleEvent) map[string]bool {
	seen := make(map[string]bool)
	for _, ev := range events {
		if ev.Result == "skipped" && (ev.Reason == CalendarReasonUnverified || ev.Reason == CalendarReasonNoSession) {
			continue
		}
		seen[ev.BarDate] = true
	}
	return seen
}

func RuleClientKey(ruleID, barDay, side string) string {
	return fmt.Sprintf("rule:%s:%s:%s", ruleID, barDay, side)
}

func RuleIDFromClientKey(key string) string {
	text := key
	if strings.HasPrefix(text, "sync:") {
		parts := strings.SplitN(text, ":", 3)
		if len(parts) == 3 {
			text = parts[2]
		}
	}
	if !strings.HasPrefix(text, "rule:") {
		return ""
	}
	bits := strings.Split(text, ":")
	if len(bits) < 4 || bits[1] == "" {
		return ""
	}
	return bits[1]
}

func PriorCloses(bars []Bar, index int) []float64 {
	if index > len(bars) {
		index = len(bars)
	}
	out := make([]float64, 0, index)
	for i := 0; i < index; i++ {
		b := bars[i]
		if b.Quality == "valid" && b.Adjustment == "none" && b.Volume > 0 {
			out = append(out, b.Close)
		}
	}
	return out
}

func NextUsableDay(armedAt, lastCompleted string, seen map[string]bool, calendarDays []string) string {
	if lastCompleted == "" {
		return ""
	}
	uniq := make(map[string]struct{}, len(calendarDays))
	sorted := make([]string, 0, len(calendarDays))
	for _, d := range calendarDays {
		if _, ok := uniq[d]; !ok {
			uniq[d] = struct{}{}
			sorted = append(sorted, d)
		}
	}
	sort.Strings(sorted)
	for _, d := range sorted {
		if d <= lastCompleted && !seen[d] && SessionUsable(armedAt, d) {
			return d
		}
	}
	for _, d := range sorted {
		if d > lastCompleted && SessionUsable(armedAt, d) {
			return d
		}
	}
	return ""
}

// PreparePriceRule validates and freezes parameters identically to backend/price_rules.py prepare().
func PreparePriceRule(payload map[string]any, item Instrument, strategyVersion string) (PreparedPriceRule, error) {
	if payload == nil {
		return PreparedPriceRule{}, errors.New("价格规则不合法")
	}
	kind, _ := payload["kind"].(string)
	source, _ := payload["source_kind"].(string)
	if source == "" {
		source = "manual"
	}
	if !PriceRuleKinds[kind] {
		return PreparedPriceRule{}, errors.New("价格规则种类不合法")
	}
	if !PriceRuleSources[source] {
		return PreparedPriceRule{}, errors.New("价格规则来源不合法")
	}
	if source == "backtest" && kind != "ma_forward" {
		return PreparedPriceRule{}, errors.New("回测向前跟随只能使用均线规则")
	}
	if (item.Market != "SH" && item.Market != "SZ") || (item.AssetClass != "stock" && item.AssetClass != "etf") {
		return PreparedPriceRule{}, errors.New("价格规则只用于沪深股票或场内 ETF")
	}
	if kind != "close_at_or_below" && !item.Rules.Verified {
		return PreparedPriceRule{}, errors.New("卖出前需核验产品规则")
	}
	note := strings.TrimSpace(stringVal(payload["source_note"]))
	if len([]rune(note)) > 800 {
		return PreparedPriceRule{}, errors.New("来源摘录不超过800字")
	}
	var sourceID *string
	if sid := strings.TrimSpace(stringVal(payload["source_id"])); sid != "" {
		if len([]rune(sid)) > 80 {
			return PreparedPriceRule{}, errors.New("来源编号过长")
		}
		sourceID = &sid
	}
	var expires *string
	if exp := strings.TrimSpace(stringVal(payload["expires_on"])); exp != "" {
		if _, err := time.Parse("2006-01-02", exp); err != nil {
			return PreparedPriceRule{}, errors.New("到期日期格式不合法")
		}
		expires = &exp
	}
	defaultMax := 1
	if kind == "ma_forward" {
		defaultMax = 100
	}
	maxOrders := defaultMax
	if rawMax, exists := payload["max_orders"]; exists && rawMax != nil && rawMax != "" {
		n, err := strictInt(rawMax, "成功次数上限")
		if err != nil {
			return PreparedPriceRule{}, err
		}
		maxOrders = n
	}
	if maxOrders < 1 || maxOrders > 100 {
		return PreparedPriceRule{}, errors.New("成功次数上限为1至100")
	}

	var params map[string]any
	var err error
	if kind == "ma_forward" {
		params, err = maRuleParams(payload, strategyVersion)
	} else {
		params, err = priceRuleParams(payload, kind, item.Rules)
	}
	if err != nil {
		return PreparedPriceRule{}, err
	}
	return PreparedPriceRule{
		Kind:       kind,
		Params:     params,
		ExpiresOn:  expires,
		MaxOrders:  maxOrders,
		SourceKind: source,
		SourceID:   sourceID,
		SourceNote: note,
	}, nil
}

func SummarizePriceRule(kind string, params map[string]any) string {
	switch kind {
	case "close_at_or_below":
		stop := ""
		if s := stringVal(params["stop_loss"]); s != "" {
			stop = "，止损 " + s
		}
		return fmt.Sprintf("收盘 ≤ %v 时，以 %v 买入 %v%s", params["trigger_price"], params["limit_price"], params["quantity"], stop)
	case "close_at_or_above":
		return fmt.Sprintf("收盘 ≥ %v 时，以 %v 卖出 %v", params["trigger_price"], params["limit_price"], params["quantity"])
	case "close_stop":
		qty := fmt.Sprintf("%v", params["quantity"])
		if sellAll, _ := params["sell_all"].(bool); sellAll {
			qty = "全部可卖"
		}
		return fmt.Sprintf("收盘 ≤ %v 时，以 %v 卖出 %s", params["stop_price"], params["limit_price"], qty)
	default:
		return fmt.Sprintf("均线 %v/%v，收盘止损 %v，策略 %v", params["fast"], params["slow"], params["stop_loss_pct"], params["strategy_version"])
	}
}

// JudgePriceRule evaluates one completed daily bar against an armed price rule.
func JudgePriceRule(rule PriceRuleView, bar Bar, closesBefore []float64, pos RulePosition, pendingSides map[string]bool, cash decimal.Decimal, fees Fees, budgetLimit float64, assetClass string, rules Rules) *RuleDecision {
	day := bar.TS
	if len(day) >= 10 {
		day = day[:10]
	}
	if !SessionUsable(rule.ArmedAt, day) {
		return nil
	}
	if bar.Quality != "valid" || bar.Adjustment != "none" || bar.Volume <= 0 {
		return makeDecision(rule.ID, day, "skipped", "行情质量、复权或成交量不符合", "", 0, "", "")
	}
	closeDec, err := DecFloat(bar.Close)
	if err != nil {
		return makeDecision(rule.ID, day, "skipped", "行情收盘价无效", "", 0, "", "")
	}
	switch rule.Kind {
	case "ma_forward":
		return judgeMAForward(rule, day, closeDec, closesBefore, pos, pendingSides, cash, fees, budgetLimit, assetClass, rules)
	case "close_at_or_below":
		trig, _ := DecString(stringVal(rule.Params["trigger_price"]))
		if closeDec.GreaterThan(trig) {
			return makeDecision(rule.ID, day, "skipped", "条件未成立", "", 0, "", "")
		}
		qty, _ := strictInt(rule.Params["quantity"], "数量")
		return readyDecision(rule.ID, day, "buy", qty, stringVal(rule.Params["limit_price"]), stringVal(rule.Params["stop_loss"]), pendingSides)
	case "close_at_or_above":
		trig, _ := DecString(stringVal(rule.Params["trigger_price"]))
		if closeDec.LessThan(trig) {
			return makeDecision(rule.ID, day, "skipped", "条件未成立", "", 0, "", "")
		}
	case "close_stop":
		stopP, _ := DecString(stringVal(rule.Params["stop_price"]))
		if closeDec.GreaterThan(stopP) {
			return makeDecision(rule.ID, day, "skipped", "条件未成立", "", 0, "", "")
		}
	}
	if pos.Quantity <= 0 {
		return makeDecision(rule.ID, day, "skipped", "没有持仓", "", 0, "", "")
	}
	if pos.Available <= 0 {
		return makeDecision(rule.ID, day, "skipped", "结算周期未到", "", 0, "", "")
	}
	qty := pos.Available
	if !(rule.Kind == "close_stop" && boolVal(rule.Params["sell_all"])) {
		qty, _ = strictInt(rule.Params["quantity"], "数量")
	}
	if pos.Available < qty {
		return makeDecision(rule.ID, day, "skipped", "可卖数量不足", "", 0, "", "")
	}
	return readyDecision(rule.ID, day, "sell", qty, stringVal(rule.Params["limit_price"]), "", pendingSides)
}

func judgeMAForward(rule PriceRuleView, day string, closeDec decimal.Decimal, closesBefore []float64, pos RulePosition, pendingSides map[string]bool, cash decimal.Decimal, fees Fees, budgetLimit float64, assetClass string, rules Rules) *RuleDecision {
	fastN, _ := strictInt(rule.Params["fast"], "fast")
	slowN, _ := strictInt(rule.Params["slow"], "slow")
	history := make([]float64, 0, len(closesBefore)+1)
	history = append(history, closesBefore...)
	history = append(history, decToFloat(closeDec))
	if len(history) < slowN {
		return makeDecision(rule.ID, day, "skipped", "均线样本不足", "", 0, "", "")
	}
	fastSum, slowSum := 0.0, 0.0
	for _, v := range history[len(history)-fastN:] {
		fastSum += v
	}
	for _, v := range history[len(history)-slowN:] {
		slowSum += v
	}
	fastAvg := fastSum / float64(fastN)
	slowAvg := slowSum / float64(slowN)

	tick, _ := DecString(rules.PriceTick)
	span, _ := DecFloat(rules.LimitPct)
	one := decimal.NewFromInt(1)
	upper := closeDec.Mul(one.Add(span)).Div(tick).Round(0).Mul(tick)
	lower := closeDec.Mul(one.Sub(span)).Div(tick).Round(0).Mul(tick)

	if pos.Quantity <= 0 && fastAvg > slowAvg {
		if pendingSides["buy"] {
			return makeDecision(rule.ID, day, "skipped", "已有同方向待成交委托", "", 0, "", "")
		}
		budgetDec, _ := DecFloat(budgetLimit)
		est, err := BudgetCheck(upper, rules, assetClass, fees, budgetDec, nil)
		if err != nil {
			return makeDecision(rule.ID, day, "rejected", err.Error(), "", 0, "", "")
		}
		q := est.MaxQuantity
		capDec := cash
		if budgetDec.LessThan(capDec) {
			capDec = budgetDec
		}
		hard := decimal.NewFromInt(1000)
		if hard.LessThan(capDec) {
			capDec = hard
		}
		for q >= rules.LotSize {
			c, err := BuyCost(upper, q, assetClass, fees, one)
			if err != nil || !c.GreaterThan(capDec) {
				break
			}
			q -= rules.QuantityStep
		}
		if q < rules.LotSize {
			return makeDecision(rule.ID, day, "rejected", "含费预算或现金不足", "", 0, "", "")
		}
		return makeDecision(rule.ID, day, "signal", "短均线高于长均线", "buy", q, upper.String(), "")
	}

	stopPct, _ := DecString(stringVal(rule.Params["stop_loss_pct"]))
	if pos.Quantity > 0 {
		avgCost := pos.Cost.Div(decimal.NewFromInt(int64(pos.Quantity)))
		if fastAvg < slowAvg || !closeDec.GreaterThan(avgCost.Mul(one.Sub(stopPct))) {
			if pos.Available <= 0 {
				return makeDecision(rule.ID, day, "skipped", "结算周期未到", "", 0, "", "")
			}
			if pendingSides["sell"] {
				return makeDecision(rule.ID, day, "skipped", "已有同方向待成交委托", "", 0, "", "")
			}
			return makeDecision(rule.ID, day, "signal", "均线或收盘止损成立", "sell", pos.Available, lower.String(), "")
		}
	}
	return makeDecision(rule.ID, day, "skipped", "条件未成立", "", 0, "", "")
}

// ExplainPendingOrder matches backend/price_rules.py explain_pending().
func ExplainPendingOrder(order SimOrder, bars []Bar, currentRules Rules, availableQty int, cal CalendarContext) string {
	if order.Status != "pending" {
		return ""
	}
	if blocked := CalendarBlock(cal); blocked != "" {
		return blocked
	}
	var saved Rules
	if err := json.Unmarshal([]byte(order.RulesJSON), &saved); err != nil || saved != currentRules {
		return "产品规则已变更"
	}
	var fees Fees
	if err := json.Unmarshal([]byte(order.FeesJSON), &fees); err != nil {
		return "费用配置无效"
	}
	created, err := core.ParseISO8601(order.CreatedAt, core.ShanghaiTZ)
	if err != nil {
		return "委托时间无效"
	}
	type indexedBar struct {
		idx int
		bar Bar
	}
	chosen := make([]indexedBar, 0)
	for i, b := range bars {
		if len(b.TS) >= 10 && b.TS[:10] > cal.LastCompletedSession {
			continue
		}
		bt, err := core.ParseISO8601(b.TS, core.ShanghaiTZ)
		if err != nil {
			continue
		}
		bl := bt.In(core.ShanghaiTZ)
		opened := time.Date(bl.Year(), bl.Month(), bl.Day(), 9, 30, 0, 0, core.ShanghaiTZ)
		if !opened.After(created) {
			continue
		}
		chosen = append(chosen, indexedBar{idx: i, bar: b})
	}
	if len(chosen) == 0 {
		return "还没有委托创建之后的完整日线"
	}
	reason := "限价未到"
	limit, _ := DecString(order.LimitPrice)
	tick, _ := DecString(saved.PriceTick)
	span, _ := DecFloat(saved.LimitPct)
	one := decimal.NewFromInt(1)
	for _, cb := range chosen {
		b := cb.bar
		if b.Quality != "valid" || b.Adjustment != "none" || b.Volume <= 0 {
			reason = "行情质量、复权或成交量不符合"
			continue
		}
		if cb.idx == 0 {
			reason = "缺少前收盘价"
			continue
		}
		var prev decimal.Decimal
		if b.Metadata.ReferencePrice != nil {
			prev, _ = DecFloat(*b.Metadata.ReferencePrice)
		} else {
			prev, _ = DecFloat(bars[cb.idx-1].Close)
		}
		upper := prev.Mul(one.Add(span)).Div(tick).Round(0).Mul(tick)
		lower := prev.Mul(one.Sub(span)).Div(tick).Round(0).Mul(tick)
		raw, _ := DecFloat(b.Open)
		if order.Side == "buy" && !raw.LessThan(upper) {
			reason = "涨停"
			continue
		}
		if order.Side == "sell" && !raw.GreaterThan(lower) {
			reason = "跌停"
			continue
		}
		price, _ := ExecutablePrice(raw, order.Side, tick, fees.SlippageBps)
		if (order.Side == "buy" && price.GreaterThan(limit)) || (order.Side == "sell" && price.LessThan(limit)) {
			reason = "限价未到"
			continue
		}
		lowDec, _ := DecFloat(b.Low)
		highDec, _ := DecFloat(b.High)
		if price.LessThan(lowDec) || price.GreaterThan(highDec) {
			reason = "滑点后超出当日高低价"
			continue
		}
		if order.Side == "sell" && saved.SettlementDays > 0 && availableQty < order.Quantity {
			reason = "结算周期未到"
			continue
		}
		return "已满足后续开盘条件，尚未撮合"
	}
	return reason
}

func makeDecision(ruleID, day, result, reason, side string, qty int, limit, stop string) *RuleDecision {
	d := &RuleDecision{BarDate: day, Result: result, Reason: reason}
	if side != "" {
		s := side
		q := qty
		ck := RuleClientKey(ruleID, day, side)
		d.Side = &s
		d.Quantity = &q
		d.ClientKey = &ck
	}
	if limit != "" {
		l := limit
		d.LimitPrice = &l
	}
	if stop != "" {
		st := stop
		d.StopLoss = &st
	}
	return d
}

func readyDecision(ruleID, day, side string, qty int, limit, stop string, pending map[string]bool) *RuleDecision {
	if pending[side] {
		return makeDecision(ruleID, day, "skipped", "已有同方向待成交委托", "", 0, "", "")
	}
	return makeDecision(ruleID, day, "signal", "条件成立", side, qty, limit, stop)
}

func maRuleParams(payload map[string]any, strategyVersion string) (map[string]any, error) {
	fast, err := strictInt(payload["fast"], "短均线周期")
	if err != nil {
		return nil, err
	}
	slow, err := strictInt(payload["slow"], "长均线周期")
	if err != nil {
		return nil, err
	}
	stop, err := decFromAny(payload["stop_loss_pct"])
	if err != nil {
		return nil, errors.New("请填写有效的收盘止损比例")
	}
	if fast < 2 || fast > 100 || slow < 3 || slow > 250 || fast >= slow {
		return nil, errors.New("短均线必须小于长均线，且处于回测允许的范围")
	}
	half, _ := decimal.NewFromString("0.5")
	if !stop.IsPositive() || stop.GreaterThan(half) {
		return nil, errors.New("收盘止损比例须大于0且不超过0.5")
	}
	return map[string]any{
		"fast":             fast,
		"slow":             slow,
		"stop_loss_pct":    stop.String(),
		"strategy_version": strategyVersion,
	}, nil
}

func priceRuleParams(payload map[string]any, kind string, rules Rules) (map[string]any, error) {
	tick, err := DecString(rules.PriceTick)
	if err != nil {
		return nil, err
	}
	limit, err := tickPrice(payload["limit_price"], tick, "限价")
	if err != nil {
		return nil, err
	}
	trigName := "trigger_price"
	trigLabel := "触发价"
	if kind == "close_stop" {
		trigName = "stop_price"
		trigLabel = "止损价"
	}
	trigger, err := tickPrice(payload[trigName], tick, trigLabel)
	if err != nil {
		return nil, err
	}
	sellAll := kind == "close_stop" && boolVal(payload["sell_all"])
	params := map[string]any{
		"limit_price": limit.String(),
		trigName:      trigger.String(),
	}
	if sellAll {
		params["sell_all"] = true
	} else {
		q, err := ruleQuantity(payload["quantity"], rules)
		if err != nil {
			return nil, err
		}
		params["quantity"] = q
	}
	if kind == "close_at_or_below" {
		if rawStop, ok := payload["stop_loss"]; ok && rawStop != nil && rawStop != "" {
			stop, err := tickPrice(rawStop, tick, "止损价")
			if err != nil {
				return nil, err
			}
			if !stop.LessThan(limit) {
				return nil, errors.New("止损价须低于买入限价")
			}
			params["stop_loss"] = stop.String()
		}
	}
	return params, nil
}

func tickPrice(raw any, tick decimal.Decimal, label string) (decimal.Decimal, error) {
	p, err := decFromAny(raw)
	if err != nil {
		return decimal.Zero, errors.New("请填写" + label)
	}
	maxP := decimal.NewFromInt(100000)
	if !p.IsPositive() || p.GreaterThan(maxP) || !p.Mod(tick).IsZero() {
		return decimal.Zero, errors.New(label + "不符合该产品最小变动单位")
	}
	return p, nil
}

func ruleQuantity(raw any, rules Rules) (int, error) {
	q, err := strictInt(raw, "数量")
	if err != nil {
		return 0, err
	}
	if q < rules.LotSize || (q-rules.LotSize)%rules.QuantityStep != 0 || q > 1000000 {
		return 0, errors.New("数量不符合该产品最小申报数量和阶梯")
	}
	return q, nil
}

func strictInt(raw any, label string) (int, error) {
	switch v := raw.(type) {
	case int:
		return v, nil
	case int64:
		return int(v), nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, errors.New("请填写整数" + label)
		}
		return int(v), nil
	case json.Number:
		i, err := v.Int64()
		if err != nil {
			return 0, errors.New("请填写整数" + label)
		}
		return int(i), nil
	case string:
		d, err := decimal.NewFromString(strings.TrimSpace(v))
		if err != nil || !d.Mod(decimal.NewFromInt(1)).IsZero() {
			return 0, errors.New("请填写整数" + label)
		}
		return int(d.IntPart()), nil
	default:
		return 0, errors.New("请填写整数" + label)
	}
}

func decFromAny(raw any) (decimal.Decimal, error) {
	switch v := raw.(type) {
	case decimal.Decimal:
		return v, nil
	case string:
		return DecString(v)
	case float64:
		return DecFloat(v)
	case int:
		return decimal.NewFromInt(int64(v)), nil
	case int64:
		return decimal.NewFromInt(v), nil
	case json.Number:
		return DecString(string(v))
	default:
		return decimal.Zero, errors.New("invalid decimal")
	}
}

func stringVal(raw any) string {
	if raw == nil {
		return ""
	}
	if s, ok := raw.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", raw)
}

func boolVal(raw any) bool {
	b, _ := raw.(bool)
	return b
}
