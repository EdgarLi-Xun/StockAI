package local

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/EdgarLi-Xun/StockAI/go/internal/engine"
)

func doLocalReq(t *testing.T, method, url, token string, body any, extraHeaders map[string]string) (*http.Response, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("HTTP %s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, raw
}

func decodeLocalMap(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := core.DecodeJSONUseNumber(raw, &out); err != nil {
		t.Fatalf("decode JSON %q: %v", string(raw), err)
	}
	return out
}

func TestLocalServerFullBlackBoxWorkflow(t *testing.T) {
	srvInst, err := NewServer(Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srvInst.Close()
	srvInst.Now = func() time.Time { return time.Date(2026, 5, 6, 16, 0, 0, 0, core.ShanghaiTZ) }

	ts := httptest.NewServer(srvInst)
	defer ts.Close()

	// 1. Public health + session bootstrap
	resp, raw := doLocalReq(t, "GET", ts.URL+"/api/health", "", nil, nil)
	if resp.StatusCode != 200 || decodeLocalMap(t, raw)["mode"] != "simulation-only" {
		t.Fatalf("health failed: %d %s", resp.StatusCode, raw)
	}
	resp, raw = doLocalReq(t, "GET", ts.URL+"/api/session", "", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("session failed: %d %s", resp.StatusCode, raw)
	}
	adminTok := decodeLocalMap(t, raw)["token"].(string)

	// Unauthenticated protected endpoint -> 401; cross-site header -> 403
	resp, _ = doLocalReq(t, "GET", ts.URL+"/api/dashboard", "", nil, nil)
	if resp.StatusCode != 401 {
		t.Fatalf("expected 401 without token, got %d", resp.StatusCode)
	}
	resp, _ = doLocalReq(t, "GET", ts.URL+"/api/dashboard", adminTok, nil, map[string]string{"Sec-Fetch-Site": "cross-site"})
	if resp.StatusCode != 403 {
		t.Fatalf("expected 403 on cross-site request, got %d", resp.StatusCode)
	}

	// Reader password + read-only guard enforcement
	resp, _ = doLocalReq(t, "POST", ts.URL+"/api/security/password", adminTok, map[string]any{"password": "Reader-Pass-2026!", "role": "reader"}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("set reader password failed: %d", resp.StatusCode)
	}
	resp, raw = doLocalReq(t, "POST", ts.URL+"/api/login", "", map[string]any{"password": "Reader-Pass-2026!", "role": "reader"}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("reader login failed: %d %s", resp.StatusCode, raw)
	}
	readerTok := decodeLocalMap(t, raw)["token"].(string)
	resp, _ = doLocalReq(t, "POST", ts.URL+"/api/watchlist", readerTok, map[string]any{"symbol": "600000", "market": "SH"}, nil)
	if resp.StatusCode != 403 {
		t.Fatalf("expected reader POST to be blocked with 403, got %d", resp.StatusCode)
	}
	resp, _ = doLocalReq(t, "GET", ts.URL+"/api/backups", readerTok, nil, nil)
	if resp.StatusCode != 403 {
		t.Fatalf("expected reader backup GET to be blocked with 403, got %d", resp.StatusCode)
	}

	// 2. Add + Patch + Verify instrument
	resp, raw = doLocalReq(t, "POST", ts.URL+"/api/watchlist", adminTok, map[string]any{
		"symbol": "600000", "market": "SH", "name": "浦发银行", "asset_class": "stock", "group_name": "核心观察",
	}, nil)
	if resp.StatusCode != 200 || decodeLocalMap(t, raw)["id"] != "SH:600000" {
		t.Fatalf("add watchlist failed: %d %s", resp.StatusCode, raw)
	}
	resp, _ = doLocalReq(t, "PATCH", ts.URL+"/api/instruments/SH:600000", adminTok, map[string]any{"pinned": true, "group_name": "银行"}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("patch instrument failed: %d", resp.StatusCode)
	}
	resp, _ = doLocalReq(t, "POST", ts.URL+"/api/instruments/SH:600000/verify", adminTok, map[string]any{
		"status": "active", "risk_flag": "clear",
		"evidence": map[string]any{
			"listing_url":      "https://www.sse.com.cn/assortment/stock/list/share/",
			"status_url":       "https://www.sse.com.cn/disclosure/dealinstruc/suspension/stock/",
			"announcement_url": "https://www.cninfo.com.cn/new/disclosure",
			"review_note":      "官方核验正常交易",
		},
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("verify instrument failed: %d", resp.StatusCode)
	}

	// Seed trading calendar & import 45 daily bars (enough for fast=5, slow=15 backtest)
	bars := make([]engine.Bar, 0, 45)
	day := time.Date(2026, 3, 2, 15, 0, 0, 0, core.ShanghaiTZ)
	price := 5.0
	_ = srvInst.Pool.WriteTx(context.Background(), func(tx *sql.Tx) error {
		for len(bars) < 45 {
			if day.Weekday() == time.Saturday || day.Weekday() == time.Sunday {
				day = day.AddDate(0, 0, 1)
				continue
			}
			dStr := day.Format("2006-01-02")
			_, _ = tx.Exec(`INSERT OR IGNORE INTO calendar VALUES(?,?,?)`, dStr, "test", "2026-05-06T16:00:00+08:00")
			o := price
			c := price + 0.05
			if len(bars)%9 >= 5 {
				c = price - 0.06
			}
			if c < 2.0 {
				c = 2.0
			}
			h := o
			if c > h {
				h = c
			}
			l := o
			if c < l {
				l = c
			}
			bars = append(bars, engine.Bar{
				TS: dStr + "T15:00:00+08:00", Open: o, High: h + 0.05, Low: l - 0.05, Close: c,
				Volume: 100000, Adjustment: "none", Source: "test", SourceURL: "https://www.sse.com.cn/",
				FetchedAt: "2026-05-06T16:00:00+08:00", Quality: "valid",
			})
			price = c
			day = day.AddDate(0, 0, 1)
		}
		_, _ = tx.Exec(`INSERT OR IGNORE INTO calendar VALUES('2026-05-06','test','2026-05-06T16:00:00+08:00')`)
		return nil
	})
	// Align last bar date to 2026-05-06 so freshness passes.
	bars[len(bars)-1].TS = "2026-05-06T15:00:00+08:00"
	resp, raw = doLocalReq(t, "POST", ts.URL+"/api/instruments/SH:600000/bars/import", adminTok, map[string]any{"timeframe": "1d", "bars": bars}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("import bars failed: %d %s", resp.StatusCode, raw)
	}

	// Weekly resample & detail check
	resp, raw = doLocalReq(t, "GET", ts.URL+"/api/instruments/SH:600000?timeframe=1w", adminTok, nil, nil)
	if resp.StatusCode != 200 || len(decodeLocalMap(t, raw)["bars"].([]any)) == 0 {
		t.Fatalf("weekly detail failed: %d %s", resp.StatusCode, raw)
	}

	// 3. Budget check + Backtest create + reproduce
	resp, raw = doLocalReq(t, "POST", ts.URL+"/api/budget", adminTok, map[string]any{"instrument_id": "SH:600000", "price": 5.0}, nil)
	if resp.StatusCode != 200 || decodeLocalMap(t, raw)["eligible"] != true {
		t.Fatalf("budget check failed: %d %s", resp.StatusCode, raw)
	}

	resp, raw = doLocalReq(t, "POST", ts.URL+"/api/backtests", adminTok, map[string]any{
		"instrument_id": "SH:600000", "initial_cash": 10000, "fast": 5, "slow": 15, "train_ratio": 0.7, "stop_loss_pct": 0.05, "strict": false,
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("create backtest failed: %d %s", resp.StatusCode, raw)
	}
	btID := decodeLocalMap(t, raw)["id"].(string)
	resp, raw = doLocalReq(t, "POST", ts.URL+"/api/backtests/"+btID+"/reproduce", adminTok, nil, nil)
	if resp.StatusCode != 200 || decodeLocalMap(t, raw)["identical"] != true {
		t.Fatalf("reproduce backtest failed: %d %s", resp.StatusCode, raw)
	}

	// 4. Simulation account + order + cancel + price rule lifecycle
	resp, raw = doLocalReq(t, "POST", ts.URL+"/api/accounts", adminTok, map[string]any{"name": "测试账户", "initial_cash": 10000}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("create account failed: %d %s", resp.StatusCode, raw)
	}
	accID := decodeLocalMap(t, raw)["id"].(string)
	resp, raw = doLocalReq(t, "POST", ts.URL+"/api/orders", adminTok, map[string]any{
		"client_key": "local_order_0001", "account_id": accID, "instrument_id": "SH:600000",
		"side": "buy", "quantity": 100, "limit_price": 5.0,
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("place order failed: %d %s", resp.StatusCode, raw)
	}
	ordID := decodeLocalMap(t, raw)["id"].(string)
	resp, _ = doLocalReq(t, "POST", ts.URL+"/api/orders/"+ordID+"/cancel", adminTok, nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("cancel order failed: %d", resp.StatusCode)
	}
	resp, raw = doLocalReq(t, "POST", ts.URL+"/api/simulation/rules", adminTok, map[string]any{
		"account_id": accID, "instrument_id": "SH:600000", "kind": "close_at_or_below",
		"trigger_price": "4.90", "limit_price": "4.95", "quantity": 100,
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("create price rule failed: %d %s", resp.StatusCode, raw)
	}
	ruleID := decodeLocalMap(t, raw)["id"].(string)
	resp, _ = doLocalReq(t, "POST", fmt.Sprintf("%s/api/simulation/rules/%s/pause", ts.URL, ruleID), adminTok, nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("pause rule failed: %d", resp.StatusCode)
	}
	resp, _ = doLocalReq(t, "POST", fmt.Sprintf("%s/api/simulation/rules/%s/stop", ts.URL, ruleID), adminTok, map[string]any{"cancel_pending": true}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("stop rule failed: %d", resp.StatusCode)
	}

	// 5. Ideas + Settings guard + ZIP Backup & Restore
	resp, _ = doLocalReq(t, "POST", ts.URL+"/api/ideas", adminTok, map[string]any{"instrument_id": "BTCUSDT", "sentence": "bad"}, nil)
	if resp.StatusCode != 400 {
		t.Fatalf("expected crypto idea rejected with 400, got %d", resp.StatusCode)
	}
	resp, raw = doLocalReq(t, "POST", ts.URL+"/api/ideas", adminTok, map[string]any{"instrument_id": "SH:600000", "sentence": "观察股息率与低估值"}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("create idea failed: %d %s", resp.StatusCode, raw)
	}

	// Backup create -> list -> restore
	resp, raw = doLocalReq(t, "POST", ts.URL+"/api/backups", adminTok, nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("create backup failed: %d %s", resp.StatusCode, raw)
	}
	bkID := decodeLocalMap(t, raw)["id"].(string)
	resp, raw = doLocalReq(t, "POST", ts.URL+"/api/backups/"+bkID+"/restore", adminTok, map[string]any{"confirmation": "恢复备份"}, nil)
	if resp.StatusCode != 200 || decodeLocalMap(t, raw)["restored"] != true {
		t.Fatalf("restore backup failed: %d %s", resp.StatusCode, raw)
	}

	// Dashboard summary works after restore
	resp, raw = doLocalReq(t, "GET", ts.URL+"/api/dashboard", adminTok, nil, nil)
	if resp.StatusCode != 200 || decodeLocalMap(t, raw)["version"] != LocalVersion {
		t.Fatalf("dashboard after restore failed: %d %s", resp.StatusCode, raw)
	}
}
