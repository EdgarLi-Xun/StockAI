package collectors

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/EdgarLi-Xun/StockAI/go/internal/db"
	"github.com/EdgarLi-Xun/StockAI/go/internal/engine"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/transform"
)

func TestParseTSAndNormalizeBars(t *testing.T) {
	// CN daily -> 15:00+08:00
	tsCN, err := ParseTS("2026-05-06", true, "CN")
	if err != nil || tsCN != "2026-05-06T15:00:00+08:00" {
		t.Fatalf("CN daily mismatch: err=%v ts=%q", err, tsCN)
	}
	// HK daily -> 16:00+08:00
	tsHK, err := ParseTS("2026-05-06", true, "HK")
	if err != nil || tsHK != "2026-05-06T16:00:00+08:00" {
		t.Fatalf("HK daily mismatch: err=%v ts=%q", err, tsHK)
	}
	// US summer time (EDT, UTC-4): 16:00 EDT = next day 04:00+08:00
	tsUS, err := ParseTS("2026-05-06", true, "US")
	if err != nil || tsUS != "2026-05-07T04:00:00+08:00" {
		t.Fatalf("US summer daily mismatch: err=%v ts=%q", err, tsUS)
	}
	// US winter time (EST, UTC-5): 16:00 EST = next day 05:00+08:00
	tsUSWin, err := ParseTS("2026-01-15", true, "US")
	if err != nil || tsUSWin != "2026-01-16T05:00:00+08:00" {
		t.Fatalf("US winter daily mismatch: err=%v ts=%q", err, tsUSWin)
	}

	nowT := time.Date(2026, 5, 6, 16, 0, 0, 0, core.ShanghaiTZ)
	bars, err := NormalizeBars([]RawRow{
		{"日期": "2026-05-06", "开盘": 10.0, "最高": 10.5, "最低": 9.8, "收盘": 10.2, "成交量": 500, "成交额": 510000},
		{"日期": "2026-05-05", "开盘": 9.8, "最高": 10.1, "最低": 9.7, "收盘": 10.0, "成交量": 400},
		{"日期": "2026-05-07", "开盘": 10.2, "最高": 10.6, "最低": 10.1, "收盘": 10.5, "成交量": 300}, // future bar dropped
	}, "东方财富", "https://quote.eastmoney.com/sh600000.html", "1d", "lot", "CN", nowT)
	if err != nil {
		t.Fatalf("NormalizeBars: %v", err)
	}
	if len(bars) != 2 || bars[0].TS != "2026-05-05T15:00:00+08:00" || bars[1].Volume != 50000 {
		t.Fatalf("unexpected normalized bars: %+v", bars)
	}

	// OHLC conflict must fail.
	if _, err := NormalizeBars([]RawRow{
		{"日期": "2026-05-05", "开盘": 10.0, "最高": 9.5, "最低": 9.8, "收盘": 10.0, "成交量": 100},
	}, "src", "https://example.com", "1d", "lot", "CN", nowT); err == nil {
		t.Fatal("expected OHLC conflict error")
	}
}

func TestNativeCollectorsWithMockUpstreams(t *testing.T) {
	mux := http.NewServeMux()
	// 1. SSE suspensions
	mux.HandleFunc("/sse", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"result": []map[string]any{
				{"productCode": "600000", "startStopDate": "2026-05-06", "endStopDate": "2026-05-06", "type": "LSTP", "controlType": "TR", "stopTime": "AM"},
			},
			"pageHelp": map[string]any{"pageCount": 1},
		})
	})
	// 2. CNINFO stock list + announcements + PDF attachment
	mux.HandleFunc("/new/data/szse_stock.json", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"stockList": []map[string]any{{"code": "600000", "orgId": "gssh0600000"}},
		})
	})
	mux.HandleFunc("/new/hisAnnouncement/query", func(w http.ResponseWriter, r *http.Request) {
		pubMs := time.Date(2026, 5, 5, 18, 0, 0, 0, core.ShanghaiTZ).UnixMilli()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"totalAnnouncement": 1,
			"announcements": []map[string]any{{
				"secCode":           "600000",
				"orgId":             "gssh0600000",
				"announcementTitle": "关于股票停牌公告&amp;提示",
				"announcementId":    "123456789",
				"announcementTime":  pubMs,
				"adjunctUrl":        "finalpage/2026-05-05/123456789.PDF",
			}},
		})
	})
	mux.HandleFunc("/finalpage/2026-05-05/123456789.PDF", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("%PDF-1.4\nfake-body"))
	})
	// 3. BLS CPI
	mux.HandleFunc("/bls", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "REQUEST_SUCCEEDED",
			"Results": map[string]any{
				"series": []map[string]any{{
					"seriesID": BLSCPISeries,
					"data": []map[string]any{
						{"year": "2026", "period": "M03", "value": "312.5"},
						{"year": "2026", "period": "M04", "value": "313.2"},
					},
				}},
			},
		})
	})
	// 4. Sina domestic metals in GB18030
	mux.HandleFunc("/sina-hq/", func(w http.ResponseWriter, r *http.Request) {
		utf8Text := `var hq_str_nf_AU0="黄金连续,145500,0,0,0,0,0,0,582.40,0,0,0,0,0,0,0,0,2026-05-06,0";` + "\n"
		gbkBytes, _, _ := transform.Bytes(simplifiedchinese.GB18030.NewEncoder(), []byte(utf8Text))
		_, _ = w.Write(gbkBytes)
	})
	// 5. EastMoney K-line + Spot + Fund Estimate + Fund NAV + Fund Names
	mux.HandleFunc("/em-kline", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"klines": []string{
					"2026-05-05,10.00,10.20,10.30,9.95,1200,1224000",
					"2026-05-06,10.25,10.50,10.60,10.10,1500,1575000",
				},
			},
		})
	})
	mux.HandleFunc("/em-spot", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"diff": []map[string]any{
					{"f12": "600000", "f13": 1, "f14": "浦发银行", "f2": 10.66, "f3": 1.52, "f5": 9999, "f15": 10.7, "f16": 10.4, "f17": 10.5, "f18": 10.5, "f124": 1778052600},
				},
			},
		})
	})
	mux.HandleFunc("/fund-gz/000001.js", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`jsonpgz({"fundcode":"000001","dwjz":"1.2345","gsz":"1.2456","gszzl":"0.90","gztime":"2026-05-06 14:55"});`))
	})
	mux.HandleFunc("/em-fund-nav", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Data": map[string]any{
				"LSJZList": []map[string]any{{"FSRQ": "2026-05-06", "DWJZ": "1.2450"}},
			},
		})
	})
	mux.HandleFunc("/fund-list.js", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`var r = [["518880","HAGETF","华安黄金ETF","ETF-场内","HAGETF"]];`))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	native := NewNativeClient(srv.Client())
	native.Endpoints = Endpoints{
		SSESoaURL:      srv.URL + "/sse",
		CNInfoBase:     srv.URL,
		CNInfoStatic:   srv.URL,
		BLSCPIURL:      srv.URL + "/bls",
		SinaHQBase:     srv.URL + "/sina-hq",
		EastMoneyKLine: srv.URL + "/em-kline",
		EastMoneySpot:  srv.URL + "/em-spot",
		EastMoneyFund:  srv.URL + "/em-fund-nav",
		FundListJSURL:  srv.URL + "/fund-list.js",
		FundEstimate:   srv.URL + "/fund-gz",
	}
	native.ExtractPDF = func(pdfBytes []byte) (string, error) {
		return "证券代码：600000 本公司A股股票自2026年5月6日开市起停牌一天。", nil
	}

	ctx := context.Background()

	// Verify SSE, CNINFO + PDF events, BLS CPI, Sina GBK metals, EastMoney KLine, Fund names & NAV.
	if rows, err := native.Collect(ctx, "sse_suspensions", map[string]any{"start": "20260406", "end": "20260506"}); err != nil || len(rows) != 1 {
		t.Fatalf("sse_suspensions failed: err=%v rows=%+v", err, rows)
	}
	annRows, err := native.Collect(ctx, "announcements", map[string]any{"symbol": "600000", "asset_class": "stock", "start": "20260406", "end": "20260506"})
	if err != nil || len(annRows) != 1 {
		t.Fatalf("announcements failed: err=%v rows=%+v", err, annRows)
	}
	if annRows[0]["公告标题"] != "关于股票停牌公告&提示" {
		t.Fatalf("html unescape failed: %v", annRows[0]["公告标题"])
	}
	if evs, ok := annRows[0]["trading_events"].([]engine.TradingStatusEvent); !ok || len(evs) != 1 || evs[0].Status != "suspended" {
		t.Fatalf("expected parsed PDF trading event, got %+v", annRows[0]["trading_events"])
	}
	if rows, err := native.Collect(ctx, "macro_cpi_bls", nil); err != nil || len(rows) != 2 {
		t.Fatalf("macro_cpi_bls failed: err=%v rows=%+v", err, rows)
	}
	if rows, err := native.Collect(ctx, "domestic_metals", nil); err != nil || len(rows) != 1 || rows[0]["名称"] != "黄金连续" {
		t.Fatalf("domestic_metals GBK decode failed: err=%v rows=%+v", err, rows)
	}
	if rows, err := native.Collect(ctx, "etf_names", nil); err != nil || len(rows) != 1 || rows[0]["名称"] != "华安黄金ETF" {
		t.Fatalf("etf_names failed: err=%v rows=%+v", err, rows)
	}

	// End-to-end Service test (SyncInstrument + SyncSpots + SyncMetals -> SQLite).
	pool, err := db.OpenPool(filepath.Join(t.TempDir(), "col.sqlite3"), db.DefaultLocalPoolOptions())
	if err != nil {
		t.Fatalf("OpenPool: %v", err)
	}
	defer pool.Close()
	if err := pool.InitLocal(ctx); err != nil {
		t.Fatalf("InitLocal: %v", err)
	}
	if err := pool.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO instruments(id,symbol,market,name,asset_class,group_name,watched,rules_json) VALUES
			('SH:600000','600000','SH','浦发银行','stock','自选',1,'{}'),
			('FUND:000001','000001','FUND','华夏成长','fund','自选',1,'{}'),
			('SHFE:AU0','AU0','SHFE','沪金主力连续','future','',0,'{}')`)
		return err
	}); err != nil {
		t.Fatalf("seed instruments: %v", err)
	}

	disp := &Dispatcher{Mode: ModeNativeOnly, Native: native}
	svc := NewService(pool, disp)
	svc.Now = func() time.Time { return time.Date(2026, 5, 6, 16, 0, 0, 0, core.ShanghaiTZ) }

	res := svc.SyncInstrument(ctx, InstrumentMeta{ID: "SH:600000", Symbol: "600000", Market: "SH", AssetClass: "stock"}, "1d")
	if res["status"] != "success" || res["bars"] != 2 {
		t.Fatalf("SyncInstrument stock failed: %+v", res)
	}
	savedBars, err := BarsFor(ctx, pool, "SH:600000", "1d", 10)
	if err != nil || len(savedBars) != 2 {
		t.Fatalf("BarsFor mismatch: err=%v len=%d", err, len(savedBars))
	}

	spotRes, err := svc.SyncSpots(ctx)
	if err != nil || spotRes["status"] != "success" || spotRes["updated"] != 2 {
		t.Fatalf("SyncSpots failed: err=%v res=%+v", err, spotRes)
	}

	metalsRes := svc.SyncMetals(ctx)
	if len(metalsRes) < 2 {
		t.Fatalf("expected international unavailable + domestic success, got %+v", metalsRes)
	}
}

func TestHelperFallbackProcess(t *testing.T) {
	if os.Getenv("STOCKAI_TEST_WORKER") != "1" {
		return
	}
	// Find "--" sentinel separating go test flags from [action, argsJSON].
	args := os.Args
	idx := -1
	for i, a := range args {
		if a == "--" {
			idx = i + 1
			break
		}
	}
	if idx < 0 || idx+1 >= len(args) {
		os.Exit(2)
	}
	action := args[idx]
	switch action {
	case "financials":
		_, _ = os.Stdout.WriteString(`[{"报告期":"2026-03-31","净利润":"12.5亿"}]`)
		os.Exit(0)
	case "macro_cpi":
		_, _ = os.Stdout.WriteString(`{"error":"上游限流"}`)
		os.Exit(1)
	case "macro_pmi":
		time.Sleep(5 * time.Second)
		os.Exit(0)
	default:
		os.Exit(1)
	}
}

func TestDispatcherNativeOnlyAndFallbackModes(t *testing.T) {
	ctx := context.Background()
	native := NewNativeClient(nil)

	// ModeNativeOnly must fail gracefully on unsupported action without spawning Python.
	dNative := &Dispatcher{Mode: ModeNativeOnly, Native: native}
	if _, err := dNative.Call(ctx, "financials", map[string]any{"symbol": "600000"}, 5*time.Second); err == nil || !strings.Contains(err.Error(), "未配置 Python") {
		t.Fatalf("expected clear native-only error for financials, got: %v", err)
	}

	// ModeAuto with cross-platform self-hosted mock worker process.
	t.Setenv("STOCKAI_TEST_WORKER", "1")
	dFallback := &Dispatcher{
		Mode:   ModeAuto,
		Native: native,
		Python: PythonWorkerConfig{
			PythonBin:  os.Args[0],
			ModuleArgs: []string{"-test.run=^TestHelperFallbackProcess$", "--"},
		},
	}
	rows, err := dFallback.Call(ctx, "financials", map[string]any{"symbol": "600000"}, 10*time.Second)
	if err != nil || len(rows) != 1 || rows[0]["报告期"] != "2026-03-31" {
		t.Fatalf("fallback worker failed: err=%v rows=%+v", err, rows)
	}

	// Error JSON envelope from fallback worker must be propagated verbatim.
	if _, err := dFallback.Call(ctx, "macro_cpi", nil, 5*time.Second); err == nil || err.Error() != "上游限流" {
		t.Fatalf("expected worker error '上游限流', got: %v", err)
	}

	// Timeout must kill hanging worker promptly.
	t0 := time.Now()
	if _, err := dFallback.Call(ctx, "macro_pmi", nil, 150*time.Millisecond); err == nil {
		t.Fatal("expected timeout error for slow worker")
	}
	if time.Since(t0) > 3*time.Second {
		t.Fatalf("worker timeout took too long: %v", time.Since(t0))
	}

	// Context cancellation must abort immediately without hanging.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := dFallback.Call(cancelCtx, "financials", map[string]any{"symbol": "600000"}, 5*time.Second); err == nil {
		t.Fatal("expected cancelled context to return error")
	}
}
