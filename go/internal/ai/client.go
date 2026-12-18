package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

// ModelError mirrors backend/cloud/models.py ModelError with stable error codes.
type ModelError struct {
	Code      string
	Retryable bool
	Uncertain bool
	Detail    string
}

func (e *ModelError) Error() string {
	if e.Detail != "" {
		return e.Code + ": " + e.Detail
	}
	return e.Code
}

// ProviderConfig describes a model provider endpoint (Ollama or OpenAI-compatible).
type ProviderConfig struct {
	Provider       string // "ollama" | "minimax" | "openai_compatible" | "local_openai"
	BaseURL        string
	Model          string
	APIKey         string
	Timeout        time.Duration
	AllowLoopback  bool // true for local Ollama / local OpenAI / tests
	SkipPublicIPCheck bool // only for httptest mock servers in unit tests
}

// Message represents one OpenAI/Ollama chat message.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Usage captures token usage; nil fields denote unknown/unreported usage (never fabricated as 0).
type Usage struct {
	PromptTokens     *int `json:"prompt_tokens,omitempty"`
	CompletionTokens *int `json:"completion_tokens,omitempty"`
	TotalTokens      *int `json:"total_tokens,omitempty"`
}

// ChatResult returns the model reply, optional usage, and provider request ID.
type ChatResult struct {
	Content           string `json:"content"`
	Usage             *Usage `json:"usage,omitempty"`
	ProviderRequestID string `json:"provider_request_id,omitempty"`
}

// Explanation matches backend/ai.py Explanation.
type Explanation struct {
	InstrumentID    string   `json:"instrument_id"`
	Rationale       string   `json:"rationale"`
	Counterargument string   `json:"counterargument"`
	Invalidation    string   `json:"invalidation"`
	SourceIDs       []string `json:"source_ids"`
}

// ResearchText matches backend/ai.py ResearchText.
type ResearchText struct {
	Summary       string        `json:"summary"`
	MarketContext string        `json:"market_context"`
	Candidates    []Explanation `json:"candidates"`
	RiskNotes     []string      `json:"risk_notes"`
	MissingData   []string      `json:"missing_data"`
	SourceIDs     []string      `json:"source_ids"`
}

// ReportCommentary matches backend/ai.py ReportCommentary.
type ReportCommentary struct {
	MarketContext string   `json:"market_context"`
	RiskNotes     []string `json:"risk_notes"`
}

// ValidateCloudAddress verifies an HTTPS public endpoint matching backend/cloud/models.py cloud_address().
func ValidateCloudAddress(raw string) (string, error) {
	if strings.ContainsAny(raw, "\r\n\\") {
		return "", &ModelError{Code: "ADDRESS_REJECTED"}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", &ModelError{Code: "ADDRESS_REJECTED"}
	}
	if addr, err := netip.ParseAddr(u.Hostname()); err == nil {
		if !isPublicUnicast(addr) {
			return "", &ModelError{Code: "ADDRESS_REJECTED"}
		}
	}
	return strings.TrimRight(raw, "/"), nil
}

// ValidateLocalOpenAIAddress validates a desktop loopback HTTP endpoint normalized to /v1.
func ValidateLocalOpenAIAddress(raw string) (string, error) {
	cleaned := strings.TrimSpace(raw)
	if cleaned == "" || strings.ContainsAny(cleaned, "\r\n\\ ") {
		return "", errors.New("请填写本机 OpenAI 兼容地址，例如 http://127.0.0.1:8080/v1")
	}
	u, err := url.Parse(cleaned)
	if err != nil {
		return "", errors.New("本机模型地址无效")
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" {
		host = "127.0.0.1"
	}
	path := strings.TrimRight(u.Path, "/")
	port := u.Port()
	if u.Scheme != "http" || (host != "127.0.0.1" && host != "::1") ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(path != "" && path != "/v1") || port == "" {
		return "", errors.New("仅允许本机环回 HTTP 地址，例如 http://127.0.0.1:8080/v1")
	}
	if host == "::1" {
		return fmt.Sprintf("http://[::1]:%s/v1", port), nil
	}
	return fmt.Sprintf("http://127.0.0.1:%s/v1", port), nil
}

// ValidateLocalOllamaAddress validates a loopback HTTP Ollama root URL.
func ValidateLocalOllamaAddress(raw string) (string, error) {
	cleaned := strings.TrimSpace(raw)
	u, err := url.Parse(cleaned)
	if err != nil {
		return "", errors.New("仅允许本机、不含凭据的 Ollama HTTP 地址")
	}
	host := strings.ToLower(u.Hostname())
	if u.Scheme != "http" || (host != "127.0.0.1" && host != "localhost" && host != "::1") ||
		u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("仅允许本机、不含凭据的 Ollama HTTP 地址")
	}
	return strings.TrimRight(cleaned, "/"), nil
}

func isPublicUnicast(addr netip.Addr) bool {
	if addr.Is4In6() {
		addr = addr.Unmap()
	}
	return addr.IsValid() && !addr.IsLoopback() && !addr.IsPrivate() &&
		!addr.IsLinkLocalUnicast() && !addr.IsLinkLocalMulticast() &&
		!addr.IsMulticast() && !addr.IsUnspecified() && addr.IsGlobalUnicast()
}

// Client invokes Ollama or OpenAI-compatible endpoints with strict outbound IP checks and context cancellation.
type Client struct {
	HTTP *http.Client
}

func NewClient(cfg ProviderConfig) *Client {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	tr := &http.Transport{
		Proxy: nil, // trust_env=False: never leak model requests through untrusted env proxies.
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if cfg.SkipPublicIPCheck {
				return dialer.DialContext(ctx, network, addr)
			}
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, &ModelError{Code: "ADDRESS_REJECTED"}
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil || len(ips) == 0 {
				return nil, &ModelError{Code: "CONNECT_FAILED"}
			}
			for _, ip := range ips {
				if cfg.AllowLoopback {
					if !ip.IsLoopback() {
						return nil, &ModelError{Code: "LOCAL_ADDRESS_REJECTED"}
					}
				} else {
					if !isPublicUnicast(ip) {
						return nil, &ModelError{Code: "ADDRESS_REJECTED"}
					}
				}
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].String(), port))
		},
	}
	return &Client{
		HTTP: &http.Client{
			Timeout:   timeout,
			Transport: tr,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// OllamaHealth checks /api/tags on a local Ollama server matching backend/ai.py health().
func (c *Client) OllamaHealth(ctx context.Context, baseURL, model string, enabled bool) map[string]any {
	checkCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(checkCtx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/api/tags", nil)
	if err != nil {
		return map[string]any{"available": false, "enabled": enabled, "model": model, "models": []string{}, "message": "无法连接本机 Ollama；规则计算仍可使用"}
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return map[string]any{"available": false, "enabled": enabled, "model": model, "models": []string{}, "message": "无法连接本机 Ollama；规则计算仍可使用"}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return map[string]any{"available": false, "enabled": enabled, "model": model, "models": []string{}, "message": "无法连接本机 Ollama；规则计算仍可使用"}
	}
	var payload struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2*1024*1024)).Decode(&payload); err != nil {
		return map[string]any{"available": false, "enabled": enabled, "model": model, "models": []string{}, "message": "无法连接本机 Ollama；规则计算仍可使用"}
	}
	names := make([]string, 0, len(payload.Models))
	found := false
	for _, m := range payload.Models {
		names = append(names, m.Name)
		if m.Name == model {
			found = true
		}
	}
	msg := "Ollama 在线，但指定模型未安装"
	if found {
		msg = "模型就绪"
	}
	return map[string]any{"available": found, "enabled": enabled, "model": model, "models": names, "message": msg}
}

// Chat sends a non-streaming chat completion request to Ollama or an OpenAI-compatible provider.
func (c *Client) Chat(ctx context.Context, cfg ProviderConfig, messages []Message, jsonMode bool) (ChatResult, error) {
	if ctx.Err() != nil {
		return ChatResult{}, &ModelError{Code: "CANCELLED"}
	}
	var endpoint string
	var reqBody any
	if cfg.Provider == "ollama" {
		endpoint = strings.TrimRight(cfg.BaseURL, "/") + "/api/chat"
		body := map[string]any{
			"model":    cfg.Model,
			"messages": messages,
			"stream":   false,
		}
		if jsonMode {
			body["format"] = "json"
		}
		reqBody = body
	} else {
		endpoint = strings.TrimRight(cfg.BaseURL, "/") + "/chat/completions"
		body := map[string]any{
			"model":       cfg.Model,
			"messages":    messages,
			"temperature": 0.2,
			"stream":      false,
		}
		if jsonMode {
			body["response_format"] = map[string]any{"type": "json_object"}
		}
		reqBody = body
	}
	rawBody, err := json.Marshal(reqBody)
	if err != nil {
		return ChatResult{}, &ModelError{Code: "INTERNAL_MODEL_ERROR", Detail: err.Error()}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
	if err != nil {
		return ChatResult{}, &ModelError{Code: "ADDRESS_REJECTED", Detail: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}

	resp, err := c.HTTP.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ChatResult{}, &ModelError{Code: "CANCELLED"}
		}
		var me *ModelError
		if errors.As(err, &me) {
			return ChatResult{}, me
		}
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return ChatResult{}, &ModelError{Code: "UNCERTAIN_TIMEOUT", Uncertain: true}
		}
		return ChatResult{}, &ModelError{Code: "CONNECT_FAILED", Retryable: true, Detail: err.Error()}
	}
	defer resp.Body.Close()
	respRaw, readErr := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if readErr != nil {
		return ChatResult{}, &ModelError{Code: "UNCERTAIN_TIMEOUT", Uncertain: true}
	}

	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return ChatResult{}, &ModelError{Code: "INVALID_KEY"}
	case resp.StatusCode == http.StatusPaymentRequired:
		return ChatResult{}, &ModelError{Code: "QUOTA_EXCEEDED"}
	case resp.StatusCode == http.StatusTooManyRequests:
		return ChatResult{}, &ModelError{Code: "RATE_LIMITED", Retryable: true}
	case resp.StatusCode >= 500:
		return ChatResult{}, &ModelError{Code: "TEMPORARY_PROVIDER_ERROR", Retryable: true}
	case resp.StatusCode != http.StatusOK:
		return ChatResult{}, &ModelError{Code: "INCOMPATIBLE_PROVIDER", Detail: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}

	reqID := resp.Header.Get("X-Request-Id")
	if reqID == "" {
		reqID = resp.Header.Get("Request-Id")
	}

	if cfg.Provider == "ollama" {
		var oResp struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			PromptEvalCount *int `json:"prompt_eval_count"`
			EvalCount       *int `json:"eval_count"`
		}
		if err := json.Unmarshal(respRaw, &oResp); err != nil {
			return ChatResult{}, &ModelError{Code: "INVALID_OUTPUT"}
		}
		var usage *Usage
		if oResp.PromptEvalCount != nil && oResp.EvalCount != nil {
			tot := *oResp.PromptEvalCount + *oResp.EvalCount
			usage = &Usage{PromptTokens: oResp.PromptEvalCount, CompletionTokens: oResp.EvalCount, TotalTokens: &tot}
		}
		return ChatResult{Content: oResp.Message.Content, Usage: usage, ProviderRequestID: reqID}, nil
	}

	var oaResp struct {
		ID      string `json:"id"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage *Usage `json:"usage"`
	}
	if err := json.Unmarshal(respRaw, &oaResp); err != nil || len(oaResp.Choices) == 0 {
		return ChatResult{}, &ModelError{Code: "INVALID_OUTPUT"}
	}
	if reqID == "" {
		reqID = oaResp.ID
	}
	// Preserve incomplete usage as unknown (nil) matching CONTEXT.md invariant.
	usage := oaResp.Usage
	if usage != nil && (usage.PromptTokens == nil || usage.CompletionTokens == nil) {
		usage = nil
	}
	return ChatResult{Content: oaResp.Choices[0].Message.Content, Usage: usage, ProviderRequestID: reqID}, nil
}

// ValidateResearchText enforces candidate-set lock, valid source citations, and qualitative commentary rules.
func ValidateResearchText(rawJSON string, expectedCandidateSources map[string]map[string]bool, validSources map[string]bool) (ResearchText, error) {
	dec := json.NewDecoder(strings.NewReader(rawJSON))
	dec.DisallowUnknownFields()
	var text ResearchText
	if err := dec.Decode(&text); err != nil {
		return ResearchText{}, fmt.Errorf("模型输出 JSON 结构非法: %w", err)
	}
	if len(text.Candidates) > 3 || len(text.RiskNotes) > 15 || len(text.MissingData) > 30 {
		return ResearchText{}, errors.New("模型输出数组超过上限")
	}
	if len(text.Candidates) != len(expectedCandidateSources) {
		return ResearchText{}, errors.New("模型增删了程序确定的候选")
	}
	seenCand := make(map[string]bool, len(text.Candidates))
	for _, c := range text.Candidates {
		if seenCand[c.InstrumentID] {
			return ResearchText{}, errors.New("模型增删了程序确定的候选")
		}
		allowed, ok := expectedCandidateSources[c.InstrumentID]
		if !ok {
			return ResearchText{}, errors.New("模型增删了程序确定的候选")
		}
		seenCand[c.InstrumentID] = true
		if len(c.SourceIDs) == 0 {
			return ResearchText{}, errors.New("模型引用了不存在的来源")
		}
		for _, sid := range c.SourceIDs {
			if !validSources[sid] || !allowed[sid] {
				return ResearchText{}, errors.New("模型引用了不存在的来源")
			}
		}
	}
	for _, sid := range text.SourceIDs {
		if !validSources[sid] {
			return ResearchText{}, errors.New("模型引用了不存在的来源")
		}
	}

	stringsToCheck := make([]string, 0, 2+len(text.RiskNotes)+len(text.MissingData)+len(text.Candidates)*3)
	stringsToCheck = append(stringsToCheck, text.Summary, text.MarketContext)
	stringsToCheck = append(stringsToCheck, text.RiskNotes...)
	stringsToCheck = append(stringsToCheck, text.MissingData...)
	for _, c := range text.Candidates {
		stringsToCheck = append(stringsToCheck, c.Rationale, c.Counterargument, c.Invalidation)
	}
	if err := ValidateCommentary(stringsToCheck); err != nil {
		return ResearchText{}, err
	}
	return text, nil
}

// ParseReportCommentary parses and validates lightweight qualitative commentary output.
func ParseReportCommentary(rawJSON string) (ReportCommentary, error) {
	dec := json.NewDecoder(strings.NewReader(rawJSON))
	dec.DisallowUnknownFields()
	var c ReportCommentary
	if err := dec.Decode(&c); err != nil {
		return ReportCommentary{}, err
	}
	c.MarketContext = strings.TrimSpace(c.MarketContext)
	if c.MarketContext == "" || len([]rune(c.MarketContext)) > 1800 || len(c.RiskNotes) > 5 {
		return ReportCommentary{}, errors.New("解读内容长度或条数不符合要求")
	}
	check := append([]string{c.MarketContext}, c.RiskNotes...)
	if err := ValidateCommentary(check); err != nil {
		return ReportCommentary{}, err
	}
	return c, nil
}

// AssistantLookupRequest models one read-only lookup step issued by the assistant model.
type AssistantLookupRequest struct {
	Action string         `json:"action"` // "search" | "read" | "latest"
	Type   string         `json:"type"`
	Query  string         `json:"query,omitempty"`
	ID     string         `json:"id,omitempty"`
	Params map[string]any `json:"params,omitempty"`
}

// AssistantTurnCallback is invoked before every model round (up to 3 lookup rounds + 1 answer)
// to verify account/permission/quota and record usage.
type AssistantTurnCallback func(ctx context.Context, round int) error

// AssistantLookupFunc executes bounded read-only lookups against workspace data.
type AssistantLookupFunc func(ctx context.Context, req AssistantLookupRequest) (any, error)

// RunAssistantLoop executes at most 3 read-only lookup rounds followed by a final answer round
// matching CONTEXT.md (no write tools in inference protocol; every model call independently checked).
func (c *Client) RunAssistantLoop(
	ctx context.Context,
	cfg ProviderConfig,
	initialMessages []Message,
	beforeCall AssistantTurnCallback,
	lookup AssistantLookupFunc,
) (ChatResult, []ChatResult, error) {
	msgs := append([]Message{}, initialMessages...)
	calls := make([]ChatResult, 0, 4)

	for round := 1; round <= 4; round++ {
		if beforeCall != nil {
			if err := beforeCall(ctx, round); err != nil {
				return ChatResult{}, calls, err
			}
		}
		res, err := c.Chat(ctx, cfg, msgs, true)
		if err != nil {
			return ChatResult{}, calls, err
		}
		calls = append(calls, res)

		var envelope struct {
			Mode   string                  `json:"mode"`
			Lookup *AssistantLookupRequest `json:"lookup,omitempty"`
			Answer string                  `json:"answer,omitempty"`
		}
		if err := json.Unmarshal([]byte(res.Content), &envelope); err == nil && envelope.Mode == "lookup" && envelope.Lookup != nil && round <= 3 && lookup != nil {
			if envelope.Lookup.Action != "search" && envelope.Lookup.Action != "read" && envelope.Lookup.Action != "latest" {
				return ChatResult{}, calls, &ModelError{Code: "INVALID_OUTPUT", Detail: "不支持的查询动作"}
			}
			data, lErr := lookup(ctx, *envelope.Lookup)
			payload := map[string]any{"lookup_result": data}
			if lErr != nil {
				payload = map[string]any{"lookup_error": lErr.Error()}
			}
			obsBytes, _ := json.Marshal(payload)
			msgs = append(msgs,
				Message{Role: "assistant", Content: res.Content},
				Message{Role: "user", Content: string(obsBytes)},
			)
			continue
		}
		return res, calls, nil
	}
	return calls[len(calls)-1], calls, nil
}
