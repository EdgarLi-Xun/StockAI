package sync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/EdgarLi-Xun/StockAI/go/internal/hub"
)

func hubJSONCall(t *testing.T, method, url, token string, body any) map[string]any {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("HTTP %s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		t.Fatalf("HTTP %s %s -> %d: %s", method, url, resp.StatusCode, raw)
	}
	var out map[string]any
	_ = core.DecodeJSONUseNumber(raw, &out)
	return out
}

func TestThreeWayMergeAndConflictDetection(t *testing.T) {
	base := map[string]any{"a": 1, "nested": map[string]any{"x": "old", "y": "same"}}
	local := map[string]any{"a": 2, "nested": map[string]any{"x": "old", "y": "local"}}
	remote := map[string]any{"a": 1, "nested": map[string]any{"x": "remote", "y": "same"}}

	merged, err := ThreeWayMerge(base, local, remote)
	if err != nil {
		t.Fatalf("ThreeWayMerge failed: %v", err)
	}
	mm := merged.(map[string]any)
	nested := mm["nested"].(map[string]any)
	if n, _ := intField(mm["a"]); n != 2 || nested["x"] != "remote" || nested["y"] != "local" {
		t.Fatalf("unexpected merge result: %+v", mm)
	}

	// Divergent edits on same key must raise CONFLICT.
	conflictRemote := map[string]any{"a": 3, "nested": map[string]any{"x": "old", "y": "same"}}
	if _, err := ThreeWayMerge(base, local, conflictRemote); err == nil {
		t.Fatal("expected conflict on divergent edit")
	}
}

func TestSyncHeadsEndToEndWithGoHub(t *testing.T) {
	root := t.TempDir()
	hubStore, err := hub.OpenStore(hub.Config{
		DataDir:       filepath.Join(root, "data"),
		ControlDir:    filepath.Join(root, "control"),
		MaxSpaceBytes: 10 * 1024 * 1024,
		Dev:           true,
	})
	if err != nil {
		t.Fatalf("hub.OpenStore: %v", err)
	}
	defer hubStore.Close()
	hubSrv := httptest.NewServer(hub.NewServer(hubStore))
	defer hubSrv.Close()

	ctx := context.Background()
	if _, err := hubStore.CreateUser(ctx, "sync@example.com", "Sync-Test-Pass-2026!"); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	login := hubJSONCall(t, "POST", hubSrv.URL+"/v1/auth/login", "", map[string]any{
		"email": "sync@example.com", "password": "Sync-Test-Pass-2026!",
	})
	sessTok := login["token"].(string)

	// Device 1 creates space on Go Hub.
	sp := hubJSONCall(t, "POST", hubSrv.URL+"/v1/spaces", sessTok, map[string]any{"name": "Desktop-A"})
	spaceID := sp["space_id"].(string)
	dev1ID := sp["device_id"].(string)
	dev1Tok := sp["token"].(string)

	// Bind Device 2 via grant -> finalize -> bind.
	grant := hubJSONCall(t, "POST", hubSrv.URL+"/v1/spaces/"+spaceID+"/grants", dev1Tok, nil)
	_ = hubJSONCall(t, "POST", hubSrv.URL+"/v1/spaces/"+spaceID+"/grants/"+grant["id"].(string), dev1Tok, map[string]any{"challenge": "c1"})
	bind := hubJSONCall(t, "POST", hubSrv.URL+"/v1/bind", sessTok, map[string]any{
		"code": grant["code"], "proof": grant["nonce"], "name": "Laptop-B",
	})
	dev2ID := bind["device_id"].(string)
	dev2Tok := bind["token"].(string)

	keys := map[int][]byte{1: bytes.Repeat([]byte{0x42}, 32)}
	var anchor1, anchor2 *Anchor

	heads1 := &Heads{
		Remote:    NewHubTransport(hubSrv.URL, spaceID, dev1Tok, hubSrv.Client()),
		Keys:      keys,
		SpaceID:   spaceID,
		DeviceID:  dev1ID,
		AnchorGet: func() *Anchor { return anchor1 },
		AnchorPut: func(a Anchor) { cp := a; anchor1 = &cp },
	}
	heads2 := &Heads{
		Remote:    NewHubTransport(hubSrv.URL, spaceID, dev2Tok, hubSrv.Client()),
		Keys:      keys,
		SpaceID:   spaceID,
		DeviceID:  dev2ID,
		AnchorGet: func() *Anchor { return anchor2 },
		AnchorPut: func(a Anchor) { cp := a; anchor2 = &cp },
	}

	// Device 1 initializes encrypted head.bin, then registers Device 2 and pushes an encrypted operation.
	if _, err := heads1.Create(ctx, "Desktop-A"); err != nil {
		t.Fatalf("heads1.Create: %v", err)
	}
	op := map[string]any{
		"id":         "op_12345678",
		"space":      spaceID,
		"device":     dev1ID,
		"kind":       "watch",
		"object":     "SH_600000",
		"parents":    []any{},
		"deleted":    false,
		"immutable":  false,
		"payload":    map[string]any{"group_name": "核心观察", "pinned": true},
		"schema":     1,
		"created_at": "2026-05-06T12:00:00Z",
		"restores":   nil,
	}
	opHash, err := heads1.PushObject(ctx, op, 1)
	if err != nil {
		t.Fatalf("PushObject: %v", err)
	}

	updated, err := heads1.Mutate(ctx, func(next map[string]any) error {
		devs := next["devices"].(map[string]any)
		devs[dev2ID] = map[string]any{"name": "Laptop-B", "generation": int64(1), "revoked": false, "ack": int64(0)}
		objs := next["objects"].(map[string]any)
		objs["watch:SH_600000"] = []any{opHash}
		return nil
	}, 5)
	if err != nil {
		t.Fatalf("heads1.Mutate: %v", err)
	}
	if seq, _ := intField(updated["sequence"]); seq != 1 {
		t.Fatalf("expected sequence 1, got %d", seq)
	}

	// Device 2 reads head.bin, verifies chain from sequence 0 -> 1, and pulls/decrypts opHash.
	head2, _, err := heads2.Read(ctx)
	if err != nil {
		t.Fatalf("heads2.Read: %v", err)
	}
	if seq, _ := intField(head2["sequence"]); seq != 1 {
		t.Fatalf("device 2 expected sequence 1, got %d", seq)
	}
	pulledOp, err := heads2.PullObject(ctx, opHash)
	if err != nil {
		t.Fatalf("heads2.PullObject: %v", err)
	}
	if pulledOp["object"] != "SH_600000" {
		t.Fatalf("unexpected pulled op: %+v", pulledOp)
	}

	// Simulate rollback attack: set anchor2 ahead of remote sequence and ensure Read rejects with ROLLBACK.
	anchor2.Sequence = 99
	if _, _, err := heads2.Read(ctx); err == nil {
		t.Fatal("expected ROLLBACK error when remote sequence lags anchor")
	} else {
		var se *SyncError
		if !errors.As(err, &se) || se.Code != "ROLLBACK" {
			t.Fatalf("expected SyncError(ROLLBACK), got %v", err)
		}
	}
}
