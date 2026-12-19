package upgrades

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestGitHubHelpersValidation(t *testing.T) {
	if got := ParseRepository("https://api.github.com/repos/EdgarLi-Xun/StockAI/releases"); got != "EdgarLi-Xun/StockAI" {
		t.Fatalf("unexpected repo: %q", got)
	}
	if got := ParseRepository("https://github.com/EdgarLi-Xun/StockAI"); got != "EdgarLi-Xun/StockAI" {
		t.Fatalf("unexpected web repo: %q", got)
	}
	for _, bad := range []string{"http://github.com/a/b", "https://evil.example/repos/a/b/releases", "https://user:pass@github.com/a/b"} {
		if got := ParseRepository(bad); got != "" {
			t.Fatalf("expected empty for %q, got %q", bad, got)
		}
	}
	if !IsAllowedGitHubAssetURL("https://github.com/EdgarLi-Xun/StockAI/releases/download/v4.1.0/StockAI-4.1.0-Setup.exe", false) {
		t.Fatal("expected official github download URL allowed")
	}
	if !IsAllowedGitHubAssetURL("https://objects.githubusercontent.com/github-production-release-asset/123?sig=abc", false) {
		t.Fatal("expected githubusercontent redirect allowed")
	}
	if IsAllowedGitHubAssetURL("https://evil.example/StockAI-4.1.0-Setup.exe", false) {
		t.Fatal("expected untrusted host rejected")
	}
	sum := sha256.Sum256([]byte("payload"))
	hexSum := hex.EncodeToString(sum[:])
	got, err := ParseGNUChecksum([]byte(hexSum+"  StockAI-4.1.0-Setup.exe\n"), "StockAI-4.1.0-Setup.exe")
	if err != nil || got != hexSum {
		t.Fatalf("ParseGNUChecksum failed: %v got=%q", err, got)
	}
	if _, err := ParseGNUChecksum([]byte(hexSum+"  Other.exe\n"), "StockAI-4.1.0-Setup.exe"); err == nil {
		t.Fatal("expected mismatched filename error")
	}
	if _, err := ParseGNUChecksum([]byte(hexSum+"  StockAI-4.1.0-Setup.exe\r\n"), "StockAI-4.1.0-Setup.exe"); err == nil {
		t.Fatal("expected CRLF rejection")
	}
}

func TestGitHubCheckPrepareDownloadPreflightAndCleanup(t *testing.T) {
	payload := []byte("fake-setup-exe-bytes-for-checksum-verification")
	sum := sha256.Sum256(payload)
	hexSum := hex.EncodeToString(sum[:])
	badSum := false

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/EdgarLi-Xun/StockAI/releases":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"tag_name": "v4.9.0", "draft": true, "prerelease": false, "assets": []any{}},
				{"tag_name": "v4.2.0-beta.1", "draft": false, "prerelease": true, "assets": []any{
					map[string]any{"name": "StockAI-4.2.0-beta.1-Setup.exe", "state": "uploaded", "size": len(payload)},
				}},
				{"tag_name": "v4.1.0", "draft": false, "prerelease": false, "published_at": "2026-12-19T00:00:00Z", "assets": []any{
					map[string]any{"name": "StockAI-4.1.0-Setup.exe", "state": "uploaded", "size": len(payload)},
				}},
			})
		case "/v4.1.0/StockAI-4.1.0-Setup.exe.sha256":
			if badSum {
				_, _ = w.Write([]byte("0000000000000000000000000000000000000000000000000000000000000000  StockAI-4.1.0-Setup.exe\n"))
				return
			}
			_, _ = w.Write([]byte(fmt.Sprintf("%s  StockAI-4.1.0-Setup.exe\n", hexSum)))
		case "/v4.1.0/StockAI-4.1.0-Setup.exe":
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	tmp := t.TempDir()
	ws := filepath.Join(tmp, "ws")
	ctrl := filepath.Join(tmp, "ctrl")
	_ = os.MkdirAll(ws, 0o700)
	_ = os.MkdirAll(ctrl, 0o700)

	mgr, err := NewManager(ManagerConfig{
		Folder:               filepath.Join(ctrl, "upgrades"),
		WorkspaceDir:         ws,
		ControlDir:           ctrl,
		StateKey:             []byte("0123456789abcdef0123456789abcdef"),
		GitHubAPIBase:        ts.URL,
		GitHubDownloadBase:   ts.URL,
		AllowLoopbackForTest: true,
		Target: Target{
			Component:    "desktop",
			Platform:     "windows",
			Architecture: "amd64",
			Form:         "exe",
			Version:      "4.0.1",
			Capabilities: map[string]int{"schema": 3, "api": 1, "sync": 1},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	now := time.Now().UTC()
	rec, err := mgr.CheckUpdates(ctx, false, now)
	if err != nil {
		t.Fatal(err)
	}
	if rec["status"] != "download_available" {
		t.Fatalf("expected download_available, got %#v", rec)
	}
	rel := rec["release"].(map[string]any)
	if rel["version"] != "4.1.0" {
		t.Fatalf("expected stable 4.1.0 ignoring draft/prerelease, got %#v", rel)
	}

	// Verify automatic check cooldown returns cached record.
	if rec2, err := mgr.CheckUpdates(ctx, true, now.Add(time.Hour)); err != nil || rec2["status"] != "download_available" {
		t.Fatalf("expected cooldown reuse, got %#v err=%v", rec2, err)
	}

	tx, err := mgr.PrepareLocal(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	id := tx["id"].(string)
	dlTx, err := mgr.DownloadPackage(ctx, id)
	if err != nil {
		t.Fatalf("DownloadPackage failed: %v", err)
	}
	if dlTx["status"] != "verified" {
		t.Fatalf("expected verified, got %#v", dlTx)
	}

	preTx, err := mgr.Preflight(id, true, now)
	if err != nil {
		t.Fatalf("Preflight failed: %v", err)
	}
	if preTx["status"] != "waiting_confirmation" {
		t.Fatalf("expected waiting_confirmation, got %#v", preTx)
	}

	// Expired download cache cleanup should delete old dir while keeping active tx.
	oldDir := filepath.Join(ctrl, "upgrades", "downloads", "expiredtx123")
	_ = os.MkdirAll(oldDir, 0o700)
	oldFile := filepath.Join(oldDir, "payload.exe")
	_ = os.WriteFile(oldFile, []byte("old"), 0o600)
	oldTime := now.Add(-40 * 24 * time.Hour)
	_ = os.Chtimes(oldFile, oldTime, oldTime)
	_ = os.Chtimes(oldDir, oldTime, oldTime)

	cleanRes, err := mgr.CleanupCache(true, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(cleanRes["files"].([]string)) != 1 {
		t.Fatalf("expected 1 expired dir cleaned, got %#v", cleanRes)
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatal("expected expired dir removed")
	}
	if _, err := os.Stat(mgr.PackagePath(id)); err != nil {
		t.Fatal("active tx download must be preserved")
	}
}
