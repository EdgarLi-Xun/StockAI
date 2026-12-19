//go:build windows

package desktop

import (
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	wmDestroy     = 0x0002
	wmCommand     = 0x0111
	wmClose       = 0x0010
	wmUser        = 0x0400
	wmTrayIcon    = wmUser + 1
	wmLButtonUp   = 0x0202
	wmLButtonDbl  = 0x0203
	wmRButtonUp   = 0x0205
	nimAdd        = 0x00000000
	nimDelete     = 0x00000002
	nifMessage    = 0x00000001
	nifIcon       = 0x00000002
	nifTip        = 0x00000004
	mfString      = 0x00000000
	mfChecked     = 0x00000008
	mfSeparator   = 0x00000800
	tpmBottomAlign = 0x0020
	tpmLeftAlign  = 0x0000
	idiApp        = 32512

	menuShowWindow     = 1001
	menuOpenBrowser    = 1002
	menuToggleAutostart = 1003
	menuQuit           = 1004
)

var (
	user32DLL             = windows.NewLazySystemDLL("user32.dll")
	shell32DLL            = windows.NewLazySystemDLL("shell32.dll")
	kernel32Mod           = windows.NewLazySystemDLL("kernel32.dll")
	procGetModuleHandleW  = kernel32Mod.NewProc("GetModuleHandleW")
	procRegisterClassExW  = user32DLL.NewProc("RegisterClassExW")
	procCreateWindowExW   = user32DLL.NewProc("CreateWindowExW")
	procDefWindowProcW    = user32DLL.NewProc("DefWindowProcW")
	procDestroyWindow     = user32DLL.NewProc("DestroyWindow")
	procPostMessageW      = user32DLL.NewProc("PostMessageW")
	procPostQuitMessage   = user32DLL.NewProc("PostQuitMessage")
	procGetMessageW       = user32DLL.NewProc("GetMessageW")
	procTranslateMessage  = user32DLL.NewProc("TranslateMessage")
	procDispatchMessageW  = user32DLL.NewProc("DispatchMessageW")
	procLoadIconW         = user32DLL.NewProc("LoadIconW")
	procLoadImageW        = user32DLL.NewProc("LoadImageW")
	procGetSystemMetrics  = user32DLL.NewProc("GetSystemMetrics")
	procCreatePopupMenu   = user32DLL.NewProc("CreatePopupMenu")
	procAppendMenuW       = user32DLL.NewProc("AppendMenuW")
	procDestroyMenu       = user32DLL.NewProc("DestroyMenu")
	procTrackPopupMenu    = user32DLL.NewProc("TrackPopupMenu")
	procGetCursorPos      = user32DLL.NewProc("GetCursorPos")
	procSetForegroundWin  = user32DLL.NewProc("SetForegroundWindow")
	procShellNotifyIconW  = shell32DLL.NewProc("Shell_NotifyIconW")
)

type wndClassExW struct {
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

type point struct {
	X, Y int32
}

type winMsg struct {
	Hwnd    windows.Handle
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      point
}

type notifyIconDataW struct {
	Size             uint32
	Hwnd             windows.Handle
	ID               uint32
	Flags            uint32
	CallbackMessage  uint32
	Icon             windows.Handle
	Tip              [128]uint16
	State            uint32
	StateMask        uint32
	Info             [256]uint16
	TimeoutOrVersion uint32
	InfoTitle        [64]uint16
	InfoFlags        uint32
	GuidItem         windows.GUID
	BalloonIcon      windows.Handle
}

// TrayCallbacks defines user actions triggered from the Windows system tray icon.
type TrayCallbacks struct {
	Tooltip         string
	OnShow          func()
	OnOpenBrowser   func()
	OnToggleStartup func()
	IsStartupOn     func() bool
	OnQuit          func()
}

// Tray runs a pure-Go zero-CGO Windows system tray icon on its own OS thread.
type Tray struct {
	cb   TrayCallbacks
	hwnd windows.Handle
	mu   sync.Mutex
	done chan struct{}
}

var (
	trayRegistryMu sync.RWMutex
	trayRegistry   = map[windows.Handle]*Tray{}
)

// StartTray initializes and displays the Windows system tray icon asynchronously.
func StartTray(cb TrayCallbacks) *Tray {
	t := &Tray{cb: cb, done: make(chan struct{})}
	go t.run()
	return t
}

func (t *Tray) run() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(t.done)

	hInst, _, _ := procGetModuleHandleW.Call(0)
	className, _ := syscall.UTF16PtrFromString("StockAITrayClass")
	// Prefer embedded PE resource icon ID 1 at small-icon DPI size; fall back to default app icon.
	smCX, _, _ := procGetSystemMetrics.Call(49) // SM_CXSMICON
	smCY, _, _ := procGetSystemMetrics.Call(50) // SM_CYSMICON
	icon, _, _ := procLoadImageW.Call(hInst, 1, 1 /* IMAGE_ICON */, smCX, smCY, 0)
	if icon == 0 {
		icon, _, _ = procLoadImageW.Call(hInst, 1, 1 /* IMAGE_ICON */, 0, 0, 0x00000040 /* LR_DEFAULTSIZE */)
	}
	if icon == 0 {
		icon, _, _ = procLoadIconW.Call(0, idiApp)
	}
	wc := wndClassExW{
		Size:      uint32(unsafe.Sizeof(wndClassExW{})),
		WndProc:   syscall.NewCallback(trayWndProc),
		Instance:  windows.Handle(hInst),
		Icon:      windows.Handle(icon),
		ClassName: className,
	}
	_, _, _ = procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	hwndRaw, _, _ := procCreateWindowExW.Call(
		0, uintptr(unsafe.Pointer(className)), uintptr(unsafe.Pointer(className)),
		0, 0, 0, 0, 0, 0, 0, hInst, 0,
	)
	hwnd := windows.Handle(hwndRaw)
	if hwnd == 0 {
		return
	}
	t.mu.Lock()
	t.hwnd = hwnd
	t.mu.Unlock()

	trayRegistryMu.Lock()
	trayRegistry[hwnd] = t
	trayRegistryMu.Unlock()
	defer func() {
		trayRegistryMu.Lock()
		delete(trayRegistry, hwnd)
		trayRegistryMu.Unlock()
	}()

	nid := notifyIconDataW{
		Size:            uint32(unsafe.Sizeof(notifyIconDataW{})),
		Hwnd:            hwnd,
		ID:              1,
		Flags:           nifMessage | nifIcon | nifTip,
		CallbackMessage: wmTrayIcon,
		Icon:            windows.Handle(icon),
	}
	tip := t.cb.Tooltip
	if tip == "" {
		tip = "StockAI 本地研究空间"
	}
	tipUTF16, _ := syscall.UTF16FromString(tip)
	copy(nid.Tip[:], tipUTF16)
	_, _, _ = procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&nid)))
	defer func() {
		_, _, _ = procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
	}()

	var m winMsg
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
}

func (t *Tray) showContextMenu(hwnd windows.Handle) {
	menuRaw, _, _ := procCreatePopupMenu.Call()
	if menuRaw == 0 {
		return
	}
	defer procDestroyMenu.Call(menuRaw)

	addItem := func(flags uintptr, id uintptr, label string) {
		p, _ := syscall.UTF16PtrFromString(label)
		_, _, _ = procAppendMenuW.Call(menuRaw, flags, id, uintptr(unsafe.Pointer(p)))
	}
	addItem(mfString, menuShowWindow, "打开桌面窗口")
	addItem(mfString, menuOpenBrowser, "用系统浏览器打开本机 Web")
	_, _, _ = procAppendMenuW.Call(menuRaw, mfSeparator, 0, 0)
	startupFlags := uintptr(mfString)
	if t.cb.IsStartupOn != nil && t.cb.IsStartupOn() {
		startupFlags |= mfChecked
	}
	addItem(startupFlags, menuToggleAutostart, "开机登录自启并驻留托盘")
	_, _, _ = procAppendMenuW.Call(menuRaw, mfSeparator, 0, 0)
	addItem(mfString, menuQuit, "退出 StockAI")

	var pt point
	_, _, _ = procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	_, _, _ = procSetForegroundWin.Call(uintptr(hwnd))
	_, _, _ = procTrackPopupMenu.Call(menuRaw, tpmBottomAlign|tpmLeftAlign, uintptr(pt.X), uintptr(pt.Y), 0, uintptr(hwnd), 0)
}

func trayWndProc(hwnd windows.Handle, msg uint32, wParam, lParam uintptr) uintptr {
	trayRegistryMu.RLock()
	t := trayRegistry[hwnd]
	trayRegistryMu.RUnlock()

	switch msg {
	case wmTrayIcon:
		if t != nil {
			switch uint32(lParam) {
			case wmLButtonUp, wmLButtonDbl:
				if t.cb.OnShow != nil {
					go t.cb.OnShow()
				}
			case wmRButtonUp:
				t.showContextMenu(hwnd)
			}
		}
		return 0
	case wmCommand:
		if t != nil {
			switch uint32(wParam & 0xFFFF) {
			case menuShowWindow:
				if t.cb.OnShow != nil {
					go t.cb.OnShow()
				}
			case menuOpenBrowser:
				if t.cb.OnOpenBrowser != nil {
					go t.cb.OnOpenBrowser()
				}
			case menuToggleAutostart:
				if t.cb.OnToggleStartup != nil {
					go t.cb.OnToggleStartup()
				}
			case menuQuit:
				if t.cb.OnQuit != nil {
					go t.cb.OnQuit()
				}
			}
		}
		return 0
	case wmClose:
		_, _, _ = procDestroyWindow.Call(uintptr(hwnd))
		return 0
	case wmDestroy:
		_, _, _ = procPostQuitMessage.Call(0)
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(uintptr(hwnd), uintptr(msg), wParam, lParam)
	return r
}

// Stop removes the system tray icon and terminates its message loop cleanly.
func (t *Tray) Stop() {
	if t == nil {
		return
	}
	t.mu.Lock()
	hwnd := t.hwnd
	t.mu.Unlock()
	if hwnd != 0 {
		_, _, _ = procPostMessageW.Call(uintptr(hwnd), wmClose, 0, 0)
	}
	<-t.done
}
