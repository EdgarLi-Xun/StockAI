package upgrades

import (
	"path/filepath"
	"testing"
)

func TestNewManagerOpensPythonAndDerivedUpgradeState(t *testing.T) {
	legacy := []byte("0123456789abcdef0123456789abcdef")
	derived := []byte("fedcba9876543210fedcba9876543210")

	pythonDir := filepath.Join(t.TempDir(), "upgrades")
	st, err := NewState(pythonDir, legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Put("settings", map[string]any{"channel": "stable"}); err != nil {
		t.Fatal(err)
	}
	mgr, err := NewManager(ManagerConfig{
		Folder:           pythonDir,
		WorkspaceDir:     t.TempDir(),
		ControlDir:       t.TempDir(),
		StateKey:         legacy,
		FallbackStateKey: derived,
		Target:           Target{Component: "desktop", Platform: "windows", Architecture: "amd64", Form: "exe", Version: "4.1.0"},
	})
	if err != nil {
		t.Fatalf("python-keyed upgrade state should open: %v", err)
	}
	if _, ok, err := mgr.State.Get("settings"); err != nil || !ok {
		t.Fatalf("python-keyed settings missing: ok=%v err=%v", ok, err)
	}

	derivedDir := filepath.Join(t.TempDir(), "upgrades")
	st, err = NewState(derivedDir, derived)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Put("settings", map[string]any{"channel": "stable"}); err != nil {
		t.Fatal(err)
	}
	mgr, err = NewManager(ManagerConfig{
		Folder:           derivedDir,
		WorkspaceDir:     t.TempDir(),
		ControlDir:       t.TempDir(),
		StateKey:         legacy,
		FallbackStateKey: derived,
		Target:           Target{Component: "desktop", Platform: "windows", Architecture: "amd64", Form: "exe", Version: "4.1.0"},
	})
	if err != nil {
		t.Fatalf("derived-keyed upgrade state should open via fallback: %v", err)
	}
	if _, ok, err := mgr.State.Get("settings"); err != nil || !ok {
		t.Fatalf("derived-keyed settings missing: ok=%v err=%v", ok, err)
	}
}
