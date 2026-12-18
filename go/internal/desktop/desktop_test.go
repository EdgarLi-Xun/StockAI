package desktop

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/cloud"
	"github.com/google/uuid"
)

func TestDesktopWorkspaceBootstrapAndConfig(t *testing.T) {
	home := t.TempDir()
	port, err := ChoosePort(18765)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := BootstrapDesktopWorkspace(context.Background(), home, port, false, "", "", "")
	if err != nil {
		t.Fatalf("BootstrapDesktopWorkspace failed: %v", err)
	}
	if !cfg.DesktopMode || !cfg.DevMode || !strings.HasPrefix(cfg.AgeRecipient, "age1") || len(cfg.DesktopInstance) != 24 {
		t.Fatalf("unexpected desktop config: %+v", cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("desktop config validation failed: %v", err)
	}
	for _, mustExist := range []string{
		filepath.Join(home, "secrets", "keys.json"),
		filepath.Join(home, "secrets", "backup-identity.txt"),
		filepath.Join(home, "control", "authority.sqlite3"),
		filepath.Join(home, "control", "erasure-head.json"),
		filepath.Join(home, "data", "stockai.sqlite3"),
	} {
		if _, err := os.Stat(mustExist); err != nil {
			t.Fatalf("expected bootstrapped file %s: %v", mustExist, err)
		}
	}

	// Verify StartRuntime boots cleanly on the bootstrapped workspace!
	rt, err := cloud.StartRuntime(context.Background(), cfg)
	if err != nil {
		t.Fatalf("StartRuntime on bootstrapped desktop workspace failed: %v", err)
	}
	_ = rt.Close()

	// Remote origin & profile_id validation.
	orig, err := RemoteOrigin("https://StockAI.Example.COM:443/")
	if err != nil || orig != "https://stockai.example.com" {
		t.Fatalf("unexpected remote origin: %q err=%v", orig, err)
	}
	if _, err := RemoteOrigin("http://insecure.example.com"); err == nil {
		t.Fatalf("expected http remote origin to be rejected")
	}
	pid1, err := RemoteProfileID("https://stockai.example.com", "Alice@Example.com")
	if err != nil || len(pid1) != 32 {
		t.Fatalf("unexpected profile id: %q err=%v", pid1, err)
	}
	pid2, _ := RemoteProfileID("https://stockai.example.com/", " alice@example.com ")
	if pid1 != pid2 {
		t.Fatalf("expected normalized profile ids to match: %s vs %s", pid1, pid2)
	}

	// DesktopMode persistence.
	if err := SaveDesktopMode(home, DesktopModeConfig{Mode: "remote", URL: orig, Account: "alice"}); err != nil {
		t.Fatal(err)
	}
	if got := ReadDesktopMode(home); got.Mode != "remote" || got.URL != orig {
		t.Fatalf("unexpected desktop mode: %+v", got)
	}
}

func TestWindowsCredentialManagerVaultRoundTrip(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-only advapi32 Credential Manager test")
	}
	scope := "stockai-unit-test-" + uuid.NewString()
	vault, err := NewLoginVault(scope)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = vault.Clear() }()

	got0, err := vault.Read()
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "access is denied") {
		t.Skip("Windows Credential Manager unavailable in restricted environment: " + err.Error())
	}
	if err != nil || got0 != nil {
		t.Fatalf("expected empty vault before save, got %+v err=%v", got0, err)
	}
	if err := vault.Save("Owner@Example.COM", "StockAI-Cred-Pass-2026!"); err != nil {
		t.Fatalf("CredWriteW failed: %v", err)
	}
	got, err := vault.Read()
	if err != nil || got == nil || got.Email != "owner@example.com" || got.Password != "StockAI-Cred-Pass-2026!" {
		t.Fatalf("CredReadW mismatch: got=%+v err=%v", got, err)
	}
	if err := vault.Clear(); err != nil {
		t.Fatalf("CredDeleteW failed: %v", err)
	}
	if got2, err := vault.Read(); err != nil || got2 != nil {
		t.Fatalf("expected empty vault after clear, got %+v err=%v", got2, err)
	}
}

func TestWindowsSingleInstanceNamedPipe(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-only Named Pipe test")
	}
	pipeName := "StockAI-Test-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	received := make(chan string, 1)

	si, already, err := AcquireSingleInstance(pipeName, "activate", func(msg string) {
		received <- msg
	})
	if err != nil || already || si == nil {
		t.Fatalf("first AcquireSingleInstance failed: already=%v err=%v", already, err)
	}
	defer func() { _ = si.Close() }()

	// Second acquisition must detect running instance and deliver "activate" over the pipe!
	si2, already2, err2 := AcquireSingleInstance(pipeName, "activate", nil)
	if err2 != nil || !already2 || si2 != nil {
		t.Fatalf("second AcquireSingleInstance expected already=true, got si2=%v already=%v err=%v", si2, already2, err2)
	}

	select {
	case msg := <-received:
		if msg != "activate" {
			t.Fatalf("expected 'activate', got %q", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for single-instance Named Pipe signal")
	}
}

func TestStartupCommandAndExternalURLGuard(t *testing.T) {
	cmd, err := StartupCommand(`C:\Program Files\StockAI\StockAI.exe`)
	if err != nil || !strings.HasSuffix(cmd, `StockAI.exe" --tray`) {
		t.Fatalf("unexpected startup command: %q err=%v", cmd, err)
	}
	if err := OpenExternalURL("javascript:alert(1)"); err == nil {
		t.Fatalf("expected javascript: URL to be rejected")
	}
	if err := OpenExternalURL("file:///C:/Windows/win.ini"); err == nil {
		t.Fatalf("expected file: URL to be rejected")
	}
}
