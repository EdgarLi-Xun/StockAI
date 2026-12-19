//go:build windows

package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"github.com/EdgarLi-Xun/StockAI/go/internal/cloud"
	"github.com/EdgarLi-Xun/StockAI/go/internal/desktop"
	"github.com/wailsapp/go-webview2/pkg/edge"
	"golang.org/x/sys/windows"
)

const (
	remWmDestroy = 0x0002
	remWmSize    = 0x0005
	remWmClose   = 0x0010
	remSwShow    = 5
	remWsOver    = 0x00CF0000
	remCwDefault = 0x80000000
)

var (
	remUser32        = windows.NewLazySystemDLL("user32.dll")
	remKernel32      = windows.NewLazySystemDLL("kernel32.dll")
	remGetModH       = remKernel32.NewProc("GetModuleHandleW")
	remRegClassEx    = remUser32.NewProc("RegisterClassExW")
	remCreateWinEx   = remUser32.NewProc("CreateWindowExW")
	remDefWinProc    = remUser32.NewProc("DefWindowProcW")
	remShowWindow    = remUser32.NewProc("ShowWindow")
	remUpdateWindow  = remUser32.NewProc("UpdateWindow")
	remPostQuitMsg   = remUser32.NewProc("PostQuitMessage")
	remGetMessage    = remUser32.NewProc("GetMessageW")
	remTranslateMsg  = remUser32.NewProc("TranslateMessage")
	remDispatchMsg   = remUser32.NewProc("DispatchMessageW")
	remLoadImageW    = remUser32.NewProc("LoadImageW")
	remLoadIconW     = remUser32.NewProc("LoadIconW")
	remActiveBrowser *edge.Chromium
)

type remWndClassExW struct {
	Size       uint32
	Style      uint32
	WndProc    uintptr
	ClsExtra   int32
	WndExtra   int32
	Instance   windows.Handle
	Icon       windows.Handle
	Cursor     windows.Handle
	Background windows.Handle
	MenuName   *uint16
	ClassName  *uint16
	IconSm     windows.Handle
}

type remMsg struct {
	Hwnd    windows.Handle
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	PtX     int32
	PtY     int32
}

type remoteBridgeMsg struct {
	ID       string `json:"id"`
	Op       string `json:"op"`
	Email    string `json:"email"`
	Password string `json:"password"`
}

func remoteOriginOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

func runRemoteWindow(home, orig, pid string, appInst *DesktopApp) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	pinnedOrigin := remoteOriginOf(orig)
	if pinnedOrigin == "" {
		return fmt.Errorf("无效的远程站点地址: %s", orig)
	}
	profileDir := filepath.Join(home, "webview2-remote", pid)
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		return err
	}

	hInst, _, _ := remGetModH.Call(0)
	cls, _ := syscall.UTF16PtrFromString("StockAIRemoteWindowClass")
	icon, _, _ := remLoadImageW.Call(hInst, 1, 1 /* IMAGE_ICON */, 0, 0, 0x00000040 /* LR_DEFAULTSIZE */)
	if icon == 0 {
		icon, _, _ = remLoadIconW.Call(0, 32512 /* IDI_APPLICATION */)
	}
	wc := remWndClassExW{
		Size:      uint32(unsafe.Sizeof(remWndClassExW{})),
		WndProc:   syscall.NewCallback(remoteWndProc),
		Instance:  windows.Handle(hInst),
		Icon:      windows.Handle(icon),
		IconSm:    windows.Handle(icon),
		ClassName: cls,
	}
	_, _, _ = remRegClassEx.Call(uintptr(unsafe.Pointer(&wc)))

	title, _ := syscall.UTF16PtrFromString(fmt.Sprintf("StockAI %s · 远程研究站点", cloud.Version))
	hwndRaw, _, _ := remCreateWinEx.Call(
		0, uintptr(unsafe.Pointer(cls)), uintptr(unsafe.Pointer(title)),
		remWsOver, remCwDefault, remCwDefault, 1440, 940,
		0, 0, hInst, 0,
	)
	if hwndRaw == 0 {
		return desktop.OpenExternalURL(orig)
	}
	_, _, _ = remShowWindow.Call(hwndRaw, remSwShow)
	_, _, _ = remUpdateWindow.Call(hwndRaw)

	chromium := edge.NewChromium()
	chromium.DataPath = profileDir
	chromium.SetErrorCallback(func(err error) {
		fmt.Fprintln(os.Stderr, "远程 WebView2 错误:", err)
	})
	remActiveBrowser = chromium
	defer func() {
		chromium.ShuttingDown()
		remActiveBrowser = nil
	}()

	chromium.MessageCallback = func(message string, _ *edge.ICoreWebView2, args *edge.ICoreWebView2WebMessageReceivedEventArgs) {
		// Server-side origin guard: only the pinned HTTPS origin may access Windows Credential Manager.
		if args != nil {
			src, err := args.GetSource()
			if err != nil || remoteOriginOf(src) != pinnedOrigin {
				return
			}
		}
		var req remoteBridgeMsg
		if err := json.Unmarshal([]byte(message), &req); err != nil || req.ID == "" {
			return
		}
		var reply string
		switch req.Op {
		case "read":
			reply = appInst.ReadLogin()
		case "save":
			reply = appInst.SaveLogin(req.Email, req.Password)
		case "clear":
			reply = appInst.ClearLogin()
		default:
			return
		}
		idJSON, _ := json.Marshal(req.ID)
		replyJSON, _ := json.Marshal(reply)
		chromium.Eval(fmt.Sprintf("window.__stockaiLoginReply && window.__stockaiLoginReply(%s, %s);", idJSON, replyJSON))
	}

	if !chromium.Embed(hwndRaw) {
		return desktop.OpenExternalURL(orig)
	}
	chromium.Resize()

	pinnedJSON, _ := json.Marshal(pinnedOrigin)
	bridgeJS := fmt.Sprintf(`(() => {
		if (window.location.origin !== %s) return;
		const pending = new Map();
		let seq = 0;
		window.__stockaiLoginReply = (id, raw) => {
			const cb = pending.get(id);
			if (!cb) return;
			pending.delete(id);
			cb(raw);
		};
		const send = (op, extra, done) => {
			const id = "r" + (++seq);
			pending.set(id, done);
			window.chrome.webview.postMessage(JSON.stringify(Object.assign({ id, op }, extra || {})));
		};
		window.stockaiLogin = {
			read: done => send("read", {}, done),
			save: (email, password, done) => send("save", { email, password }, done),
			clear: done => send("clear", {}, done),
		};
		window.dispatchEvent(new Event("stockai-login-ready"));
	})();`, pinnedJSON)
	chromium.Init(bridgeJS)
	chromium.Navigate(orig)
	_ = chromium.Show()

	var m remMsg
	for {
		ret, _, _ := remGetMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		_, _, _ = remTranslateMsg.Call(uintptr(unsafe.Pointer(&m)))
		_, _, _ = remDispatchMsg.Call(uintptr(unsafe.Pointer(&m)))
	}
	return nil
}

func remoteWndProc(hwnd windows.Handle, msg uint32, wParam, lParam uintptr) uintptr {
	switch msg {
	case remWmSize:
		if remActiveBrowser != nil {
			remActiveBrowser.Resize()
		}
		return 0
	case remWmClose:
		remPostQuitMsg.Call(0)
		return 0
	case remWmDestroy:
		remPostQuitMsg.Call(0)
		return 0
	}
	ret, _, _ := remDefWinProc.Call(uintptr(hwnd), uintptr(msg), wParam, lParam)
	return ret
}
