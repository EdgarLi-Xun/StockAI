package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/EdgarLi-Xun/StockAI/go/internal/cloud"
	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/EdgarLi-Xun/StockAI/go/internal/desktop"
	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

// DesktopApp exposes pinned native Windows desktop capabilities to Wails WebView2 (window.go.main.DesktopApp).
type DesktopApp struct {
	ctx        context.Context
	home       string
	localURL   string
	remoteURL  string
	vault      *desktop.LoginVault
	runtime    *cloud.Runtime
	tray       *desktop.Tray
	quittingMu sync.Mutex
	quitting   bool
}

// NewDesktopApp creates a DesktopApp bound to workspace home and Credential Manager scope.
func NewDesktopApp(home, localURL, remoteURL, credScope string, rt *cloud.Runtime) (*DesktopApp, error) {
	vault, err := desktop.NewLoginVault(credScope)
	if err != nil {
		return nil, err
	}
	return &DesktopApp{
		home:      home,
		localURL:  localURL,
		remoteURL: remoteURL,
		vault:     vault,
		runtime:   rt,
	}, nil
}

func (a *DesktopApp) startup(ctx context.Context) {
	a.ctx = ctx
}

func (a *DesktopApp) beforeClose(ctx context.Context) (prevent bool) {
	a.quittingMu.Lock()
	q := a.quitting
	a.quittingMu.Unlock()
	if q {
		return false
	}
	// Closing the window hides it to the system tray so scheduled research tasks keep running.
	wailsruntime.WindowHide(ctx)
	return true
}

// RequestQuit triggers a real application exit (invoked from tray menu "退出 StockAI").
func (a *DesktopApp) RequestQuit() {
	a.quittingMu.Lock()
	a.quitting = true
	a.quittingMu.Unlock()
	if a.ctx != nil {
		wailsruntime.Quit(a.ctx)
	}
}

// ShowAndFocus restores and focuses the Wails desktop window (invoked by tray or Named Pipe single-instance).
func (a *DesktopApp) ShowAndFocus() {
	if a.ctx == nil {
		return
	}
	wailsruntime.WindowUnminimise(a.ctx)
	wailsruntime.WindowShow(a.ctx)
}

// ReadLogin reads saved autofill credentials from Windows Credential Manager and returns JSON matching frontend/src/loginCredentials.ts.
func (a *DesktopApp) ReadLogin() string {
	login, err := a.vault.Read()
	if err != nil {
		return marshalBridgeReply(false, nil, "无法访问本机保存的账号密码，请手动填写或稍后重试")
	}
	return marshalBridgeReply(true, login, "")
}

// SaveLogin stores email & password in Windows Credential Manager (never plaintext disk storage).
func (a *DesktopApp) SaveLogin(email, password string) string {
	if err := a.vault.Save(email, password); err != nil {
		return marshalBridgeReply(false, nil, "账号或密码保存失败，请检查格式或重试")
	}
	return marshalBridgeReply(true, nil, "")
}

// ClearLogin removes saved credentials from Windows Credential Manager.
func (a *DesktopApp) ClearLogin() string {
	if err := a.vault.Clear(); err != nil {
		return marshalBridgeReply(false, nil, "清除保存的登录记录失败")
	}
	return marshalBridgeReply(true, nil, "")
}

// OpenExternal opens an http/https URL in the user's system browser.
func (a *DesktopApp) OpenExternal(rawURL string) error {
	return desktop.OpenExternalURL(rawURL)
}

// OpenInBrowser opens the running local web workbench URL in the user's system browser.
func (a *DesktopApp) OpenInBrowser() error {
	target := a.localURL
	if a.remoteURL != "" {
		target = a.remoteURL
	}
	return desktop.OpenExternalURL(target)
}

// SaveExportFile opens a native Save File dialog and writes base64-encoded export bytes atomically.
func (a *DesktopApp) SaveExportFile(defaultFilename, contentBase64 string) (string, error) {
	if a.ctx == nil {
		return "", errors.New("桌面窗口尚未就绪")
	}
	data, err := base64.StdEncoding.DecodeString(contentBase64)
	if err != nil {
		return "", errors.New("导出文件内容无效")
	}
	chosen, err := wailsruntime.SaveFileDialog(a.ctx, wailsruntime.SaveDialogOptions{
		Title:           "保存导出文件",
		DefaultFilename: filepath.Base(defaultFilename),
	})
	if err != nil || chosen == "" {
		return "", err
	}
	if err := core.AtomicPrivate(chosen, data); err != nil {
		return "", err
	}
	return chosen, nil
}

// GetDesktopInfo returns workspace path, URL, autostart state, and desktop mode metadata.
func (a *DesktopApp) GetDesktopInfo() map[string]any {
	return map[string]any{
		"version":    cloud.Version,
		"workspace":  a.home,
		"local_url":  a.localURL,
		"remote_url": a.remoteURL,
		"autostart":  desktop.IsAutostartEnabled(),
		"mode":       desktop.ReadDesktopMode(a.home),
	}
}

// SetAutostart enables or disables HKCU Windows logon autostart (--tray).
func (a *DesktopApp) SetAutostart(enabled bool) (bool, error) {
	if err := desktop.SetAutostartEnabled(enabled, ""); err != nil {
		return false, err
	}
	return desktop.IsAutostartEnabled(), nil
}

// SwitchToRemote persists remote HTTPS desktop mode for next launch.
func (a *DesktopApp) SwitchToRemote(rawURL, account string) error {
	orig, err := desktop.RemoteOrigin(rawURL)
	if err != nil {
		return err
	}
	return desktop.SaveDesktopMode(a.home, desktop.DesktopModeConfig{
		Mode:    "remote",
		URL:     orig,
		Account: strings.TrimSpace(account),
	})
}

// SwitchToLocal persists local independent desktop mode for next launch.
func (a *DesktopApp) SwitchToLocal() error {
	return desktop.SaveDesktopMode(a.home, desktop.DesktopModeConfig{Mode: "local"})
}

func marshalBridgeReply(ok bool, login *desktop.SavedLogin, errMsg string) string {
	out := map[string]any{"ok": ok}
	if ok {
		out["login"] = login
	}
	if errMsg != "" {
		out["error"] = errMsg
	}
	b, _ := json.Marshal(out)
	return string(b)
}

// wailsInProcessHandler adapts Wails's in-process AssetServer request (origin http://wails.localhost)
// into a loopback request for cloud.Server without relaxing cloud.Server's Origin/CSRF/LAN guards.
func wailsInProcessHandler(localPort int, cloudHandler http.Handler) http.Handler {
	localHost := fmt.Sprintf("127.0.0.1:%d", localPort)
	localOrigin := "http://" + localHost
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cloned := r.Clone(r.Context())
		cloned.RemoteAddr = "127.0.0.1:0"
		// Only rewrite Origin/Host when request genuinely comes from Wails's in-process WebView2 host.
		hostLower := strings.ToLower(cloned.Host)
		if hostLower == "wails.localhost" || strings.HasPrefix(hostLower, "wails.localhost:") || hostLower == "" {
			cloned.Host = localHost
		}
		orig := strings.TrimRight(strings.ToLower(cloned.Header.Get("Origin")), "/")
		if orig == "http://wails.localhost" || strings.HasPrefix(orig, "http://wails.localhost:") || orig == "wails://wails.localhost" {
			cloned.Header = cloned.Header.Clone()
			cloned.Header.Set("Origin", localOrigin)
		}
		cloudHandler.ServeHTTP(w, cloned)
	})
}

func writeJSONFile(path string, v any) {
	if path == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	b, _ := json.MarshalIndent(v, "", "  ")
	_ = os.WriteFile(path, b, 0o600)
}
