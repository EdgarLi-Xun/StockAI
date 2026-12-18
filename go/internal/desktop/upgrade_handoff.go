package desktop

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// OpenExternalURL opens a validated http/https URL in the user's default system browser,
// strictly rejecting file:, javascript:, or command-injection characters.
func OpenExternalURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return errors.New("仅允许在系统浏览器打开 http 或 https 链接")
	}
	clean := u.String()
	switch runtime.GOOS {
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", clean).Start()
	case "darwin":
		return exec.Command("open", clean).Start()
	default:
		return exec.Command("xdg-open", clean).Start()
	}
}

// HandoffUpgrade spawns a detached child of the current executable with --upgrade-helper
// so the parent process can exit cleanly and release service.lock before binary replacement.
func HandoffUpgrade(home, txID, confirmation string, clientOnly bool, remoteURL, remoteAccount string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	absHome, err := filepath.Abs(home)
	if err != nil {
		absHome = home
	}
	args := []string{
		"--upgrade-helper",
		"--home", absHome,
		"--id", txID,
		"--confirmation", confirmation,
		"--parent", fmt.Sprintf("%d", os.Getpid()),
	}
	if clientOnly {
		args = append(args, "--client-only", "--remote-url", remoteURL, "--remote-account", remoteAccount)
	}
	cmd := exec.Command(exe, args...)
	return cmd.Start()
}

// WaitForProcessExit polls/waits for pid to disappear (used by --upgrade-helper).
func WaitForProcessExit(pid int, timeout time.Duration) bool {
	if pid <= 0 {
		return true
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !processAlive(pid) {
			return true
		}
		time.Sleep(150 * time.Millisecond)
	}
	return !processAlive(pid)
}
