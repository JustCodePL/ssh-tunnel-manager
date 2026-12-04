package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"ssh-tunnel-manager/internal/config"
	"ssh-tunnel-manager/internal/e2efixture"
	"ssh-tunnel-manager/internal/prefs"
	"ssh-tunnel-manager/internal/ssh"
	"ssh-tunnel-manager/internal/windows"
)

// unreachableTunnel never connects: it stays connecting or reconnecting long
// enough for these tests, which only follow who holds the connection.
func unreachableTunnel(name string) config.TunnelConfig {
	return config.TunnelConfig{Name: name, Host: "127.0.0.1", Port: 1, User: "demo"}
}

func statusOf(app *App, id string) ssh.StatusEvent {
	return app.GetTunnelStatuses()[id]
}

func openTestTool(t *testing.T, app *App, spec windows.Spec) ToolOpenResult {
	t.Helper()
	opened, err := app.OpenTool(spec)
	if err != nil {
		t.Fatal(err)
	}
	return opened
}

func TestToolOpensAConnectionThatClosesWithItsLastTool(t *testing.T) {
	app := newTestApp(t, unreachableTunnel("box"))
	t.Cleanup(app.manager.DisconnectAll)

	disk := openTestTool(t, app, windows.Spec{Tool: windows.ToolDisk, TunnelID: "box"})
	docker := openTestTool(t, app, windows.Spec{Tool: windows.ToolDocker, TunnelID: "box"})
	if s := statusOf(app, "box"); !isActiveStatus(s.Status) || !s.HeldByTools {
		t.Fatalf("after opening tools: %+v, want an active connection held by tools", s)
	}

	app.CloseTab(disk.Window, disk.Tab)
	if s := statusOf(app, "box"); !isActiveStatus(s.Status) {
		t.Fatalf("closing one of two tools closed the connection: %+v", s)
	}
	app.CloseTab(docker.Window, docker.Tab)
	if s := statusOf(app, "box"); s.Status != config.StatusDisconnected || s.HeldByTools {
		t.Fatalf("after closing the last tool: %+v, want disconnected", s)
	}
}

func TestTurningOnATunnelKeepsTheConnectionAfterItsTools(t *testing.T) {
	app := newTestApp(t, unreachableTunnel("box"))
	t.Cleanup(app.manager.DisconnectAll)

	disk := openTestTool(t, app, windows.Spec{Tool: windows.ToolDisk, TunnelID: "box"})
	if err := app.ConnectTunnel("box"); err != nil {
		t.Fatal(err)
	}
	if s := statusOf(app, "box"); !isActiveStatus(s.Status) || s.HeldByTools {
		t.Fatalf("after turning on: %+v, want the user's active connection", s)
	}
	app.CloseTab(disk.Window, disk.Tab)
	if s := statusOf(app, "box"); !isActiveStatus(s.Status) {
		t.Fatalf("closing the tool closed the user's connection: %+v", s)
	}
}

func TestToolsDoNotTakeOverTheUsersConnection(t *testing.T) {
	app := newTestApp(t, unreachableTunnel("box"))
	t.Cleanup(app.manager.DisconnectAll)

	if err := app.ConnectTunnel("box"); err != nil {
		t.Fatal(err)
	}
	disk := openTestTool(t, app, windows.Spec{Tool: windows.ToolDisk, TunnelID: "box"})
	if statusOf(app, "box").HeldByTools {
		t.Fatal("a tool took over the user's connection")
	}
	app.CloseTab(disk.Window, disk.Tab)
	if s := statusOf(app, "box"); !isActiveStatus(s.Status) {
		t.Fatalf("closing the tool closed the user's connection: %+v", s)
	}
}

func TestToolsWithTheirOwnConnectionNeitherOpenNorHoldTheTunnel(t *testing.T) {
	app := newTestApp(t, unreachableTunnel("box"))
	t.Cleanup(app.manager.DisconnectAll)

	openTestTool(t, app, windows.Spec{Tool: windows.ToolTerminal, TunnelID: "box"})
	openTestTool(t, app, windows.Spec{Tool: windows.ToolLogs, TunnelID: "box"})
	if s, ok := app.GetTunnelStatuses()["box"]; ok {
		t.Fatalf("a host terminal or the logs opened the tunnel: %+v", s)
	}

	disk := openTestTool(t, app, windows.Spec{Tool: windows.ToolDisk, TunnelID: "box"})
	if got := app.GetConnectionTools([]string{"box"}); len(got) != 1 || got[0].Title != "Disk: box" {
		t.Fatalf("connection tools = %+v, want only the disk", got)
	}
	app.CloseTab(disk.Window, disk.Tab)
	if s := statusOf(app, "box"); s.Status != config.StatusDisconnected {
		t.Fatalf("the terminal kept the tunnel open: %+v", s)
	}
}

func TestDisconnectClosesTheToolsOnTheConnection(t *testing.T) {
	app := newTestApp(t, unreachableTunnel("box"))
	t.Cleanup(app.manager.DisconnectAll)

	openTestTool(t, app, windows.Spec{Tool: windows.ToolDisk, TunnelID: "box"})
	terminal := openTestTool(t, app, windows.Spec{Tool: windows.ToolTerminal, TunnelID: "box"})
	if err := app.DisconnectTunnel("box"); err != nil {
		t.Fatal(err)
	}
	if got := app.GetConnectionTools([]string{"box"}); len(got) != 0 {
		t.Fatalf("tools left after disconnecting: %+v", got)
	}
	if _, ok := app.windowReg.Get(terminal.Window); !ok {
		t.Fatal("disconnecting closed the host terminal, which has its own connection")
	}
	if s := statusOf(app, "box"); s.Status != config.StatusDisconnected {
		t.Fatalf("status = %+v", s)
	}
}

func TestReconnectingAToolKeepsAFailedConnectionTheUsers(t *testing.T) {
	app := newTestApp(t, config.TunnelConfig{Name: "gone", Host: "no-such-host.invalid", Port: 22, User: "demo"})
	t.Cleanup(app.manager.DisconnectAll)

	if err := app.ConnectTunnel("gone"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for statusOf(app, "gone").Status != config.StatusError {
		if time.Now().After(deadline) {
			t.Skipf("the name did not fail to resolve: %+v", statusOf(app, "gone"))
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := app.ReconnectTool("gone"); err != nil {
		t.Fatal(err)
	}
	if app.isToolHeld("gone") {
		t.Fatal("a tool's Reconnect took over the tunnel the user turned on")
	}
}

func TestRenamingATunnelKeepsItsToolsConnection(t *testing.T) {
	app := newTestApp(t, unreachableTunnel("box"))
	t.Cleanup(app.manager.DisconnectAll)

	disk := openTestTool(t, app, windows.Spec{Tool: windows.ToolDisk, TunnelID: "box"})
	cfg, _ := app.store.GetTunnel("box")
	cfg.Name = "renamed"
	if err := app.UpdateTunnel(cfg); err != nil {
		t.Fatal(err)
	}
	if s := statusOf(app, "renamed"); !isActiveStatus(s.Status) || !s.HeldByTools {
		t.Fatalf("after renaming: %+v, want the tools' active connection", s)
	}
	app.CloseTab(disk.Window, disk.Tab)
	if s := statusOf(app, "renamed"); s.Status != config.StatusDisconnected {
		t.Fatalf("after closing the tool: %+v", s)
	}
}

func waitForStatus(t *testing.T, app *App, id string, want config.TunnelStatus) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for statusOf(app, id).Status != want {
		if time.Now().After(deadline) {
			t.Skipf("the tunnel did not reach %s: %+v", want, statusOf(app, id))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestClosingTheLastToolLeavesTheHostsOtherWindowsInCloseMode(t *testing.T) {
	app := newTestApp(t, unreachableTunnel("box"))
	app.ctx = context.Background() // runs the after-disconnect handling
	t.Cleanup(app.manager.DisconnectAll)
	p := app.prefs.Get()
	p.AfterDisconnect = prefs.AfterDisconnectClose
	if err := app.prefs.Set(p); err != nil {
		t.Fatal(err)
	}

	terminal := openTestTool(t, app, windows.Spec{Tool: windows.ToolTerminal, TunnelID: "box"})
	disk := openTestTool(t, app, windows.Spec{Tool: windows.ToolDisk, TunnelID: "box"})
	app.CloseTab(disk.Window, disk.Tab)
	if s := statusOf(app, "box"); s.Status != config.StatusDisconnected {
		t.Fatalf("after closing the last tool: %+v", s)
	}
	if _, ok := app.windowReg.Get(terminal.Window); !ok {
		t.Fatal("closing the last tool closed the host terminal too")
	}
}

func TestAFailedToolConnectionStaysTheToolsOnReconnect(t *testing.T) {
	app := newTestApp(t, config.TunnelConfig{Name: "gone", Host: "no-such-host.invalid", Port: 22, User: "demo"})
	t.Cleanup(app.manager.DisconnectAll)

	openTestTool(t, app, windows.Spec{Tool: windows.ToolDisk, TunnelID: "gone"})
	waitForStatus(t, app, "gone", config.StatusError)
	if !app.isToolHeld("gone") {
		t.Fatal("the failed connection lost its tools' hold")
	}
	if err := app.ReconnectTool("gone"); err != nil {
		t.Fatal(err)
	}
	if !app.isToolHeld("gone") {
		t.Fatal("a tool's Reconnect made the connection the user's")
	}
}

func TestTurningOnAnActiveTunnelAgainDoesNothing(t *testing.T) {
	app := newTestApp(t, unreachableTunnel("box"))
	t.Cleanup(app.manager.DisconnectAll)

	if err := app.ConnectTunnel("box"); err != nil {
		t.Fatal(err)
	}
	if err := app.ConnectTunnel("box"); err != nil {
		t.Fatalf("turning an active tunnel on again: %v", err)
	}
}

// fixtureApp returns an app in Close mode whose tunnel "box" reaches a real
// SSH server with a key, and whose host key is already trusted.
func fixtureApp(t *testing.T) *App {
	t.Helper()
	setup, err := e2efixture.PrepareHome(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	server, err := e2efixture.New(setup.FilesDir, setup.Signer.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.DropConnections() })
	app := newTestApp(t, config.TunnelConfig{Name: "box", Host: "127.0.0.1", Port: server.Port, User: "demo", KeyPath: setup.KeyPath})
	app.manager.WithAgentDialer(nil)
	app.ctx = context.Background() // runs the after-disconnect handling
	t.Cleanup(app.manager.DisconnectAll)
	if err := os.MkdirAll(filepath.Dir(knownHostsPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(knownHostsPath(), []byte(server.KnownHostsLine()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := app.prefs.Get()
	p.AfterDisconnect = prefs.AfterDisconnectClose
	if err := app.prefs.Set(p); err != nil {
		t.Fatal(err)
	}
	return app
}

func TestClosingTheLastToolOfALiveConnectionLeavesTheHostsOtherWindows(t *testing.T) {
	app := fixtureApp(t)

	terminal := openTestTool(t, app, windows.Spec{Tool: windows.ToolTerminal, TunnelID: "box"})
	logs := openTestTool(t, app, windows.Spec{Tool: windows.ToolLogs, TunnelID: "box"})
	disk := openTestTool(t, app, windows.Spec{Tool: windows.ToolDisk, TunnelID: "box"})
	waitForStatus(t, app, "box", config.StatusConnected)

	app.CloseTab(disk.Window, disk.Tab)
	// The connection's goroutine ends after the disconnect; give it time to
	// report anything it still would.
	time.Sleep(time.Second)
	if s := statusOf(app, "box"); s.Status != config.StatusDisconnected {
		t.Fatalf("after closing the last tool: %+v", s)
	}
	for _, name := range []string{terminal.Window, logs.Window} {
		if _, ok := app.windowReg.Get(name); !ok {
			t.Fatalf("closing the last tool closed %s too", name)
		}
	}
}

func TestTurningOffInCloseModeListsEveryWindowItCloses(t *testing.T) {
	app := fixtureApp(t)

	openTestTool(t, app, windows.Spec{Tool: windows.ToolTerminal, TunnelID: "box"})
	if got := app.GetConnectionTools([]string{"box"}); len(got) != 0 {
		t.Fatalf("a tunnel that is off lists %+v", got)
	}
	if err := app.ConnectTunnel("box"); err != nil {
		t.Fatal(err)
	}
	if got := app.GetConnectionTools([]string{"box"}); len(got) != 1 || got[0].Title != "Terminal: box" {
		t.Fatalf("connection tools in Close mode = %+v, want the terminal", got)
	}
}

func TestAToolConnectionStaysTheToolsAfterItFailedAndItsToolsClosed(t *testing.T) {
	app := newTestApp(t, config.TunnelConfig{Name: "gone", Host: "no-such-host.invalid", Port: 22, User: "demo"})
	t.Cleanup(app.manager.DisconnectAll)

	disk := openTestTool(t, app, windows.Spec{Tool: windows.ToolDisk, TunnelID: "gone"})
	waitForStatus(t, app, "gone", config.StatusError)
	app.CloseTab(disk.Window, disk.Tab)
	if s := statusOf(app, "gone"); s.Status != config.StatusError {
		t.Fatalf("closing the failed tool hid its error: %+v", s)
	}
	openTestTool(t, app, windows.Spec{Tool: windows.ToolDisk, TunnelID: "gone"})
	if !app.isToolHeld("gone") {
		t.Fatal("a tool opened after the failure made the connection the user's")
	}
}

func TestTurningOffForgetsThatTheUserTurnedTheTunnelOn(t *testing.T) {
	app := newTestApp(t, unreachableTunnel("box"))
	t.Cleanup(app.manager.DisconnectAll)

	if err := app.ConnectTunnel("box"); err != nil {
		t.Fatal(err)
	}
	if err := app.DisconnectTunnel("box"); err != nil {
		t.Fatal(err)
	}
	openTestTool(t, app, windows.Spec{Tool: windows.ToolDisk, TunnelID: "box"})
	if !app.isToolHeld("box") {
		t.Fatal("a tool opened after turning the tunnel off did not hold its connection")
	}
}
