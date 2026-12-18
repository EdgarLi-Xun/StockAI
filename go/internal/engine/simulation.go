package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/EdgarLi-Xun/StockAI/go/internal/db"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// OrderInput matches backend/simulation.py OrderInput.
type OrderInput struct {
	ClientKey    string   `json:"client_key"`
	AccountID    string   `json:"account_id"`
	InstrumentID string   `json:"instrument_id"`
	Side         string   `json:"side"`
	Quantity     int      `json:"quantity"`
	LimitPrice   float64  `json:"limit_price"`
	StopLoss     *float64 `json:"stop_loss,omitempty"`
}

func (o OrderInput) Validate() error {
	if len(o.ClientKey) < 8 || len(o.ClientKey) > 100 {
		return errors.New("幂等键长度须为8至100个字符")
	}
	if o.Side != "buy" && o.Side != "sell" {
		return errors.New("委托方向不合法")
	}
	if o.Quantity <= 0 || o.Quantity > 1000000 {
		return errors.New("委托数量范围无效")
	}
	if o.LimitPrice <= 0 || o.LimitPrice > 100000 || math.IsNaN(o.LimitPrice) || math.IsInf(o.LimitPrice, 0) {
		return errors.New("限价范围无效")
	}
	if o.StopLoss != nil && (*o.StopLoss <= 0 || math.IsNaN(*o.StopLoss) || math.IsInf(*o.StopLoss, 0)) {
		return errors.New("止损价须为正数")
	}
	return nil
}

// SimAccount represents a virtual simulation account (local or per-user cloud).
type SimAccount struct {
	ID          string `json:"id"`
	UserID      string `json:"user_id,omitempty"`
	Name        string `json:"name"`
	InitialCash string `json:"initial_cash"`
	Cash        string `json:"cash"`
	CreatedAt   string `json:"created_at"`
}

// SimOrder represents a simulation limit order.
type SimOrder struct {
	ID           string  `json:"id"`
	UserID       string  `json:"user_id,omitempty"`
	ClientKey    string  `json:"client_key"`
	AccountID    string  `json:"account_id"`
	InstrumentID string  `json:"instrument_id"`
	Side         string  `json:"side"`
	Quantity     int     `json:"quantity"`
	LimitPrice   string  `json:"limit_price"`
	StopLoss     *string `json:"stop_loss"`
	Status       string  `json:"status"`
	CreatedAt    string  `json:"created_at"`
	FilledAt     *string `json:"filled_at"`
	FillPrice    *string `json:"fill_price"`
	Fees         *string `json:"fees"`
	Cost         *string `json:"cost"`
	SourceTS     *string `json:"source_ts"`
	Reason       *string `json:"reason"`
	RulesJSON    string  `json:"rules_json"`
	FeesJSON     string  `json:"fees_json"`
}

// SimLot represents a FIFO position lot.
type SimLot struct {
	ID             string `json:"id"`
	UserID         string `json:"user_id,omitempty"`
	AccountID      string `json:"account_id"`
	InstrumentID   string `json:"instrument_id"`
	Quantity       int    `json:"quantity"`
	Cost           string `json:"cost"`
	AcquiredDay    string `json:"acquired_day"`
	SettlementDays int    `json:"settlement_days"`
}

// MatchFill records a single filled order returned by MatchOrders.
type MatchFill struct {
	ID        string  `json:"id"`
	FillPrice float64 `json:"fill_price"`
	Quantity  int     `json:"quantity"`
}

// SimEnv abstracts table scope (local single-user vs cloud user-scoped) and market lookups
// so one deterministic simulation engine powers both stockai-local and stockai-cloud.
type SimEnv struct {
	Pool        *db.Pool
	UserID      string // empty = local mode tables (accounts/orders/lots/ledger/equity_snapshots); non-empty = sim_* tables
	Fees        Fees
	BudgetLimit float64
	Now         func() time.Time
	GetItem     func(ctx context.Context, ident string) (Instrument, []string, error) // returns instrument + risk reasons
	GetBars     func(ctx context.Context, ident string, limit int) ([]Bar, error)
	FreshCheck  func(ctx context.Context, bar *Bar) []string
}

func (e *SimEnv) now() time.Time {
	if e.Now != nil {
		return e.Now().In(core.ShanghaiTZ)
	}
	return core.NowShanghai()
}

func (e *SimEnv) isCloud() bool { return e.UserID != "" }

func (e *SimEnv) tblAccounts() string {
	if e.isCloud() {
		return "sim_accounts"
	}
	return "accounts"
}
func (e *SimEnv) tblOrders() string {
	if e.isCloud() {
		return "sim_orders"
	}
	return "orders"
}
func (e *SimEnv) tblLots() string {
	if e.isCloud() {
		return "sim_lots"
	}
	return "lots"
}
func (e *SimEnv) tblLedger() string {
	if e.isCloud() {
		return "sim_ledger"
	}
	return "ledger"
}
func (e *SimEnv) tblEquity() string {
	if e.isCloud() {
		return "sim_equity"
	}
	return "equity_snapshots"
}

// CreateAccount creates a virtual account and writes the initial ledger record atomically.
func (e *SimEnv) CreateAccount(ctx context.Context, name string, initialCash float64) (SimAccount, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || len([]rune(name)) > 80 {
		return SimAccount{}, errors.New("请输入账户名称（不超过80字）")
	}
	cashDec, err := DecFloat(initialCash)
	if err != nil {
		return SimAccount{}, errors.New("请显式设置正数虚拟初始资金")
	}
	cash := Money(cashDec)
	if !cash.IsPositive() || cash.GreaterThan(decimal.NewFromInt(100000000)) {
		return SimAccount{}, errors.New("请显式设置正数虚拟初始资金")
	}
	ident := strings.ReplaceAll(uuid.NewString(), "-", "")
	ts := core.TimestampSec(e.now())
	cashStr := cash.StringFixed(2)

	err = e.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		if e.isCloud() {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO sim_accounts(id,user_id,name,initial_cash,cash,created_at) VALUES(?,?,?,?,?,?)`,
				ident, e.UserID, name, cashStr, cashStr, ts); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx,
				`INSERT INTO sim_ledger(user_id,account_id,ts,delta,balance,description) VALUES(?,?,?,?,?,?)`,
				e.UserID, ident, ts, cashStr, cashStr, "设立虚拟账户，非真实资金")
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO accounts(id,name,initial_cash,cash,created_at) VALUES(?,?,?,?,?)`,
			ident, name, cashStr, cashStr, ts); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO ledger(account_id,ts,delta,balance,description) VALUES(?,?,?,?,?)`,
			ident, ts, cashStr, cashStr, "设立虚拟账户，非真实资金")
		return err
	})
	if err != nil {
		return SimAccount{}, err
	}
	return SimAccount{
		ID:          ident,
		UserID:      e.UserID,
		Name:        name,
		InitialCash: cashStr,
		Cash:        cashStr,
		CreatedAt:   ts,
	}, nil
}

// PlaceOrder validates risk, product rules, budget, available cash/position, and inserts a pending order idempotently.
func (e *SimEnv) PlaceOrder(ctx context.Context, payload OrderInput) (SimOrder, error) {
	if err := payload.Validate(); err != nil {
		return SimOrder{}, err
	}
	limitDec, err := DecFloat(payload.LimitPrice)
	if err != nil {
		return SimOrder{}, err
	}

	// Idempotent lookup by client_key first.
	if existing, ok, err := e.findOrderByClientKey(ctx, payload.ClientKey); err != nil {
		return SimOrder{}, err
	} else if ok {
		exLimit, _ := DecString(existing.LimitPrice)
		if existing.AccountID != payload.AccountID || existing.InstrumentID != payload.InstrumentID ||
			existing.Side != payload.Side || existing.Quantity != payload.Quantity || !exLimit.Equal(limitDec) {
			return SimOrder{}, errors.New("幂等键已被不同委托使用")
		}
		return existing, nil
	}

	item, riskReasons, err := e.GetItem(ctx, payload.InstrumentID)
	if err != nil {
		return SimOrder{}, err
	}
	if payload.Side == "buy" {
		bars, err := e.GetBars(ctx, item.ID, 1)
		if err != nil {
			return SimOrder{}, err
		}
		var latest *Bar
		if len(bars) > 0 {
			latest = &bars[len(bars)-1]
		}
		reasons := append([]string{}, riskReasons...)
		if e.FreshCheck != nil {
			reasons = append(reasons, e.FreshCheck(ctx, latest)...)
		}
		if len(reasons) > 0 {
			return SimOrder{}, errors.New(strings.Join(reasons, "；"))
		}
	} else if !item.Rules.Verified {
		return SimOrder{}, errors.New("卖出前需核验产品规则")
	}

	budgetDec, err := DecFloat(e.BudgetLimit)
	if err != nil {
		return SimOrder{}, err
	}
	q := payload.Quantity
	est, err := BudgetCheck(limitDec, item.Rules, item.AssetClass, e.Fees, budgetDec, &q)
	if err != nil {
		return SimOrder{}, err
	}
	if payload.Side == "buy" && !est.WithinBudget {
		return SimOrder{}, errors.New("模拟买入总成本超过1000元预算")
	}
	var stopDec *decimal.Decimal
	if payload.StopLoss != nil {
		sd, err := DecFloat(*payload.StopLoss)
		if err != nil {
			return SimOrder{}, err
		}
		if payload.Side != "buy" || !sd.LessThan(limitDec) {
			return SimOrder{}, errors.New("止损价须低于模拟买入限价")
		}
		stopDec = &sd
	}

	estTotal, _ := DecFloat(est.Total)
	rulesRaw, _ := core.CompactJSON(item.Rules)
	feesRaw, _ := core.CompactJSON(e.Fees)
	ident := strings.ReplaceAll(uuid.NewString(), "-", "")
	ts := core.TimestampSec(e.now())
	var stopStr *string
	if stopDec != nil {
		s := stopDec.String()
		stopStr = &s
	}
	costStr := estTotal.String()
	limitStr := limitDec.String()

	err = e.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		var cashStr string
		if e.isCloud() {
			err = tx.QueryRowContext(ctx, `SELECT cash FROM sim_accounts WHERE id=? AND user_id=?`, payload.AccountID, e.UserID).Scan(&cashStr)
		} else {
			err = tx.QueryRowContext(ctx, `SELECT cash FROM accounts WHERE id=?`, payload.AccountID).Scan(&cashStr)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("虚拟账户不存在")
		}
		if err != nil {
			return err
		}
		accCash, _ := DecString(cashStr)

		if payload.Side == "buy" {
			reserved, err := e.sumCost(ctx, tx, fmt.Sprintf(`SELECT cost FROM %s WHERE account_id=? AND side='buy' AND status='pending'%s`, e.tblOrders(), e.userAnd()), payload.AccountID)
			if err != nil {
				return err
			}
			if accCash.Sub(reserved).LessThan(estTotal) {
				return errors.New("扣除其他待成交委托后虚拟现金不足")
			}
			exposure, err := e.sumCost(ctx, tx, fmt.Sprintf(`SELECT cost FROM %s WHERE account_id=? AND instrument_id=? AND quantity>0%s`, e.tblLots(), e.userAnd()), payload.AccountID, payload.InstrumentID)
			if err != nil {
				return err
			}
			reservedSym, err := e.sumCost(ctx, tx, fmt.Sprintf(`SELECT cost FROM %s WHERE account_id=? AND instrument_id=? AND side='buy' AND status='pending'%s`, e.tblOrders(), e.userAnd()), payload.AccountID, payload.InstrumentID)
			if err != nil {
				return err
			}
			if exposure.Add(reservedSym).Add(estTotal).GreaterThan(budgetDec) {
				return errors.New("同一证券持仓成本与待买委托合计超过单只含费预算")
			}
		} else {
			var qty, reserved int
			if e.isCloud() {
				_ = tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(quantity),0) FROM sim_lots WHERE account_id=? AND instrument_id=? AND user_id=?`, payload.AccountID, payload.InstrumentID, e.UserID).Scan(&qty)
				_ = tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(quantity),0) FROM sim_orders WHERE account_id=? AND instrument_id=? AND side='sell' AND status='pending' AND user_id=?`, payload.AccountID, payload.InstrumentID, e.UserID).Scan(&reserved)
			} else {
				_ = tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(quantity),0) FROM lots WHERE account_id=? AND instrument_id=?`, payload.AccountID, payload.InstrumentID).Scan(&qty)
				_ = tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(quantity),0) FROM orders WHERE account_id=? AND instrument_id=? AND side='sell' AND status='pending'`, payload.AccountID, payload.InstrumentID).Scan(&reserved)
			}
			if payload.Quantity > qty-reserved {
				return errors.New("可用持仓不足（含其他待卖委托）")
			}
		}

		if e.isCloud() {
			_, err = tx.ExecContext(ctx,
				`INSERT INTO sim_orders(id,user_id,client_key,account_id,instrument_id,side,quantity,limit_price,stop_loss,status,created_at,cost,rules_json,fees_json)
				 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				ident, e.UserID, payload.ClientKey, payload.AccountID, payload.InstrumentID, payload.Side,
				payload.Quantity, limitStr, stopStr, "pending", ts, costStr, string(rulesRaw), string(feesRaw))
		} else {
			_, err = tx.ExecContext(ctx,
				`INSERT INTO orders(id,client_key,account_id,instrument_id,side,quantity,limit_price,stop_loss,status,created_at,cost,rules_json,fees_json)
				 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				ident, payload.ClientKey, payload.AccountID, payload.InstrumentID, payload.Side,
				payload.Quantity, limitStr, stopStr, "pending", ts, costStr, string(rulesRaw), string(feesRaw))
		}
		return err
	})
	if err != nil {
		return SimOrder{}, err
	}
	return SimOrder{
		ID:           ident,
		UserID:       e.UserID,
		ClientKey:    payload.ClientKey,
		AccountID:    payload.AccountID,
		InstrumentID: payload.InstrumentID,
		Side:         payload.Side,
		Quantity:     payload.Quantity,
		LimitPrice:   limitStr,
		StopLoss:     stopStr,
		Status:       "pending",
		CreatedAt:    ts,
		Cost:         &costStr,
		RulesJSON:    string(rulesRaw),
		FeesJSON:     string(feesRaw),
	}, nil
}

// MatchOrders matches all pending orders against subsequent completed daily bars atomically.
func (e *SimEnv) MatchOrders(ctx context.Context) ([]MatchFill, error) {
	pending, err := e.listPendingOrders(ctx)
	if err != nil {
		return nil, err
	}
	fills := make([]MatchFill, 0)
	nowT := e.now()
	one := decimal.NewFromInt(1)
	hardCap := decimal.NewFromInt(1000)
	budgetDec, _ := DecFloat(e.BudgetLimit)
	if hardCap.LessThan(budgetDec) {
		budgetDec = hardCap
	}

	for _, queued := range pending {
		item, riskReasons, err := e.GetItem(ctx, queued.InstrumentID)
		if err != nil {
			continue
		}
		bars, err := e.GetBars(ctx, item.ID, 2000)
		if err != nil || len(bars) == 0 {
			continue
		}
		createdAt, err := core.ParseISO8601(queued.CreatedAt, core.ShanghaiTZ)
		if err != nil {
			continue
		}

		for i, bar := range bars {
			barT, err := core.ParseISO8601(bar.TS, core.ShanghaiTZ)
			if err != nil {
				continue
			}
			barLocal := barT.In(core.ShanghaiTZ)
			openTime := time.Date(barLocal.Year(), barLocal.Month(), barLocal.Day(), 9, 30, 0, 0, core.ShanghaiTZ)
			if !openTime.After(createdAt) || barLocal.After(nowT) {
				continue
			}
			if bar.Quality != "valid" || bar.Adjustment != "none" || bar.Volume <= 0 {
				continue
			}
			if queued.Side == "buy" {
				latest := &bars[len(bars)-1]
				stale := false
				if e.FreshCheck != nil && len(e.FreshCheck(ctx, latest)) > 0 {
					stale = true
				}
				if len(riskReasons) > 0 || stale {
					_ = e.rejectPending(ctx, queued.ID, "成交时风险复核未通过")
					break
				}
			}
			var savedRules Rules
			if err := json.Unmarshal([]byte(queued.RulesJSON), &savedRules); err != nil || savedRules != item.Rules {
				_ = e.rejectPending(ctx, queued.ID, "产品规则已变更，请按新规则重新委托")
				break
			}
			var feeCfg Fees
			if err := json.Unmarshal([]byte(queued.FeesJSON), &feeCfg); err != nil {
				continue
			}
			raw, err := DecFloat(bar.Open)
			if err != nil {
				continue
			}
			limit, err := DecString(queued.LimitPrice)
			if err != nil {
				continue
			}
			if (queued.Side == "buy" && raw.GreaterThan(limit)) || (queued.Side == "sell" && raw.LessThan(limit)) {
				continue
			}
			tick, err := DecString(savedRules.PriceTick)
			if err != nil {
				continue
			}
			price, err := ExecutablePrice(raw, queued.Side, tick, feeCfg.SlippageBps)
			if err != nil {
				continue
			}
			lowDec, _ := DecFloat(bar.Low)
			highDec, _ := DecFloat(bar.High)
			if (queued.Side == "buy" && price.GreaterThan(limit)) || (queued.Side == "sell" && price.LessThan(limit)) ||
				price.LessThan(lowDec) || price.GreaterThan(highDec) {
				continue
			}
			if i == 0 {
				continue
			}
			var prev decimal.Decimal
			if bar.Metadata.ReferencePrice != nil {
				prev, _ = DecFloat(*bar.Metadata.ReferencePrice)
			} else {
				prev, _ = DecFloat(bars[i-1].Close)
			}
			span, _ := DecFloat(savedRules.LimitPct)
			upper := prev.Mul(one.Add(span)).Div(tick).Round(0).Mul(tick)
			lower := prev.Mul(one.Sub(span)).Div(tick).Round(0).Mul(tick)
			if (queued.Side == "buy" && !raw.LessThan(upper)) || (queued.Side == "sell" && !raw.GreaterThan(lower)) {
				continue
			}

			filled := false
			rejected := false
			err = e.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
				var curStatus string
				if e.isCloud() {
					err := tx.QueryRowContext(ctx, `SELECT status FROM sim_orders WHERE id=? AND user_id=?`, queued.ID, e.UserID).Scan(&curStatus)
					if err != nil || curStatus != "pending" {
						return nil
					}
				} else {
					err := tx.QueryRowContext(ctx, `SELECT status FROM orders WHERE id=?`, queued.ID).Scan(&curStatus)
					if err != nil || curStatus != "pending" {
						return nil
					}
				}
				var cashStr string
				if e.isCloud() {
					if err := tx.QueryRowContext(ctx, `SELECT cash FROM sim_accounts WHERE id=? AND user_id=?`, queued.AccountID, e.UserID).Scan(&cashStr); err != nil {
						return err
					}
				} else {
					if err := tx.QueryRowContext(ctx, `SELECT cash FROM accounts WHERE id=?`, queued.AccountID).Scan(&cashStr); err != nil {
						return err
					}
				}
				accCash, _ := DecString(cashStr)
				_, feeDec, err := TransactionFees(price, queued.Quantity, item.AssetClass, queued.Side, feeCfg, one)
				if err != nil {
					return err
				}
				gross := Money(price.Mul(decimal.NewFromInt(int64(queued.Quantity))))
				var delta decimal.Decimal
				barDay := bar.TS[:10]

				if queued.Side == "buy" {
					total := Money(gross.Add(feeDec))
					exposure, err := e.sumCost(ctx, tx, fmt.Sprintf(`SELECT cost FROM %s WHERE account_id=? AND instrument_id=? AND quantity>0%s`, e.tblLots(), e.userAnd()), queued.AccountID, item.ID)
					if err != nil {
						return err
					}
					if exposure.Add(total).GreaterThan(budgetDec) || total.GreaterThan(accCash) {
						_, err := tx.ExecContext(ctx, fmt.Sprintf(`UPDATE %s SET status='rejected',reason='成交预算或现金不足' WHERE id=?`, e.tblOrders()), queued.ID)
						rejected = true
						return err
					}
					delta = total.Neg()
					if e.isCloud() {
						_, err = tx.ExecContext(ctx,
							`INSERT INTO sim_lots(id,user_id,account_id,instrument_id,quantity,cost,acquired_day,settlement_days) VALUES(?,?,?,?,?,?,?,?)`,
							queued.ID, e.UserID, queued.AccountID, item.ID, queued.Quantity, total.StringFixed(2), barDay, savedRules.SettlementDays)
					} else {
						_, err = tx.ExecContext(ctx,
							`INSERT INTO lots(id,account_id,instrument_id,quantity,cost,acquired_day,settlement_days) VALUES(?,?,?,?,?,?,?)`,
							queued.ID, queued.AccountID, item.ID, queued.Quantity, total.StringFixed(2), barDay, savedRules.SettlementDays)
					}
					if err != nil {
						return err
					}
				} else {
					lots, err := e.listSettledLots(ctx, tx, queued.AccountID, item.ID, barDay)
					if err != nil {
						return err
					}
					avail := 0
					for _, l := range lots {
						avail += l.Quantity
					}
					if avail < queued.Quantity {
						return nil
					}
					rem := queued.Quantity
					for _, l := range lots {
						take := rem
						if l.Quantity < take {
							take = l.Quantity
						}
						remain := l.Quantity - take
						lotCost, _ := DecString(l.Cost)
						newCost := Money(lotCost.Mul(decimal.NewFromInt(int64(remain))).Div(decimal.NewFromInt(int64(l.Quantity))))
						if _, err := tx.ExecContext(ctx, fmt.Sprintf(`UPDATE %s SET quantity=?,cost=? WHERE id=?`, e.tblLots()), remain, newCost.StringFixed(2), l.ID); err != nil {
							return err
						}
						rem -= take
						if rem == 0 {
							break
						}
					}
					delta = Money(gross.Sub(feeDec))
				}

				balance := Money(accCash.Add(delta))
				if _, err := tx.ExecContext(ctx, fmt.Sprintf(`UPDATE %s SET cash=? WHERE id=?`, e.tblAccounts()), balance.StringFixed(2), queued.AccountID); err != nil {
					return err
				}
				if e.isCloud() {
					_, err = tx.ExecContext(ctx,
						`INSERT INTO sim_ledger(user_id,account_id,order_id,ts,delta,balance,description) VALUES(?,?,?,?,?,?,?)`,
						e.UserID, queued.AccountID, queued.ID, bar.TS, delta.StringFixed(2), balance.StringFixed(2), "模拟"+queued.Side)
				} else {
					_, err = tx.ExecContext(ctx,
						`INSERT INTO ledger(account_id,order_id,ts,delta,balance,description) VALUES(?,?,?,?,?,?)`,
						queued.AccountID, queued.ID, bar.TS, delta.StringFixed(2), balance.StringFixed(2), "模拟"+queued.Side)
				}
				if err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx,
					fmt.Sprintf(`UPDATE %s SET status='filled',filled_at=?,fill_price=?,fees=?,source_ts=?,reason=NULL WHERE id=?`, e.tblOrders()),
					bar.TS, price.String(), feeDec.String(), bar.TS, queued.ID)
				if err != nil {
					return err
				}
				filled = true
				fills = append(fills, MatchFill{ID: queued.ID, FillPrice: decToFloat(price), Quantity: queued.Quantity})
				return nil
			})
			if err != nil {
				return fills, err
			}
			if filled || rejected {
				break
			}
		}
	}
	return fills, nil
}

// SnapshotEquity computes and persists current equity snapshots for all accounts in scope.
func (e *SimEnv) SnapshotEquity(ctx context.Context) error {
	var rows *sql.Rows
	var err error
	if e.isCloud() {
		rows, err = e.Pool.ReadDB.QueryContext(ctx, `SELECT id,cash FROM sim_accounts WHERE user_id=?`, e.UserID)
	} else {
		rows, err = e.Pool.ReadDB.QueryContext(ctx, `SELECT id,cash FROM accounts`)
	}
	if err != nil {
		return err
	}
	type accRow struct{ id, cash string }
	var accounts []accRow
	for rows.Next() {
		var a accRow
		if err := rows.Scan(&a.id, &a.cash); err != nil {
			_ = rows.Close()
			return err
		}
		accounts = append(accounts, a)
	}
	_ = rows.Close()

	ts := core.TimestampSec(e.now())
	for _, a := range accounts {
		val, _ := DecString(a.cash)
		var lRows *sql.Rows
		if e.isCloud() {
			lRows, err = e.Pool.ReadDB.QueryContext(ctx, `SELECT instrument_id,quantity,cost FROM sim_lots WHERE account_id=? AND user_id=? AND quantity>0`, a.id, e.UserID)
		} else {
			lRows, err = e.Pool.ReadDB.QueryContext(ctx, `SELECT instrument_id,quantity,cost FROM lots WHERE account_id=? AND quantity>0`, a.id)
		}
		if err != nil {
			return err
		}
		for lRows.Next() {
			var ident, costStr string
			var qty int
			if err := lRows.Scan(&ident, &qty, &costStr); err != nil {
				_ = lRows.Close()
				return err
			}
			bars, _ := e.GetBars(ctx, ident, 1)
			if len(bars) > 0 {
				closeDec, _ := DecFloat(bars[len(bars)-1].Close)
				val = val.Add(closeDec.Mul(decimal.NewFromInt(int64(qty))))
			} else {
				cDec, _ := DecString(costStr)
				val = val.Add(cDec)
			}
		}
		_ = lRows.Close()

		eqStr := Money(val).StringFixed(2)
		err = e.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
			if e.isCloud() {
				_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO sim_equity(account_id,user_id,ts,equity) VALUES(?,?,?,?)`, a.id, e.UserID, ts, eqStr)
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO equity_snapshots(account_id,ts,equity) VALUES(?,?,?)`, a.id, ts, eqStr)
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (e *SimEnv) userAnd() string {
	if e.isCloud() {
		return " AND user_id=?"
	}
	return ""
}

func (e *SimEnv) sumCost(ctx context.Context, tx *sql.Tx, query string, args ...any) (decimal.Decimal, error) {
	if e.isCloud() {
		args = append(args, e.UserID)
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return decimal.Zero, err
	}
	defer rows.Close()
	total := decimal.Zero
	for rows.Next() {
		var s sql.NullString
		if err := rows.Scan(&s); err != nil {
			return decimal.Zero, err
		}
		if s.Valid && s.String != "" {
			d, err := DecString(s.String)
			if err == nil {
				total = total.Add(d)
			}
		}
	}
	return total, rows.Err()
}

func (e *SimEnv) findOrderByClientKey(ctx context.Context, key string) (SimOrder, bool, error) {
	var row *sql.Row
	if e.isCloud() {
		row = e.Pool.ReadDB.QueryRowContext(ctx,
			`SELECT id,client_key,account_id,instrument_id,side,quantity,limit_price,stop_loss,status,created_at,filled_at,fill_price,fees,cost,source_ts,reason,rules_json,fees_json
			 FROM sim_orders WHERE user_id=? AND client_key=?`, e.UserID, key)
	} else {
		row = e.Pool.ReadDB.QueryRowContext(ctx,
			`SELECT id,client_key,account_id,instrument_id,side,quantity,limit_price,stop_loss,status,created_at,filled_at,fill_price,fees,cost,source_ts,reason,rules_json,fees_json
			 FROM orders WHERE client_key=?`, key)
	}
	var o SimOrder
	err := row.Scan(&o.ID, &o.ClientKey, &o.AccountID, &o.InstrumentID, &o.Side, &o.Quantity,
		&o.LimitPrice, &o.StopLoss, &o.Status, &o.CreatedAt, &o.FilledAt, &o.FillPrice,
		&o.Fees, &o.Cost, &o.SourceTS, &o.Reason, &o.RulesJSON, &o.FeesJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return SimOrder{}, false, nil
	}
	if err != nil {
		return SimOrder{}, false, err
	}
	o.UserID = e.UserID
	return o, true, nil
}

func (e *SimEnv) listPendingOrders(ctx context.Context) ([]SimOrder, error) {
	var rows *sql.Rows
	var err error
	if e.isCloud() {
		rows, err = e.Pool.ReadDB.QueryContext(ctx,
			`SELECT id,client_key,account_id,instrument_id,side,quantity,limit_price,stop_loss,status,created_at,filled_at,fill_price,fees,cost,source_ts,reason,rules_json,fees_json
			 FROM sim_orders WHERE user_id=? AND status='pending' ORDER BY created_at,id`, e.UserID)
	} else {
		rows, err = e.Pool.ReadDB.QueryContext(ctx,
			`SELECT id,client_key,account_id,instrument_id,side,quantity,limit_price,stop_loss,status,created_at,filled_at,fill_price,fees,cost,source_ts,reason,rules_json,fees_json
			 FROM orders WHERE status='pending' ORDER BY created_at,id`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SimOrder, 0)
	for rows.Next() {
		var o SimOrder
		if err := rows.Scan(&o.ID, &o.ClientKey, &o.AccountID, &o.InstrumentID, &o.Side, &o.Quantity,
			&o.LimitPrice, &o.StopLoss, &o.Status, &o.CreatedAt, &o.FilledAt, &o.FillPrice,
			&o.Fees, &o.Cost, &o.SourceTS, &o.Reason, &o.RulesJSON, &o.FeesJSON); err != nil {
			return nil, err
		}
		o.UserID = e.UserID
		out = append(out, o)
	}
	return out, rows.Err()
}

func (e *SimEnv) listSettledLots(ctx context.Context, tx *sql.Tx, accountID, instrumentID, barDay string) ([]SimLot, error) {
	var rows *sql.Rows
	var err error
	if e.isCloud() {
		rows, err = tx.QueryContext(ctx,
			`SELECT id,account_id,instrument_id,quantity,cost,acquired_day,settlement_days
			 FROM sim_lots WHERE user_id=? AND account_id=? AND instrument_id=? AND quantity>0 ORDER BY acquired_day,id`,
			e.UserID, accountID, instrumentID)
	} else {
		rows, err = tx.QueryContext(ctx,
			`SELECT id,account_id,instrument_id,quantity,cost,acquired_day,settlement_days
			 FROM lots WHERE account_id=? AND instrument_id=? AND quantity>0 ORDER BY acquired_day,id`,
			accountID, instrumentID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SimLot, 0)
	for rows.Next() {
		var l SimLot
		if err := rows.Scan(&l.ID, &l.AccountID, &l.InstrumentID, &l.Quantity, &l.Cost, &l.AcquiredDay, &l.SettlementDays); err != nil {
			return nil, err
		}
		if l.SettlementDays == 0 || l.AcquiredDay < barDay {
			out = append(out, l)
		}
	}
	return out, rows.Err()
}

func (e *SimEnv) rejectPending(ctx context.Context, id, reason string) error {
	return e.Pool.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			fmt.Sprintf(`UPDATE %s SET status='rejected',reason=? WHERE id=? AND status='pending'`, e.tblOrders()),
			reason, id)
		return err
	})
}
