package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
)

func setupTestHub(t *testing.T, maxBytes int64) (*Store, *httptest.Server) {
	t.Helper()
	root := t.TempDir()
	cfg := Config{
		DataDir:       filepath.Join(root, "data"),
		ControlDir:    filepath.Join(root, "control"),
		MaxSpaceBytes: maxBytes,
		Dev:           true,
	}
	store, err := OpenStore(cfg)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	srv := httptest.NewServer(NewServer(store))
	t.Cleanup(srv.Close)
	return store, srv
}

func doReq(t *testing.T, method, url, token string, body []byte, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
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

func jsonBody(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

func decodeMap(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := core.DecodeJSONUseNumber(raw, &out); err != nil {
		t.Fatalf("decode JSON %q: %v", string(raw), err)
	}
	return out
}

func TestHubFullLifecycleAll14Routes(t *testing.T) {
	store, srv := setupTestHub(t, 1024*1024)
	ctx := context.Background()

	// 1. Health
	resp, raw := doReq(t, "GET", srv.URL+"/v1/health", "", nil, nil)
	if resp.StatusCode != 200 || decodeMap(t, raw)["component"] != "hub" {
		t.Fatalf("health failed: status=%d body=%s", resp.StatusCode, raw)
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("missing Cache-Control: no-store")
	}

	// Create user and login (2. POST /v1/auth/login)
	if _, err := store.CreateUser(ctx, "Alice@Example.com", "Strong-Hub-Pass-2026!"); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	resp, raw = doReq(t, "POST", srv.URL+"/v1/auth/login", "", jsonBody(t, map[string]any{
		"email": "alice@example.com", "password": "Strong-Hub-Pass-2026!",
	}), nil)
	if resp.StatusCode != 200 {
		t.Fatalf("login failed: %d %s", resp.StatusCode, raw)
	}
	sessionTok := decodeMap(t, raw)["token"].(string)

	// 3. POST /v1/spaces
	resp, raw = doReq(t, "POST", srv.URL+"/v1/spaces", sessionTok, jsonBody(t, map[string]any{"name": "Desktop-1"}), nil)
	if resp.StatusCode != 200 {
		t.Fatalf("create space failed: %d %s", resp.StatusCode, raw)
	}
	sp := decodeMap(t, raw)
	spaceID := sp["space_id"].(string)
	dev1Tok := sp["token"].(string)

	// Device token cannot create a new space (must require account session).
	resp, _ = doReq(t, "POST", srv.URL+"/v1/spaces", dev1Tok, jsonBody(t, map[string]any{"name": "Illegal"}), nil)
	if resp.StatusCode != 401 {
		t.Fatalf("expected 401 when using device token for /v1/spaces, got %d", resp.StatusCode)
	}

	// 4. GET /v1/spaces/{space}/status
	resp, raw = doReq(t, "GET", srv.URL+"/v1/spaces/"+spaceID+"/status", dev1Tok, nil, nil)
	if resp.StatusCode != 200 || decodeMap(t, raw)["conditional_write"] != true {
		t.Fatalf("status failed: %d %s", resp.StatusCode, raw)
	}

	// 5. PUT /v1/spaces/{space}/files/head.bin (conditional create + conditional update + conflict)
	payload1 := []byte("encrypted-head-v1")
	resp, _ = doReq(t, "PUT", srv.URL+"/v1/spaces/"+spaceID+"/files/head.bin", dev1Tok, payload1, map[string]string{"If-None-Match": "*"})
	if resp.StatusCode != 201 {
		t.Fatalf("put head.bin create failed: %d", resp.StatusCode)
	}
	etag1 := resp.Header.Get("ETag")
	if etag1 == "" {
		t.Fatal("missing ETag on PUT 201")
	}
	// Duplicate create must fail with 412.
	resp, _ = doReq(t, "PUT", srv.URL+"/v1/spaces/"+spaceID+"/files/head.bin", dev1Tok, payload1, map[string]string{"If-None-Match": "*"})
	if resp.StatusCode != 412 {
		t.Fatalf("expected 412 conflict on duplicate If-None-Match, got %d", resp.StatusCode)
	}
	// Conditional update with matching If-Match succeeds (200).
	payload2 := []byte("encrypted-head-v2")
	resp, _ = doReq(t, "PUT", srv.URL+"/v1/spaces/"+spaceID+"/files/head.bin", dev1Tok, payload2, map[string]string{"If-Match": etag1})
	if resp.StatusCode != 200 {
		t.Fatalf("put head.bin update failed: %d", resp.StatusCode)
	}
	etag2 := resp.Header.Get("ETag")

	// Immutable object path cannot be overwritten even with matching If-Match (409 IMMUTABLE).
	objPath := "objects/" + strings.Repeat("a", 64) + ".bin"
	resp, _ = doReq(t, "PUT", srv.URL+"/v1/spaces/"+spaceID+"/files/"+objPath, dev1Tok, []byte("obj-1"), map[string]string{"If-None-Match": "*"})
	if resp.StatusCode != 201 {
		t.Fatalf("put immutable obj create failed: %d", resp.StatusCode)
	}
	objETag := resp.Header.Get("ETag")
	resp, _ = doReq(t, "PUT", srv.URL+"/v1/spaces/"+spaceID+"/files/"+objPath, dev1Tok, []byte("obj-2"), map[string]string{"If-Match": objETag})
	if resp.StatusCode != 409 {
		t.Fatalf("expected 409 IMMUTABLE on object overwrite, got %d", resp.StatusCode)
	}

	// 6. GET /v1/spaces/{space}/files/head.bin
	resp, raw = doReq(t, "GET", srv.URL+"/v1/spaces/"+spaceID+"/files/head.bin", dev1Tok, nil, nil)
	if resp.StatusCode != 200 || !bytes.Equal(raw, payload2) || resp.Header.Get("ETag") != etag2 {
		t.Fatalf("read head.bin failed: status=%d etag=%s body=%q", resp.StatusCode, resp.Header.Get("ETag"), raw)
	}

	// 7. GET /v1/spaces/{space}/changes & 8. POST /v1/spaces/{space}/changes/ack
	resp, raw = doReq(t, "GET", srv.URL+"/v1/spaces/"+spaceID+"/changes?cursor=0&limit=10", dev1Tok, nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("changes failed: %d %s", resp.StatusCode, raw)
	}
	ch := decodeMap(t, raw)
	items := ch["items"].([]any)
	if len(items) != 3 {
		t.Fatalf("expected 3 file change entries, got %d", len(items))
	}
	nextCur := ch["next_cursor"].(json.Number)
	resp, _ = doReq(t, "POST", srv.URL+"/v1/spaces/"+spaceID+"/changes/ack", dev1Tok, jsonBody(t, map[string]any{"cursor": nextCur}), nil)
	if resp.StatusCode != 200 {
		t.Fatalf("ack failed: %d", resp.StatusCode)
	}
	// Cursor ahead of store.seq must report 409 ROLLBACK.
	resp, _ = doReq(t, "GET", srv.URL+"/v1/spaces/"+spaceID+"/changes?cursor=99999", dev1Tok, nil, nil)
	if resp.StatusCode != 409 {
		t.Fatalf("expected 409 ROLLBACK for future cursor, got %d", resp.StatusCode)
	}

	// 9-12. Grant -> Finalize -> Challenge -> Bind second device
	resp, raw = doReq(t, "POST", srv.URL+"/v1/spaces/"+spaceID+"/grants", dev1Tok, nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("create grant failed: %d %s", resp.StatusCode, raw)
	}
	grant := decodeMap(t, raw)
	grantID := grant["id"].(string)
	grantCode := grant["code"].(string)
	grantNonce := grant["nonce"].(string)

	resp, _ = doReq(t, "POST", srv.URL+"/v1/spaces/"+spaceID+"/grants/"+grantID, dev1Tok, jsonBody(t, map[string]any{"challenge": "enc-chal-blob"}), nil)
	if resp.StatusCode != 200 {
		t.Fatalf("finalize grant failed: %d", resp.StatusCode)
	}
	resp, raw = doReq(t, "POST", srv.URL+"/v1/bind/challenge", sessionTok, jsonBody(t, map[string]any{"code": grantCode}), nil)
	if resp.StatusCode != 200 || decodeMap(t, raw)["challenge"] != "enc-chal-blob" {
		t.Fatalf("bind challenge failed: %d %s", resp.StatusCode, raw)
	}
	// Wrong proof fails with 403.
	resp, _ = doReq(t, "POST", srv.URL+"/v1/bind", sessionTok, jsonBody(t, map[string]any{"code": grantCode, "proof": "wrong", "name": "Laptop"}), nil)
	if resp.StatusCode != 403 {
		t.Fatalf("expected 403 on wrong proof, got %d", resp.StatusCode)
	}
	// Valid proof binds device 2.
	resp, raw = doReq(t, "POST", srv.URL+"/v1/bind", sessionTok, jsonBody(t, map[string]any{"code": grantCode, "proof": grantNonce, "name": "Laptop"}), nil)
	if resp.StatusCode != 200 {
		t.Fatalf("bind failed: %d %s", resp.StatusCode, raw)
	}
	dev2 := decodeMap(t, raw)
	dev2ID := dev2["device_id"].(string)
	dev2Tok := dev2["token"].(string)

	// Reusing consumed grant must fail.
	resp, _ = doReq(t, "POST", srv.URL+"/v1/bind", sessionTok, jsonBody(t, map[string]any{"code": grantCode, "proof": grantNonce, "name": "Replay"}), nil)
	if resp.StatusCode != 403 {
		t.Fatalf("expected 403 on replayed grant, got %d", resp.StatusCode)
	}

	// 13. Revoke device 2
	resp, _ = doReq(t, "POST", srv.URL+"/v1/spaces/"+spaceID+"/devices/"+dev2ID+"/revoke", dev1Tok, nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("revoke failed: %d", resp.StatusCode)
	}
	resp, _ = doReq(t, "GET", srv.URL+"/v1/spaces/"+spaceID+"/status", dev2Tok, nil, nil)
	if resp.StatusCode != 403 {
		t.Fatalf("expected revoked device to receive 403, got %d", resp.StatusCode)
	}

	// 14. Delete space (idempotent + prunes ciphertext objects)
	resp, raw = doReq(t, "DELETE", srv.URL+"/v1/spaces/"+spaceID, dev1Tok, nil, nil)
	if resp.StatusCode != 200 || decodeMap(t, raw)["deleted"] != true {
		t.Fatalf("delete space failed: %d %s", resp.StatusCode, raw)
	}
	// Idempotent second delete succeeds.
	resp, _ = doReq(t, "DELETE", srv.URL+"/v1/spaces/"+spaceID, dev1Tok, nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("second delete space should be idempotent 200, got %d", resp.StatusCode)
	}
	// Ciphertext objects must be physically pruned.
	objEntries, _ := os.ReadDir(filepath.Join(store.Cfg.ControlDir, "objects"))
	if len(objEntries) != 0 {
		t.Fatalf("expected all ciphertext objects pruned after space delete, found %d", len(objEntries))
	}
}

func TestHubAuthorityChainRecoveryTamperAndRollbackDetection(t *testing.T) {
	root := t.TempDir()
	cfg := Config{
		DataDir:       filepath.Join(root, "data"),
		ControlDir:    filepath.Join(root, "control"),
		MaxSpaceBytes: 1024 * 1024,
		Dev:           true,
	}
	store, err := OpenStore(cfg)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	if _, err := store.CreateUser(context.Background(), "chain@example.com", "Chain-Test-Pass-2026!"); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if _, err := store.CreateUser(context.Background(), "chain2@example.com", "Chain-Test-Pass-2026!"); err != nil {
		t.Fatalf("CreateUser 2: %v", err)
	}
	_ = store.Close()

	// Wipe business DB and reopen: Store.Recover() must rebuild all users from authority.jsonl!
	if err := os.Remove(filepath.Join(cfg.DataDir, "hub.sqlite3")); err != nil {
		t.Fatalf("remove hub.sqlite3: %v", err)
	}
	rebuilt, err := OpenStore(cfg)
	if err != nil {
		t.Fatalf("reopen after db wipe failed: %v", err)
	}
	users, _, err := rebuilt.Stats(context.Background())
	if err != nil || users != 2 {
		t.Fatalf("expected 2 users rebuilt from authority.jsonl, got %d (err=%v)", users, err)
	}
	_ = rebuilt.Close()

	// Truncate authority.jsonl (simulate rollback): OpenStore MUST refuse to start!
	logPath := filepath.Join(cfg.ControlDir, "authority.jsonl")
	rawLog, _ := os.ReadFile(logPath)
	firstLineEnd := bytes.IndexByte(rawLog, '\n')
	if err := os.WriteFile(logPath, rawLog[:firstLineEnd+1], 0o600); err != nil {
		t.Fatalf("truncate log: %v", err)
	}
	if _, err := OpenStore(cfg); err == nil || !strings.Contains(err.Error(), "回退") {
		t.Fatalf("expected rollback detection error, got: %v", err)
	}

	// Restore log and tamper a byte: OpenStore MUST detect tamper!
	tampered := bytes.Replace(rawLog, []byte("chain@example.com"), []byte("hackd@example.com"), 1)
	if err := os.WriteFile(logPath, tampered, 0o600); err != nil {
		t.Fatalf("write tampered log: %v", err)
	}
	if _, err := OpenStore(cfg); err == nil || !strings.Contains(err.Error(), "损坏") {
		t.Fatalf("expected tamper detection error, got: %v", err)
	}
}
