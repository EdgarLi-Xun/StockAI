package upgrades

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
)

func TestVersionsAndUpgradeOrder(t *testing.T) {
	v1, err := ParseVersion("3.2.0-alpha.1")
	if err != nil {
		t.Fatal(err)
	}
	v2, err := ParseVersion("3.2.0-alpha.2")
	if err != nil {
		t.Fatal(err)
	}
	v3, err := ParseVersion("3.2.0-alpha.beta")
	if err != nil {
		t.Fatal(err)
	}
	v4, err := ParseVersion("3.2.0")
	if err != nil {
		t.Fatal(err)
	}
	v4Meta, err := ParseVersion("3.2.0+build.99")
	if err != nil {
		t.Fatal(err)
	}
	if !(v1.Compare(v2) < 0 && v2.Compare(v3) < 0 && v3.Compare(v4) < 0 && v4.Compare(v4Meta) == 0) {
		t.Fatalf("unexpected semver ordering")
	}
	if _, err := ParseVersion("3.2.0-01"); err == nil {
		t.Fatalf("expected leading zero numeric prerelease to fail")
	}
	if _, err := ParseVersion("03.2.0"); err == nil {
		t.Fatalf("expected leading zero major to fail")
	}

	// Online compatible order: hub must upgrade first so cloud can talk to sync=2.
	releases := map[string]ReleaseOrderSpec{
		"cloud": {
			Provides: map[string]int{"sync": 2},
			Peers: map[string]map[string]any{
				"hub": {"sync": map[string]any{"min": 2, "max": 2}},
			},
		},
		"hub": {
			Provides: map[string]int{"sync": 2},
			Peers: map[string]map[string]any{
				"cloud": {"sync": map[string]any{"min": 1, "max": 2}},
			},
		},
	}
	current := map[string]map[string]int{
		"cloud": {"sync": 1},
		"hub":   {"sync": 1},
	}
	res := UpgradeOrder(releases, current)
	if res.MaintenanceAll || len(res.Order) != 2 || res.Order[0] != "hub" || res.Order[1] != "cloud" {
		t.Fatalf("unexpected upgrade order: %+v", res)
	}

	// Mutually incompatible intermediate state requires maintenance_all.
	releases["hub"].Peers["cloud"] = map[string]map[string]any{"sync": {"min": 2, "max": 2}}["sync"]
	res2 := UpgradeOrder(releases, current)
	if !res2.MaintenanceAll {
		t.Fatalf("expected maintenance_all=true, got %+v", res2)
	}
}

func TestStateAppendCrashTailTamperAndRollback(t *testing.T) {
	dir := t.TempDir()
	key := make([]byte, 32)
	_, _ = rand.Read(key)

	st, err := NewState(dir, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Put("slot_a", map[string]any{"count": 1}); err != nil {
		t.Fatal(err)
	}
	if err := st.Put("slot_b", "hello"); err != nil {
		t.Fatal(err)
	}
	// Mutating returned value must not corrupt in-memory cache.
	gotA, ok, err := st.Get("slot_a")
	if err != nil || !ok {
		t.Fatalf("get slot_a failed: %v %v", ok, err)
	}
	gotA.(map[string]any)["count"] = 999
	gotA2, _, _ := st.Get("slot_a")
	if v, _ := asStrictInt(gotA2.(map[string]any)["count"]); v != 1 {
		t.Fatalf("deep copy failed, got %v", v)
	}

	// Simulate partial crash write (trailing bytes without newline) -> should truncate cleanly.
	f, err := os.OpenFile(filepath.Join(dir, "history.jsonl"), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte(`{"seq":3,"partial":`))
	_ = f.Close()

	st2, err := NewState(dir, key)
	if err != nil {
		t.Fatalf("expected incomplete tail to recover cleanly, got %v", err)
	}
	if v, ok, _ := st2.Get("slot_b"); !ok || v != "hello" {
		t.Fatalf("unexpected slot_b after recovery: %v %v", v, ok)
	}

	// Save anchor at seq=2, add seq=3, then overwrite history with seq=2 snapshot to simulate rollback.
	histAt2, _ := os.ReadFile(filepath.Join(dir, "history.jsonl"))
	if err := st2.Put("slot_c", true); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "history.jsonl"), histAt2, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewState(dir, key); err == nil || !strings.Contains(err.Error(), "回退") {
		t.Fatalf("expected rollback detection, got %v", err)
	}
}

func makeRootAndKeys(t *testing.T, version int, priv ed25519.PrivateKey) (map[string]any, string) {
	t.Helper()
	pub := priv.Public().(ed25519.PublicKey)
	entry, keyid, err := core.Ed25519PublicKeyEntry(pub)
	if err != nil {
		t.Fatal(err)
	}
	root := map[string]any{
		"_type":   "stockai-root/1",
		"version": version,
		"expires": "2099-12-31T23:59:59+00:00",
		"keys":    map[string]any{keyid: entry},
		"roles": map[string]any{
			"root":     map[string]any{"keyids": []any{keyid}, "threshold": 1},
			"releases": map[string]any{"keyids": []any{keyid}, "threshold": 1},
		},
	}
	return root, keyid
}

func makeReleaseSigned(seq int, ver, minSrc, pkgSHA string, pkgSize int) map[string]any {
	return map[string]any{
		"_type":          "stockai-release/1",
		"component":      "desktop",
		"platform":       "windows",
		"architecture":   "amd64",
		"form":           "exe",
		"channel":        "stable",
		"sequence":       seq,
		"version":        ver,
		"minimum_source": minSrc,
		"expires":        "2099-12-31T23:59:59+00:00",
		"accepts": map[string]any{
			"schema": map[string]any{"min": 1, "max": 2},
			"api":    map[string]any{"min": 1, "max": 1},
			"sync":   map[string]any{"min": 1, "max": 1},
		},
		"provides": map[string]any{
			"schema": 2,
			"api":    1,
			"sync":   1,
		},
		"migration": "none",
		"rollback":  map[string]any{"supported": true},
		"package": map[string]any{
			"url":    "https://releases.stockai.example/StockAI-" + ver + "-Setup.exe",
			"size":   pkgSize,
			"sha256": pkgSHA,
		},
	}
}

func TestTrustGoldenRootRotationReplayAndDowngrade(t *testing.T) {
	// Load Python-generated golden Ed25519 root envelope and seed.
	rawGolden, err := os.ReadFile(filepath.Join("..", "..", "testdata", "golden", "crypto.json"))
	if err != nil {
		t.Fatal(err)
	}
	var golden map[string]any
	if err := core.DecodeJSONUseNumber(rawGolden, &golden); err != nil {
		t.Fatal(err)
	}
	ed := golden["ed25519_trust"].(map[string]any)
	seedBytes, err := base64.StdEncoding.DecodeString(ed["seed_b64"].(string))
	if err != nil {
		t.Fatal(err)
	}
	priv1 := ed25519.NewKeyFromSeed(seedBytes)
	rootEnv1 := ed["root_envelope"].(map[string]any)

	dir := t.TempDir()
	rootPath := filepath.Join(dir, "root.json")
	rootRaw, _ := core.CanonicalJSON(rootEnv1)
	if err := os.WriteFile(rootPath, rootRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	stateKey := make([]byte, 32)
	_, _ = rand.Read(stateKey)
	st, err := NewState(filepath.Join(dir, "state"), stateKey)
	if err != nil {
		t.Fatal(err)
	}

	trust, err := NewTrust(st, rootPath)
	if err != nil {
		t.Fatalf("NewTrust failed with golden Python root: %v", err)
	}

	target := Target{
		Component:    "desktop",
		Platform:     "windows",
		Architecture: "amd64",
		Form:         "exe",
		Version:      "3.2.29",
		Capabilities: map[string]int{"schema": 2, "api": 1, "sync": 1},
	}
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	shaA := strings.Repeat("a", 64)

	// Valid release sequence=2.
	rel2Env, err := SignEnvelope(makeReleaseSigned(2, "3.2.30", "3.2.0", shaA, 1024), []ed25519.PrivateKey{priv1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := trust.Release(rel2Env, target, now); err != nil {
		t.Fatalf("expected valid release to succeed, got %v", err)
	}

	// Replay sequence=1 must fail with REPLAY.
	rel1Env, _ := SignEnvelope(makeReleaseSigned(1, "3.2.30", "3.2.0", shaA, 1024), []ed25519.PrivateKey{priv1})
	if _, err := trust.Release(rel1Env, target, now); err == nil || err.(*UpgradeError).Code != "REPLAY" {
		t.Fatalf("expected REPLAY for lower sequence, got %v", err)
	}

	// Downgrade (3.2.28 < 3.2.29) with higher sequence=3 must fail with DOWNGRADE.
	relDown, _ := SignEnvelope(makeReleaseSigned(3, "3.2.28", "3.2.0", shaA, 1024), []ed25519.PrivateKey{priv1})
	if _, err := trust.Release(relDown, target, now); err == nil || err.(*UpgradeError).Code != "DOWNGRADE" {
		t.Fatalf("expected DOWNGRADE, got %v", err)
	}

	// Rotate root from v1 -> v2 signed by both priv1 and new priv2.
	_, priv2, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	root2Signed, _ := makeRootAndKeys(t, 2, priv2)
	root2Env, err := SignEnvelope(root2Signed, []ed25519.PrivateKey{priv1, priv2})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := trust.Rotate([]map[string]any{root2Env}, now); err != nil {
		t.Fatalf("root rotation failed: %v", err)
	}

	// Old priv1 can no longer sign releases after rotation.
	relOldKey, _ := SignEnvelope(makeReleaseSigned(3, "3.2.31", "3.2.0", shaA, 1024), []ed25519.PrivateKey{priv1})
	if _, err := trust.Release(relOldKey, target, now); err == nil || err.(*UpgradeError).Code != "UNTRUSTED" {
		t.Fatalf("expected UNTRUSTED after rotation, got %v", err)
	}

	// New priv2 can sign sequence=3.
	relNewKey, _ := SignEnvelope(makeReleaseSigned(3, "3.2.31", "3.2.0", shaA, 1024), []ed25519.PrivateKey{priv2})
	if _, err := trust.Release(relNewKey, target, now); err != nil {
		t.Fatalf("expected new root key release to pass, got %v", err)
	}
}

type fakeRunner struct {
	probeFail  bool
	activated  bool
	rolledBack bool
	stoppedNew bool
}

func (r *fakeRunner) Prepare(tx map[string]any, packagePath string) (map[string]any, error) {
	return map[string]any{"path": packagePath}, nil
}
func (r *fakeRunner) Probe(tx map[string]any, installed map[string]any) (HealthReport, error) {
	return HealthReport{
		Version:      tx["target_version"].(string),
		Component:    "desktop",
		Capabilities: map[string]int{"schema": 2, "api": 1, "sync": 1},
		Database:     !r.probeFail,
		Archives:     true,
		Control:      true,
		Frontend:     true,
		Protocol:     true,
	}, nil
}
func (r *fakeRunner) Activate(tx map[string]any, installed map[string]any) error {
	r.activated = true
	return nil
}
func (r *fakeRunner) StopNew(tx map[string]any) error {
	r.stoppedNew = true
	return nil
}
func (r *fakeRunner) Rollback(tx map[string]any) error {
	r.rolledBack = true
	return nil
}

type fakeCheckpoints struct {
	made     int
	restored int
}

func (c *fakeCheckpoints) CheckMaterials() error { return nil }
func (c *fakeCheckpoints) Make(txID string) (map[string]any, error) {
	c.made++
	return map[string]any{"id": "cp-" + txID}, nil
}
func (c *fakeCheckpoints) Restore(checkpoint map[string]any) error {
	c.restored++
	return nil
}

func TestManagerExecuteSuccessAndAutoRollback(t *testing.T) {
	dir := t.TempDir()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	rootSigned, _ := makeRootAndKeys(t, 1, priv)
	rootEnv, _ := SignEnvelope(rootSigned, []ed25519.PrivateKey{priv})
	rootPath := filepath.Join(dir, "root.json")
	rootRaw, _ := core.CanonicalJSON(rootEnv)
	_ = os.WriteFile(rootPath, rootRaw, 0o600)

	stateKey := make([]byte, 32)
	_, _ = rand.Read(stateKey)
	wsDir := filepath.Join(dir, "data")
	ctrlDir := filepath.Join(dir, "erasures")
	_ = os.MkdirAll(wsDir, 0o700)
	_ = os.MkdirAll(ctrlDir, 0o700)

	cp := &fakeCheckpoints{}
	maint := false
	mgr, err := NewManager(ManagerConfig{
		Folder:       filepath.Join(dir, "upgrades"),
		WorkspaceDir: wsDir,
		ControlDir:   ctrlDir,
		RootFile:     rootPath,
		StateKey:     stateKey,
		Target: Target{
			Component:    "desktop",
			Platform:     "windows",
			Architecture: "amd64",
			Form:         "exe",
			Version:      "3.2.29",
			Capabilities: map[string]int{"schema": 2, "api": 1, "sync": 1},
		},
		Checkpoints: cp,
		OnMaintenance: func(enabled bool) error {
			maint = enabled
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	payload := []byte("stockai-signed-installer-payload-bytes")
	sum := sha256.Sum256(payload)
	shaHex := hex.EncodeToString(sum[:])
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	// 1. Failing probe must automatically roll back and restore checkpoint.
	relFail, _ := SignEnvelope(makeReleaseSigned(1, "3.2.30", "3.2.0", shaHex, len(payload)), []ed25519.PrivateKey{priv})
	tx1, err := mgr.PlanSigned(relFail, now)
	if err != nil {
		t.Fatal(err)
	}
	tx1ID := tx1["id"].(string)
	if _, err := mgr.UploadChunk(tx1ID, 0, payload[:10]); err != nil {
		t.Fatal(err)
	}
	if txUp, err := mgr.UploadChunk(tx1ID, 10, payload[10:]); err != nil || txUp["status"] != "verified" {
		t.Fatalf("upload failed: %v %v", txUp, err)
	}
	failRunner := &fakeRunner{probeFail: true}
	res1, err := mgr.Execute(tx1ID, tx1["confirmation"].(string), failRunner, "admin", now)
	if err != nil {
		t.Fatal(err)
	}
	if res1["status"] != "rolled_back" || !failRunner.stoppedNew || !failRunner.rolledBack || cp.restored != 1 || maint {
		t.Fatalf("expected clean auto-rollback, got status=%v runner=%+v restored=%d maint=%v", res1["status"], failRunner, cp.restored, maint)
	}

	// 2. Successful upgrade activates and blocks post-write rollback with WRITES.
	relOK, _ := SignEnvelope(makeReleaseSigned(2, "3.2.31", "3.2.0", shaHex, len(payload)), []ed25519.PrivateKey{priv})
	tx2, err := mgr.PlanSigned(relOK, now)
	if err != nil {
		t.Fatal(err)
	}
	tx2ID := tx2["id"].(string)
	if _, err := mgr.UploadChunk(tx2ID, 0, payload); err != nil {
		t.Fatal(err)
	}
	okRunner := &fakeRunner{}
	res2, err := mgr.Execute(tx2ID, tx2["confirmation"].(string), okRunner, "admin", now)
	if err != nil {
		t.Fatal(err)
	}
	if res2["status"] != "succeeded" || !okRunner.activated || maint {
		t.Fatalf("expected succeeded upgrade, got %+v maint=%v", res2, maint)
	}
	if _, err := mgr.Rollback(tx2ID, tx2["confirmation"].(string), okRunner); err == nil || err.(*UpgradeError).Code != "WRITES" {
		t.Fatalf("expected WRITES refusal after writes_opened, got %v", err)
	}
}
