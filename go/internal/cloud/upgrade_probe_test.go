package cloud

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestRunUpgradeProbeMatchesV32Protocol(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "live")
	erasuresDir := filepath.Join(tmp, "control")
	keyFile := filepath.Join(tmp, "secrets", "keys.json")
	staticDir := filepath.Join(tmp, "dist-public")

	if err := os.MkdirAll(filepath.Join(staticDir, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	indexBytes := []byte("<!doctype html><html><body><script src=\"/assets/app.js\"></script></body></html>")
	jsBytes := []byte("console.log('stockai');")
	_ = os.WriteFile(filepath.Join(staticDir, "index.html"), indexBytes, 0o644)
	_ = os.WriteFile(filepath.Join(staticDir, "assets", "app.js"), jsBytes, 0o644)
	sumHex := func(b []byte) string {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}
	manifestBytes, _ := json.Marshal(map[string]any{
		"version": Version,
		"files": map[string]string{
			"index.html":    sumHex(indexBytes),
			"assets/app.js": sumHex(jsBytes),
		},
	})
	_ = os.WriteFile(filepath.Join(staticDir, "version.json"), manifestBytes, 0o644)

	// Initialize workspace cleanly like an existing v3.2.x desktop installation.
	cfg := Config{
		DataDir:         dataDir,
		ErasuresDir:     erasuresDir,
		KeyFile:         keyFile,
		PublicURL:       "http://127.0.0.1:8765",
		DevMode:         true,
		DesktopMode:     true,
		DesktopInstance: "probe1",
		Background:      false,
		StaticDir:       staticDir,
	}
	if _, err := RunOfflineCLI(ctx, cfg, []string{"init", "--email", "owner@stockai.test"}, func() (string, error) {
		return "OwnerPass-2026-Strong!", nil
	}); err != nil {
		t.Fatalf("init workspace failed: %v", err)
	}
	rt, err := StartRuntime(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}

	probeCfgPath := filepath.Join(tmp, "probe-config.json")
	probeResPath := filepath.Join(tmp, "probe-result.json")
	pcfgBytes, _ := json.Marshal(UpgradeProbeConfig{
		Component:       "desktop",
		Data:            dataDir,
		Erasures:        erasuresDir,
		KeyFile:         keyFile,
		PublicURL:       "http://127.0.0.1:8765",
		Dev:             true,
		ExpectedVersion: Version,
		Baseline:        map[string]int{"sim_orders": 0, "sim_ledger": 0, "personal_jobs": 0},
	})
	_ = os.WriteFile(probeCfgPath, pcfgBytes, 0o600)

	res, err := RunUpgradeProbe(ctx, probeCfgPath, probeResPath, staticDir)
	if err != nil {
		t.Fatalf("RunUpgradeProbe failed: %v", err)
	}
	for _, flag := range []string{"database", "archives", "control", "frontend", "protocol"} {
		if v, _ := res[flag].(bool); !v {
			t.Fatalf("expected %s=true, got %#v", flag, res[flag])
		}
	}
	if res["version"] != Version || res["component"] != "desktop" {
		t.Fatalf("unexpected identity: %#v", res)
	}
	caps := res["capabilities"].(map[string]any)
	if caps["schema"] != 3 || caps["api"] != 1 || caps["sync"] != 1 {
		t.Fatalf("unexpected capabilities: %#v", caps)
	}

	// Verify output file on disk is readable JSON matching Python manager.py expectations.
	diskBytes, err := os.ReadFile(probeResPath)
	if err != nil {
		t.Fatal(err)
	}
	var diskObj map[string]any
	if err := json.Unmarshal(diskBytes, &diskObj); err != nil {
		t.Fatal(err)
	}
	if diskObj["frontend"] != true || diskObj["database"] != true {
		t.Fatalf("unexpected disk probe result: %#v", diskObj)
	}

	// Verify version mismatch is strictly rejected.
	badCfgPath := filepath.Join(tmp, "probe-bad.json")
	badBytes, _ := json.Marshal(UpgradeProbeConfig{
		Component:       "desktop",
		Data:            dataDir,
		Erasures:        erasuresDir,
		KeyFile:         keyFile,
		PublicURL:       "http://127.0.0.1:8765",
		Dev:             true,
		ExpectedVersion: "9.9.9",
	})
	_ = os.WriteFile(badCfgPath, badBytes, 0o600)
	if _, err := RunUpgradeProbe(ctx, badCfgPath, filepath.Join(tmp, "bad-res.json"), staticDir); err == nil {
		t.Fatal("expected error for mismatched expected_version")
	}
}
