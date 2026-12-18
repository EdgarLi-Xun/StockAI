package engine

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/EdgarLi-Xun/StockAI/go/internal/db"
	"github.com/shopspring/decimal"
)

func TestTradingStatusParsingAndLifecycle(t *testing.T) {
	body := "证券代码：600000 证券简称：测试股\n本公司A股股票自2026年5月6日开市起停牌一天，并于2026年5月7日开市起复牌。"
	events := DocumentEvents("600000", body)
	if len(events) != 2 {
		t.Fatalf("expected 2 events, got %d: %+v", len(events), events)
	}
	if events[0].Status != "suspended" || events[0].EffectiveAt != "2026-05-06T09:30:00+08:00" || events[0].ExpiresAt != "2026-05-07T00:00:00+08:00" {
		t.Fatalf("unexpected suspend event: %+v", events[0])
	}
	if events[1].Status != "active" || events[1].EffectiveAt != "2026-05-07T09:30:00+08:00" {
		t.Fatalf("unexpected resume event: %+v", events[1])
	}
	if got := DocumentEvents("600000", "证券代码：6000001 本公司股票自2026年5月6日开市起停牌"); len(got) != 0 {
		t.Fatalf("expected symbol boundary mismatch to return 0 events, got %+v", got)
	}

	sseEvs := SSEEvents(SSERow{
		StartStopDate: "2026-05-06",
		EndStopDate:   "2026-05-06",
		ProductCode:   "600000",
		Type:          "LSTP",
		ControlType:   "TR",
		StopTime:      "AM",
	}, nil)
	if len(sseEvs) != 2 || sseEvs[0].Status != "suspended" || sseEvs[1].EffectiveAt != "2026-05-06T13:00:00+08:00" {
		t.Fatalf("unexpected SSE events: %+v", sseEvs)
	}

	atMorning := time.Date(2026, 5, 6, 9, 0, 0, 0, core.ShanghaiTZ)
	if halt := ScheduledHalt(sseEvs, atMorning); halt == nil || halt.EffectiveAt != "2026-05-06T09:30:00+08:00" {
		t.Fatalf("expected scheduled halt at 09:30, got %+v", halt)
	}
	atTrading := time.Date(2026, 5, 6, 10, 0, 0, 0, core.ShanghaiTZ)
	status, _ := CurrentStatus("active", sseEvs, "", atTrading)
	if status != "suspended" {
		t.Fatalf("expected suspended at 10:00, got %s", status)
	}
	atAfternoon := time.Date(2026, 5, 6, 13, 5, 0, 0, core.ShanghaiTZ)
	status, _ = CurrentStatus("active", sseEvs, "", atAfternoon)
	if status != "active" {
		t.Fatalf("expected active at 13:05, got %s", status)
	}
}

func TestSimulationOrderMatchT1AndFIFO(t *testing.T) {
	ctx := context.Background()
	pool, err := db.OpenPool(filepath.Join(t.TempDir(), "sim.sqlite3"), db.DefaultCloudPoolOptions())
	if err != nil {
		t.Fatalf("OpenPool: %v", err)
	}
	defer pool.Close()
	if err := pool.InitCloud(ctx); err != nil {
		t.Fatalf("InitCloud: %v", err)
	}

	rules := Rules{
		LotSize:        100,
		QuantityStep:   100,
		PriceTick:      "0.01",
		SettlementDays: 1,
		LimitPct:       0.1,
		Verified:       true,
		SourceURL:      "https://www.sse.com.cn/",
	}
	rulesRaw, _ := core.CompactJSON(rules)
	if err := pool.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO users(id,email,password_hash,role,status,verified_at,created_at)
			VALUES('u1','sim@example.com','h','admin','active','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO instruments(id,symbol,market,name,asset_class,group_name,watched,status,risk_flag,rules_json)
			VALUES('SH:600000','600000','SH','测试股','stock','自选',1,'active','clear',?)`, string(rulesRaw))
		return err
	}); err != nil {
		t.Fatalf("seed sim db: %v", err)
	}

	item := Instrument{ID: "SH:600000", Symbol: "600000", Market: "SH", Name: "测试股", AssetClass: "stock", Rules: rules}
	bars := []Bar{
		{TS: "2026-05-05T15:00:00+08:00", Open: 5.00, High: 5.10, Low: 4.95, Close: 5.00, Volume: 100000, Adjustment: "none", Quality: "valid"},
		{TS: "2026-05-06T15:00:00+08:00", Open: 5.05, High: 5.20, Low: 5.00, Close: 5.15, Volume: 100000, Adjustment: "none", Quality: "valid"},
		{TS: "2026-05-07T15:00:00+08:00", Open: 5.25, High: 5.35, Low: 5.18, Close: 5.30, Volume: 100000, Adjustment: "none", Quality: "valid"},
	}

	clock := time.Date(2026, 5, 5, 16, 0, 0, 0, core.ShanghaiTZ)
	env := &SimEnv{
		Pool:        pool,
		UserID:      "u1",
		Fees:        DefaultFees(),
		BudgetLimit: 1000,
		Now:         func() time.Time { return clock },
		GetItem:     func(context.Context, string) (Instrument, []string, error) { return item, nil, nil },
		GetBars: func(_ context.Context, _ string, limit int) ([]Bar, error) {
			if limit > 0 && len(bars) > limit {
				return bars[len(bars)-limit:], nil
			}
			return bars, nil
		},
		FreshCheck: func(context.Context, *Bar) []string { return nil },
	}

	acc, err := env.CreateAccount(ctx, "模拟主账户", 10000)
	if err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	// Over 1000 budget must be rejected.
	if _, err := env.PlaceOrder(ctx, OrderInput{
		ClientKey: "order_over_budget_01", AccountID: acc.ID, InstrumentID: item.ID,
		Side: "buy", Quantity: 200, LimitPrice: 5.10,
	}); err == nil {
		t.Fatal("expected buy over 1000 budget to fail")
	}

	// Valid buy order placed after 2026-05-05 close; idempotent replay must return same order.
	ord, err := env.PlaceOrder(ctx, OrderInput{
		ClientKey: "order_buy_ok_0001", AccountID: acc.ID, InstrumentID: item.ID,
		Side: "buy", Quantity: 100, LimitPrice: 5.20,
	})
	if err != nil {
		t.Fatalf("PlaceOrder buy: %v", err)
	}
	replay, err := env.PlaceOrder(ctx, OrderInput{
		ClientKey: "order_buy_ok_0001", AccountID: acc.ID, InstrumentID: item.ID,
		Side: "buy", Quantity: 100, LimitPrice: 5.20,
	})
	if err != nil || replay.ID != ord.ID {
		t.Fatalf("idempotent replay failed: err=%v id=%s want=%s", err, replay.ID, ord.ID)
	}
	// Different payload reusing same client_key must fail.
	if _, err := env.PlaceOrder(ctx, OrderInput{
		ClientKey: "order_buy_ok_0001", AccountID: acc.ID, InstrumentID: item.ID,
		Side: "buy", Quantity: 100, LimitPrice: 5.19,
	}); err == nil {
		t.Fatal("expected conflicting idempotent key to fail")
	}

	// Advance clock to 2026-05-06 close and match buy order on 2026-05-06 open (5.05 + 5bps -> 5.06).
	clock = time.Date(2026, 5, 6, 16, 0, 0, 0, core.ShanghaiTZ)
	fills, err := env.MatchOrders(ctx)
	if err != nil || len(fills) != 1 || fills[0].FillPrice != 5.06 {
		t.Fatalf("unexpected buy fills: err=%v fills=%+v", err, fills)
	}

	// Place sell order on 2026-05-06 after close; should NOT fill on 2026-05-06, MUST fill on 2026-05-07 open (T+1 satisfied).
	sellOrd, err := env.PlaceOrder(ctx, OrderInput{
		ClientKey: "order_sell_ok_0001", AccountID: acc.ID, InstrumentID: item.ID,
		Side: "sell", Quantity: 100, LimitPrice: 5.20,
	})
	if err != nil {
		t.Fatalf("PlaceOrder sell: %v", err)
	}
	// Match still on 2026-05-06: must not fill.
	fills, err = env.MatchOrders(ctx)
	if err != nil || len(fills) != 0 {
		t.Fatalf("sell filled prematurely on T+0: err=%v fills=%+v", err, fills)
	}

	// Advance to 2026-05-07 close: sell fills at 5.25 - 5bps -> 5.24.
	clock = time.Date(2026, 5, 7, 16, 0, 0, 0, core.ShanghaiTZ)
	fills, err = env.MatchOrders(ctx)
	if err != nil || len(fills) != 1 || fills[0].ID != sellOrd.ID || fills[0].FillPrice != 5.24 {
		t.Fatalf("unexpected sell fills: err=%v fills=%+v", err, fills)
	}

	if err := env.SnapshotEquity(ctx); err != nil {
		t.Fatalf("SnapshotEquity: %v", err)
	}
}

func TestPriceRulesIndicatorsAndReportFacts(t *testing.T) {
	if !SessionUsable("2026-05-06T14:59:59+08:00", "2026-05-06") {
		t.Fatal("expected armed before 15:00 to allow same-day bar")
	}
	if SessionUsable("2026-05-06T15:00:00+08:00", "2026-05-06") {
		t.Fatal("expected armed at 15:00 to disallow same-day bar")
	}
	if got := RuleIDFromClientKey("sync:dev1:rule:r99:2026-05-06:buy"); got != "r99" {
		t.Fatalf("RuleIDFromClientKey mismatch: got %q want r99", got)
	}

	rules := Rules{LotSize: 100, QuantityStep: 100, PriceTick: "0.01", SettlementDays: 1, LimitPct: 0.1, Verified: true}
	item := Instrument{ID: "SH:600000", Symbol: "600000", Market: "SH", AssetClass: "stock", Rules: rules}
	prep, err := PreparePriceRule(map[string]any{
		"kind":          "close_at_or_below",
		"trigger_price": "5.10",
		"limit_price":   "5.15",
		"quantity":      100,
		"stop_loss":     "4.80",
	}, item, StrategyVersion)
	if err != nil {
		t.Fatalf("PreparePriceRule: %v", err)
	}
	dec := JudgePriceRule(PriceRuleView{
		ID: "r1", Kind: prep.Kind, ArmedAt: "2026-05-06T10:00:00+08:00", Params: prep.Params,
	}, Bar{TS: "2026-05-06T15:00:00+08:00", Close: 5.05, Volume: 1000, Quality: "valid", Adjustment: "none"},
		nil, RulePosition{}, map[string]bool{}, decimal.NewFromInt(10000), DefaultFees(), 1000, "stock", rules)
	if dec == nil || dec.Result != "signal" || dec.Side == nil || *dec.Side != "buy" || *dec.Quantity != 100 {
		t.Fatalf("unexpected rule decision: %+v", dec)
	}

	// Indicators + technical score on 65 bars.
	bars := makeBenchBars(65)
	ind := ComputeIndicators(bars)
	if len(ind.Missing) != 0 || ind.Latest == nil || ind.Latest.MA60 == nil || ind.Latest.MACD == nil {
		t.Fatalf("expected full indicators on 65 bars: missing=%v latest=%+v", ind.Missing, ind.Latest)
	}
	_ = TechnicalScore(bars, ind.Latest)

	// Metal quotes & gold/silver ratio + Chinese profit parser.
	nowT := time.Date(2026, 5, 6, 15, 30, 0, 0, core.ShanghaiTZ)
	var sources []SourceRef
	metals, ratio, missing := AttachMetals([]MarketQuote{
		{ID: "FX:XAUUSD", Price: 2400.0, QuoteTime: "2026-05-06T15:25:00+08:00", FetchedAt: "2026-05-06T15:26:00+08:00", Source: "src", SourceURL: "https://example.com/au", Currency: "USD", Unit: "美元/金衡盎司", Kind: "spot", Status: "success"},
		{ID: "FX:XAGUSD", Price: 30.0, QuoteTime: "2026-05-06T15:25:30+08:00", FetchedAt: "2026-05-06T15:26:00+08:00", Source: "src", SourceURL: "https://example.com/ag", Currency: "USD", Unit: "美元/金衡盎司", Kind: "spot", Status: "success"},
	}, &sources, nowT)
	if len(metals) != 2 || ratio == nil || ratio.Value != 80.0 || len(missing) != 4 {
		t.Fatalf("unexpected attach metals: len=%d ratio=%+v missing=%v", len(metals), ratio, missing)
	}
	if p, ok := ParseChineseProfit("12.34亿元"); !ok || p != 12.34e8 {
		t.Fatalf("ParseChineseProfit mismatch: ok=%v p=%v", ok, p)
	}
	if p, ok := ParseChineseProfit("-5,600万"); !ok || p != -5600e4 {
		t.Fatalf("ParseChineseProfit negative mismatch: ok=%v p=%v", ok, p)
	}

	// ProcessLock mutual exclusion test.
	lockPath := filepath.Join(t.TempDir(), "service.lock")
	l1, err := core.AcquireProcessLock(lockPath, false, time.Second)
	if err != nil {
		t.Fatalf("AcquireProcessLock l1: %v", err)
	}
	if _, err := core.AcquireProcessLock(lockPath, false, time.Second); err == nil {
		t.Fatal("expected second non-blocking ProcessLock to fail")
	}
	_ = l1.Release()
	l2, err := core.AcquireProcessLock(lockPath, false, time.Second)
	if err != nil {
		t.Fatalf("AcquireProcessLock after release failed: %v", err)
	}
	_ = l2.Release()
}
