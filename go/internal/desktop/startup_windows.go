//go:build windows

package desktop

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows/registry"
)

const (
	RunSubkey      = `Software\Microsoft\Windows\CurrentVersion\Run`
	RunValueName   = "StockAI"
)

// StartupCommand builds the HKCU Run command string matching desktop/startup.py.
func StartupCommand(executable string) (string, error) {
	if strings.TrimSpace(executable) == "" {
		exe, err := os.Executable()
		if err != nil {
			return "", err
		}
		executable = exe
	}
	abs, err := filepath.Abs(executable)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(`"%s" --tray`, abs), nil
}

// IsAutostartEnabled reports whether HKCU\...\Run\StockAI is configured.
func IsAutostartEnabled() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, RunSubkey, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer func() { _ = k.Close() }()
	val, _, err := k.GetStringValue(RunValueName)
	return err == nil && strings.TrimSpace(val) != ""
}

// SetAutostartEnabled creates or removes HKCU\...\Run\StockAI for the current Windows user.
func SetAutostartEnabled(enabled bool, executable string) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, RunSubkey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer func() { _ = k.Close() }()
	if !enabled {
		if err := k.DeleteValue(RunValueName); err != nil && !errors.Is(err, registry.ErrNotExist) {
			return err
		}
		return nil
	}
	cmd, err := StartupCommand(executable)
	if err != nil {
		return err
	}
	return k.SetStringValue(RunValueName, cmd)
}
