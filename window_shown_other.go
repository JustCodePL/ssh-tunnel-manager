//go:build !darwin

package main

import "github.com/wailsapp/wails/v3/pkg/application"

// windowShown reports whether a window is shown, not hidden or closed. Outside
// macOS Wails' IsVisible already means that: WS_VISIBLE on Windows and GTK's
// visible flag on Linux.
func windowShown(w *application.WebviewWindow) bool {
	return w.IsVisible()
}
