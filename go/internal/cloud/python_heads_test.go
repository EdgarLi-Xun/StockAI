package cloud

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
)

func TestPythonOrderedControlHeadsVerify(t *testing.T) {
	store, keys, journal, ctrl, _ := setupTestCloudEnv(t)

	writePythonOrderedHead(t, journal.Head, keys, fmt.Sprintf(
		`{"site_id":%s,"seq":0,"chain":"","key_version":%d}`,
		mustJSONString(t, store.SiteID), keys.Active,
	))
	if _, err := journal.Verify(); err != nil {
		t.Fatalf("python-ordered erasure head should verify: %v", err)
	}

	writePythonOrderedHead(t, ctrl.Head, keys, fmt.Sprintf(
		`{"site":%s,"seq":0,"chain":"","key_version":%d}`,
		mustJSONString(t, store.SiteID), keys.Active,
	))
	if _, _, err := ctrl.Verify(); err != nil {
		t.Fatalf("python-ordered research head should verify: %v", err)
	}

	raw, err := os.ReadFile(journal.Head)
	if err != nil {
		t.Fatal(err)
	}
	tampered := strings.Replace(string(raw), `"signature":"`, `"signature":"00`, 1)
	if err := os.WriteFile(journal.Head, []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.Verify(); err == nil || !strings.Contains(err.Error(), "签名校验失败") {
		t.Fatalf("tampered python-ordered head should fail, got %v", err)
	}
}

func TestPythonOrderedPendingSwapSignature(t *testing.T) {
	store, keys, _, _, _ := setupTestCloudEnv(t)
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	payload := fmt.Sprintf(
		`{"target":%s,"old":%s,"prepared":%s,"site_id":%s,"key_version":%d}`,
		mustJSONString(t, dataDir),
		mustJSONString(t, filepath.Join(root, "old")),
		mustJSONString(t, filepath.Join(root, "prepared")),
		mustJSONString(t, store.SiteID),
		keys.Active,
	)
	sig, err := keys.Sign(payload, keys.Active)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(store.Cfg.ErasuresDir, "pending-swap.json")
	full := strings.TrimSuffix(payload, "}") + `,"signature":` + mustJSONString(t, sig) + "}"
	if err := os.WriteFile(marker, []byte(full), 0o600); err != nil {
		t.Fatal(err)
	}

	err = RecoverSwap(Config{DataDir: dataDir, ErasuresDir: store.Cfg.ErasuresDir}, keys)
	if err == nil || !strings.Contains(err.Error(), "路径校验失败") {
		t.Fatalf("python-ordered pending swap should pass signature and fail path check, got %v", err)
	}
}

func writePythonOrderedHead(t *testing.T, path string, keys *core.Keyring, payload string) {
	t.Helper()
	sig, err := keys.Sign(payload, keys.Active)
	if err != nil {
		t.Fatal(err)
	}
	full := strings.TrimSuffix(payload, "}") + `,"signature":` + mustJSONString(t, sig) + "}"
	if err := os.WriteFile(path, []byte(full), 0o600); err != nil {
		t.Fatal(err)
	}
}

func mustJSONString(t *testing.T, value string) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
