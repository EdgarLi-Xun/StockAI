package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestAddressValidators(t *testing.T) {
	if _, err := ValidateCloudAddress("https://api.minimax.cn/v1"); err != nil {
		t.Fatalf("valid cloud https rejected: %v", err)
	}
	for _, bad := range []string{"http://api.minimax.cn/v1", "https://127.0.0.1/v1", "https://192.168.1.2/v1", "https://user:pass@api.example.com/v1"} {
		if _, err := ValidateCloudAddress(bad); err == nil {
			t.Fatalf("expected cloud address %q to be rejected", bad)
		}
	}
	got, err := ValidateLocalOpenAIAddress("http://localhost:8080")
	if err != nil || got != "http://127.0.0.1:8080/v1" {
		t.Fatalf("local openai normalize failed: err=%v got=%q", err, got)
	}
	if _, err := ValidateLocalOpenAIAddress("http://192.168.1.10:8080/v1"); err == nil {
		t.Fatal("non-loopback local openai should fail")
	}
}

func TestOllamaAndOpenAICompatibleChatAndAssistantLoop(t *testing.T) {
	var roundCounter atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"models": []map[string]any{{"name": "qwen3-14b-16k:latest"}},
			})
		case "/api/chat":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"message":           map[string]any{"content": `{"market_context":"市场震荡偏谨慎，需持续核验证据。","risk_notes":["历史数据不代表未来表现"]}`},
				"prompt_eval_count": 120,
				"eval_count":        45,
			})
		case "/v1/chat/completions":
			n := roundCounter.Add(1)
			w.Header().Set("X-Request-Id", "req-test-001")
			if n == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []map[string]any{{"message": map[string]any{"content": `{"mode":"lookup","lookup":{"action":"latest","type":"watchlist"}}`}}},
					"usage":   map[string]any{"prompt_tokens": 50, "completion_tokens": 20, "total_tokens": 70},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"content": `{"mode":"answer","answer":"已核对自选列表，结论仅作研究参考。"}`}}},
				"usage":   map[string]any{"prompt_tokens": 80, "completion_tokens": 30, "total_tokens": 110},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	ollamaCfg := ProviderConfig{Provider: "ollama", BaseURL: srv.URL, Model: "qwen3-14b-16k:latest", AllowLoopback: true}
	ollamaClient := NewClient(ollamaCfg)
	health := ollamaClient.OllamaHealth(ctx, srv.URL, "qwen3-14b-16k:latest", true)
	if health["available"] != true {
		t.Fatalf("expected ollama available, got %+v", health)
	}
	res, err := ollamaClient.Chat(ctx, ollamaCfg, []Message{{Role: "user", Content: "test"}}, true)
	if err != nil || res.Usage == nil || *res.Usage.TotalTokens != 165 {
		t.Fatalf("ollama chat failed: err=%v res=%+v", err, res)
	}
	comm, err := ParseReportCommentary(res.Content)
	if err != nil || comm.MarketContext == "" {
		t.Fatalf("ParseReportCommentary failed: err=%v comm=%+v", err, comm)
	}

	oaCfg := ProviderConfig{Provider: "openai_compatible", BaseURL: srv.URL + "/v1", Model: "MiniMax-M3.1-Flash", APIKey: "sk-test", SkipPublicIPCheck: true}
	oaClient := NewClient(oaCfg)
	checkedRounds := 0
	finalRes, calls, err := oaClient.RunAssistantLoop(ctx, oaCfg,
		[]Message{{Role: "user", Content: "查一下自选"}},
		func(context.Context, int) error { checkedRounds++; return nil },
		func(context.Context, AssistantLookupRequest) (any, error) { return []string{"SH:600000"}, nil },
	)
	if err != nil || len(calls) != 2 || checkedRounds != 2 || finalRes.ProviderRequestID != "req-test-001" {
		t.Fatalf("RunAssistantLoop failed: err=%v calls=%d rounds=%d res=%+v", err, len(calls), checkedRounds, finalRes)
	}

	// ValidateResearchText rejects fabricated candidates and numeric violations.
	validSources := map[string]bool{"s1": true}
	expected := map[string]map[string]bool{"SH:600000": {"s1": true}}
	goodJSON := `{"summary":"结构稳定","market_context":"震荡整理","candidates":[{"instrument_id":"SH:600000","rationale":"趋势延续","counterargument":"成交回落","invalidation":"跌破均线","source_ids":["s1"]}],"risk_notes":["谨防波动"],"missing_data":[],"source_ids":["s1"]}`
	if _, err := ValidateResearchText(goodJSON, expected, validSources); err != nil {
		t.Fatalf("expected valid ResearchText, got: %v", err)
	}
	badCandJSON := `{"summary":"结构稳定","market_context":"震荡整理","candidates":[{"instrument_id":"SZ:000001","rationale":"趋势延续","counterargument":"成交回落","invalidation":"跌破均线","source_ids":["s1"]}],"risk_notes":[],"missing_data":[],"source_ids":["s1"]}`
	if _, err := ValidateResearchText(badCandJSON, expected, validSources); err == nil {
		t.Fatal("expected fabricated candidate to be rejected")
	}
}
