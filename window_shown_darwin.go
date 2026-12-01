//go:build darwin

package main

/*
#cgo CFLAGS: -x objective-c
#cgo LDFLAGS: -framework Cocoa
#import <Cocoa/Cocoa.h>

static bool stmWindowOrderedIn(void *window) {
	return window != NULL && [(NSWindow *)window isVisible];
}
*/
import "C"

import "github.com/wailsapp/wails/v3/pkg/application"

// windowShown reports whether a window is shown: ordered onto the screen, and
// not hidden or closed. On macOS Wails' IsVisible reports whether any part of
// the window can be seen (its occlusion state) instead. That is false for every
// window while the screen is locked, as measured on macOS 13.7, and for any
// window that is covered or on another Space, so it cannot tell a hidden window
// from a shown one.
func windowShown(w *application.WebviewWindow) bool {
	var shown bool
	application.InvokeSync(func() {
		shown = bool(C.stmWindowOrderedIn(w.NativeWindow()))
	})
	return shown
}
