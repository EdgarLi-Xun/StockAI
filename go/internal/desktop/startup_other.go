//go:build !windows

package desktop

import "errors"

func StartupCommand(executable string) (string, error) {
	return `"` + executable + `" --tray`, nil
}

func IsAutostartEnabled() bool { return false }

func SetAutostartEnabled(enabled bool, executable string) error {
	return errors.New("开机登录自启仅支持 Windows 当前用户")
}
