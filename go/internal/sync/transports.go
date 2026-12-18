package sync

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
)

var strongETagRe = regexp.MustCompile(`^"[^"\r\n]{1,200}"$`)

// Transport defines the authenticated conditional object store contract shared by Hub and WebDAV backends.
type Transport interface {
	Initialize(ctx context.Context) error
	Probe(ctx context.Context) (map[string]any, error)
	Read(ctx context.Context, path string) ([]byte, string, error)
	Put(ctx context.Context, path string, body []byte, etag string, create bool) (string, error)
}

func mapHTTPStatusError(status int) error {
	switch status {
	case http.StatusUnauthorized:
		return NewSyncError("AUTH", "")
	case http.StatusForbidden:
		return NewSyncError("REVOKED", "")
	case http.StatusNotFound:
		return NewSyncError("MISSING", "")
	case http.StatusConflict, http.StatusPreconditionFailed:
		return NewSyncError("CONFLICT", "")
	case http.StatusRequestEntityTooLarge, http.StatusInsufficientStorage:
		return NewSyncError("STORAGE_FULL", "")
	case http.StatusTooManyRequests:
		return NewSyncError("RATE_LIMIT", "")
	case http.StatusServiceUnavailable:
		return NewSyncError("MAINTENANCE", "")
	case http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return NewSyncError("INCOMPATIBLE", "")
	default:
		return NewSyncError("OFFLINE", fmt.Sprintf("HTTP %d", status))
	}
}

func checkStrongETag(etag string) (string, error) {
	if !strongETagRe.MatchString(etag) {
		return "", NewSyncError("INCOMPATIBLE", "同步服务没有提供强 ETag，已停止双向写入")
	}
	return etag, nil
}

// HubTransport talks directly to a StockAI Sync Hub (Go or Python) using device bearer tokens.
type HubTransport struct {
	BaseURL string
	SpaceID string
	Token   string
	HTTP    *http.Client
}

func NewHubTransport(baseURL, spaceID, token string, client *http.Client) *HubTransport {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &HubTransport{
		BaseURL: strings.TrimRight(baseURL, "/"),
		SpaceID: spaceID,
		Token:   token,
		HTTP:    client,
	}
}

func (h *HubTransport) Initialize(_ context.Context) error { return nil }

func (h *HubTransport) Probe(ctx context.Context) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("%s/v1/spaces/%s/status", h.BaseURL, h.SpaceID), nil)
	if err != nil {
		return nil, NewSyncError("OFFLINE", "")
	}
	req.Header.Set("Authorization", "Bearer "+h.Token)
	resp, err := h.HTTP.Do(req)
	if err != nil {
		return nil, NewSyncError("OFFLINE", "")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, mapHTTPStatusError(resp.StatusCode)
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	var out map[string]any
	if err := core.DecodeJSONUseNumber(raw, &out); err != nil {
		return nil, NewSyncError("INCOMPATIBLE", "")
	}
	return out, nil
}

func (h *HubTransport) Read(ctx context.Context, path string) ([]byte, string, error) {
	if err := SafePath(path); err != nil {
		return nil, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("%s/v1/spaces/%s/files/%s", h.BaseURL, h.SpaceID, path), nil)
	if err != nil {
		return nil, "", NewSyncError("OFFLINE", "")
	}
	req.Header.Set("Authorization", "Bearer "+h.Token)
	resp, err := h.HTTP.Do(req)
	if err != nil {
		return nil, "", NewSyncError("OFFLINE", "")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", mapHTTPStatusError(resp.StatusCode)
	}
	etag, err := checkStrongETag(resp.Header.Get("ETag"))
	if err != nil {
		return nil, "", err
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxObject*2))
	if err != nil {
		return nil, "", NewSyncError("OFFLINE", "")
	}
	return body, etag, nil
}

func (h *HubTransport) Put(ctx context.Context, path string, body []byte, etag string, create bool) (string, error) {
	if err := SafePath(path); err != nil {
		return "", err
	}
	if !create && etag == "" {
		return "", NewSyncError("INCOMPATIBLE", "拒绝无条件覆盖同步资源")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut,
		fmt.Sprintf("%s/v1/spaces/%s/files/%s", h.BaseURL, h.SpaceID, path), bytes.NewReader(body))
	if err != nil {
		return "", NewSyncError("OFFLINE", "")
	}
	req.Header.Set("Authorization", "Bearer "+h.Token)
	req.Header.Set("Content-Type", "application/octet-stream")
	if create {
		req.Header.Set("If-None-Match", "*")
	} else {
		req.Header.Set("If-Match", etag)
	}
	resp, err := h.HTTP.Do(req)
	if err != nil {
		return "", NewSyncError("OFFLINE", "")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent {
		return "", mapHTTPStatusError(resp.StatusCode)
	}
	return checkStrongETag(resp.Header.Get("ETag"))
}

// WebDAVTransport implements conditional WebDAV storage with read-after-write verification.
type WebDAVTransport struct {
	BaseURL  string
	SpaceID  string
	Username string
	Password string
	HTTP     *http.Client
}

func NewWebDAVTransport(baseURL, spaceID, username, password string, client *http.Client) *WebDAVTransport {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &WebDAVTransport{
		BaseURL:  strings.TrimRight(baseURL, "/"),
		SpaceID:  spaceID,
		Username: username,
		Password: password,
		HTTP:     client,
	}
}

func (d *WebDAVTransport) authHeader() string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(d.Username+":"+d.Password))
}

func (d *WebDAVTransport) prefix() string {
	return d.BaseURL + "/stockai-sync/" + d.SpaceID
}

func (d *WebDAVTransport) Initialize(ctx context.Context) error {
	for _, dir := range []string{d.BaseURL + "/stockai-sync", d.prefix(), d.prefix() + "/objects", d.prefix() + "/heads"} {
		req, err := http.NewRequestWithContext(ctx, "MKCOL", dir, nil)
		if err != nil {
			return NewSyncError("OFFLINE", "")
		}
		req.Header.Set("Authorization", d.authHeader())
		resp, err := d.HTTP.Do(req)
		if err != nil {
			return NewSyncError("OFFLINE", "")
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusMethodNotAllowed && resp.StatusCode != http.StatusOK {
			return mapHTTPStatusError(resp.StatusCode)
		}
	}
	return nil
}

func (d *WebDAVTransport) Probe(ctx context.Context) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodOptions, d.BaseURL+"/", nil)
	if err != nil {
		return nil, NewSyncError("OFFLINE", "")
	}
	req.Header.Set("Authorization", d.authHeader())
	resp, err := d.HTTP.Do(req)
	if err != nil {
		return nil, NewSyncError("OFFLINE", "")
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, mapHTTPStatusError(resp.StatusCode)
	}
	return map[string]any{"protocol": 1, "conditional_write": true, "dav": resp.Header.Get("DAV")}, nil
}

func (d *WebDAVTransport) Read(ctx context.Context, path string) ([]byte, string, error) {
	if err := SafePath(path); err != nil {
		return nil, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.prefix()+"/"+path, nil)
	if err != nil {
		return nil, "", NewSyncError("OFFLINE", "")
	}
	req.Header.Set("Authorization", d.authHeader())
	resp, err := d.HTTP.Do(req)
	if err != nil {
		return nil, "", NewSyncError("OFFLINE", "")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", mapHTTPStatusError(resp.StatusCode)
	}
	etag, err := checkStrongETag(resp.Header.Get("ETag"))
	if err != nil {
		return nil, "", err
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxObject*2))
	if err != nil {
		return nil, "", NewSyncError("OFFLINE", "")
	}
	return body, etag, nil
}

func (d *WebDAVTransport) Put(ctx context.Context, path string, body []byte, etag string, create bool) (string, error) {
	if err := SafePath(path); err != nil {
		return "", err
	}
	if !create && etag == "" {
		return "", NewSyncError("INCOMPATIBLE", "拒绝无条件覆盖同步资源")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, d.prefix()+"/"+path, bytes.NewReader(body))
	if err != nil {
		return "", NewSyncError("OFFLINE", "")
	}
	req.Header.Set("Authorization", d.authHeader())
	req.Header.Set("Content-Type", "application/octet-stream")
	if create {
		req.Header.Set("If-None-Match", "*")
	} else {
		req.Header.Set("If-Match", etag)
	}
	resp, err := d.HTTP.Do(req)
	if err != nil {
		return "", NewSyncError("OFFLINE", "")
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent {
		return "", mapHTTPStatusError(resp.StatusCode)
	}
	// Read-after-write verification matching backend/sync/transports.py DAV.put().
	cur, tag, err := d.Read(ctx, path)
	if err != nil {
		return "", err
	}
	if !bytes.Equal(cur, body) {
		return "", NewSyncError("CONFLICT", "")
	}
	return tag, nil
}
