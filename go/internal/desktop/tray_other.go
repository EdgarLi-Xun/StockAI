//go:build !windows

package desktop

type TrayCallbacks struct {
	Tooltip         string
	OnShow          func()
	OnOpenBrowser   func()
	OnToggleStartup func()
	IsStartupOn     func() bool
	OnQuit          func()
}

type Tray struct{}

func StartTray(cb TrayCallbacks) *Tray { return &Tray{} }
func (t *Tray) Stop()                  {}
