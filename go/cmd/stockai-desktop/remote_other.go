//go:build !windows

package main

import "github.com/EdgarLi-Xun/StockAI/go/internal/desktop"

func runRemoteWindow(_, orig, _ string, _ *DesktopApp) error {
	return desktop.OpenExternalURL(orig)
}
