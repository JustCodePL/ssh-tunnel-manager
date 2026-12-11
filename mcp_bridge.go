package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"ssh-tunnel-manager/internal/mcp"
	"ssh-tunnel-manager/internal/prefs"
)

// mcpCommand is the argument that turns the binary into the MCP bridge.
const mcpCommand = "mcp"

// mcpStartTimeout is how long the bridge waits for an app it started.
const mcpStartTimeout = 15 * time.Second

// runMCPBridge serves an MCP client on stdio by passing its session to the
// running app, which it starts in the background when needed. It logs to
// stderr only: the app's log file belongs to the app.
func runMCPBridge() int {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))
	path, err := mcp.SocketPath()
	if err != nil {
		fmt.Fprintln(os.Stderr, "ssh-tunnel-manager mcp:", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err = mcp.RunBridge(ctx, os.Stdin, os.Stdout, mcp.BridgeOptions{
		SocketPath:   path,
		Disabled:     mcpDisabledInSavedPrefs,
		StartApp:     startAppInBackground,
		StartTimeout: mcpStartTimeout,
		Version:      Version,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "ssh-tunnel-manager mcp:", err)
		return 1
	}
	return 0
}

// mcpDisabledInSavedPrefs reads the saved level while the app is not running.
// Unreadable prefs count as off: the bridge must not start the app then.
func mcpDisabledInSavedPrefs() bool {
	store, err := prefs.NewStore()
	if err != nil {
		return true
	}
	return mcpLevel(store.Get().MCP.Level) == prefs.MCPOff
}

// appExecutable returns the path of this binary with symlinks resolved, which
// is also what the MCP config the app offers runs.
func appExecutable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return exe, nil
}

// startAppInBackground starts the app with only its tray, detached from the
// bridge so it keeps running after the MCP client ends.
func startAppInBackground() error {
	exe, err := appExecutable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, "--hidden")
	detachProcess(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
