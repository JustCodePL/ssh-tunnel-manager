package main

import (
	"log/slog"

	"ssh-tunnel-manager/internal/config"
	"ssh-tunnel-manager/internal/prefs"
	"ssh-tunnel-manager/internal/ssh"
	"ssh-tunnel-manager/internal/windows"
)

// A tunnel's connection belongs to the user when the user turned it on (the
// switch, the tray, a group, auto-connect). A tool that needs the connection
// opens it when it is off, and then the connection belongs to the tools: it
// closes once the last tool that runs over it closes. Turning the tunnel on
// while tools hold it makes it the user's, and it stays open after the tools.

const eventConfirmDisconnect = "tunnel:confirm-disconnect"

// ConnectionTool is an open tool that runs over a tunnel's connection.
type ConnectionTool struct {
	TunnelID string `json:"tunnelId"`
	Title    string `json:"title"`
}

func (a *App) isToolHeld(tunnelID string) bool {
	a.holdMu.Lock()
	defer a.holdMu.Unlock()
	return a.toolHeld[tunnelID]
}

// statusWithHold marks an event of a connection that only tools hold.
func (a *App) statusWithHold(event ssh.StatusEvent) ssh.StatusEvent {
	event.HeldByTools = a.isToolHeld(event.TunnelID) && isActiveStatus(event.Status)
	return event
}

func isActiveStatus(status config.TunnelStatus) bool {
	switch status {
	case config.StatusConnected, config.StatusConnecting, config.StatusReconnecting:
		return true
	}
	return false
}

// connectForTool opens the tunnel's connection for a tool. An open connection
// keeps its owner. A tunnel the user turned on stays the user's after it
// failed, so a tool's Reconnect does not take it over.
func (a *App) connectForTool(tunnelID string) error {
	status, known := a.manager.GetStatuses()[tunnelID]
	if known && isActiveStatus(status.Status) {
		return nil
	}
	a.holdMu.Lock()
	marked := false
	if !a.userOn[tunnelID] && !a.toolHeld[tunnelID] {
		a.toolHeld[tunnelID] = true
		marked = true
	}
	a.holdMu.Unlock()
	if err := a.connectTunnel(tunnelID); err != nil {
		if marked {
			a.holdMu.Lock()
			delete(a.toolHeld, tunnelID)
			a.holdMu.Unlock()
		}
		return err
	}
	return nil
}

// ReconnectTool reconnects the tunnel a tool tab runs over, without turning the
// tunnel on for the user.
func (a *App) ReconnectTool(tunnelID string) error {
	return a.connectForTool(tunnelID)
}

// claimFromTools takes a connection from the tools. It reports whether tools
// held it until now.
func (a *App) claimFromTools(tunnelID string) bool {
	a.holdMu.Lock()
	defer a.holdMu.Unlock()
	held := a.toolHeld[tunnelID]
	delete(a.toolHeld, tunnelID)
	return held
}

// claimForUser makes the user the owner of a tunnel's connection. It reports
// whether tools held it and whether the user had already turned it on.
func (a *App) claimForUser(tunnelID string) (held, wasOn bool) {
	a.holdMu.Lock()
	defer a.holdMu.Unlock()
	held, wasOn = a.toolHeld[tunnelID], a.userOn[tunnelID]
	delete(a.toolHeld, tunnelID)
	a.userOn[tunnelID] = true
	return held, wasOn
}

// forgetOwner records that nobody wants a tunnel's connection any more.
func (a *App) forgetOwner(tunnelID string) {
	a.holdMu.Lock()
	defer a.holdMu.Unlock()
	delete(a.toolHeld, tunnelID)
	delete(a.userOn, tunnelID)
}

// renameOwner moves a tunnel's owner to its new name. An active connection
// is reconnected under the new name by UpdateTunnel, which sets its owner.
func (a *App) renameOwner(oldID, newID string, active bool) {
	a.holdMu.Lock()
	defer a.holdMu.Unlock()
	if a.toolHeld[oldID] && !active {
		a.toolHeld[newID] = true
	}
	if a.userOn[oldID] && !active {
		a.userOn[newID] = true
	}
	delete(a.toolHeld, oldID)
	delete(a.userOn, oldID)
}

// handedToUser reports a connection the user took from its tools, and that the
// app is not closing for want of tools.
func (a *App) handedToUser(tunnelID string) bool {
	a.holdMu.Lock()
	defer a.holdMu.Unlock()
	return !a.toolHeld[tunnelID] && a.releasing[tunnelID] == 0
}

// emitOwnership tells the windows and the tray that a connection changed hands
// without changing status.
func (a *App) emitOwnership(tunnelID string) {
	status, ok := a.manager.GetStatuses()[tunnelID]
	// Only a live connection changes hands. Anything else was already reported,
	// and sending it again would run the after-disconnect handling twice.
	if !ok || !isActiveStatus(status.Status) {
		return
	}
	event := a.statusWithHold(status)
	a.tray.HandleStatusEvent(event)
	a.emitStatus(event)
}

// handleStatus passes a status event of the manager on to the tray and the
// windows. The tray goes first: the windows' after-disconnect handling can
// close tools, release the connection and send a newer event, which must reach
// the tray last.
func (a *App) handleStatus(event ssh.StatusEvent) {
	event = a.statusWithHold(event)
	a.forgetHostStats(event.TunnelID)
	a.tray.HandleStatusEvent(event)
	a.emitStatus(event)
	// The user may have turned the tunnel on after this event was marked as
	// held by tools; then it went out after the change of hands. Correct it.
	if event.HeldByTools && a.handedToUser(event.TunnelID) {
		a.emitOwnership(event.TunnelID)
	}
}

// isReleasing reports a connection the app is closing because no tool uses it
// any more. Its disconnect closes no other windows, whatever the tunnel's
// after-disconnect setting says.
func (a *App) isReleasing(tunnelID string) bool {
	a.holdMu.Lock()
	defer a.holdMu.Unlock()
	return a.releasing[tunnelID] > 0
}

// beginToolOpen keeps a tool-held connection open while its tool is being
// placed in a window, before the tab exists.
func (a *App) beginToolOpen(tunnelID string) {
	a.holdMu.Lock()
	a.toolOpening[tunnelID]++
	a.holdMu.Unlock()
}

func (a *App) endToolOpen(tunnelID string) {
	a.holdMu.Lock()
	if a.toolOpening[tunnelID] <= 1 {
		delete(a.toolOpening, tunnelID)
	} else {
		a.toolOpening[tunnelID]--
	}
	a.holdMu.Unlock()
	a.releaseIdleToolConnections()
}

// connectionTabs returns the open tabs that run over a tunnel's connection.
func (a *App) connectionTabs(tunnelID string) []windows.TabRef {
	var out []windows.TabRef
	for _, ref := range a.windowReg.TabsOfTunnel(tunnelID) {
		if a.toolNeedsConnection(ref.Spec) {
			out = append(out, ref)
		}
	}
	return out
}

// releaseIdleToolConnections closes every connection that tools opened and no
// open tool uses any more. Host stats and probes do not count: they only read
// from a connection that is already open.
func (a *App) releaseIdleToolConnections() {
	a.holdMu.Lock()
	var idle []string
	for id := range a.toolHeld {
		if a.toolOpening[id] > 0 || len(a.connectionTabs(id)) > 0 {
			continue
		}
		idle = append(idle, id)
		delete(a.toolHeld, id)
		a.releasing[id]++
	}
	a.holdMu.Unlock()
	for _, id := range idle {
		// A connection that failed is already closed; its error stays shown.
		if status, ok := a.manager.GetStatuses()[id]; ok && isActiveStatus(status.Status) {
			slog.Info("closing a connection no tool uses", "tunnel", id)
			a.appendTunnelLog(id, "info", "Disconnected: the last tool using this connection was closed")
			if err := a.manager.Disconnect(id); err != nil {
				slog.Debug("closing an unused tool connection", "tunnel", id, "error", err)
			}
		}
		a.holdMu.Lock()
		if a.releasing[id] <= 1 {
			delete(a.releasing, id)
		} else {
			a.releasing[id]--
		}
		a.holdMu.Unlock()
	}
}

// GetConnectionTools lists the open tools that turning the given tunnels off
// closes, so the user can be asked first: the tools that run over their
// connections, and with After disconnect set to Close every tool of the tunnel.
func (a *App) GetConnectionTools(tunnelIDs []string) []ConnectionTool {
	out := []ConnectionTool{}
	for _, id := range tunnelIDs {
		refs := a.connectionTabs(id)
		status := a.manager.GetStatuses()[id].Status
		// Close mode closes the rest when there is a connection or an error to clear.
		if (isActiveStatus(status) || status == config.StatusError) &&
			a.effectiveTunnelSettings(id).AfterDisconnect == prefs.AfterDisconnectClose {
			refs = a.windowReg.TabsOfTunnel(id)
		}
		for _, ref := range refs {
			out = append(out, ConnectionTool{TunnelID: id, Title: toolTitle(ref.Spec)})
		}
	}
	return out
}

// closeConnectionTools closes the tabs that run over a tunnel's connection.
func (a *App) closeConnectionTools(tunnelID string) {
	for _, ref := range a.connectionTabs(tunnelID) {
		a.CloseTab(ref.WindowName, ref.TabID)
	}
}

// disconnectFromTray turns tunnels off from the tray. When tools run over any
// of them, the main window asks first, as the switch does.
func (a *App) disconnectFromTray(tunnelIDs []string) error {
	if len(a.GetConnectionTools(tunnelIDs)) > 0 && a.ctx != nil {
		a.showWindow()
		a.emit(eventConfirmDisconnect, tunnelIDs)
		return nil
	}
	var firstErr error
	for _, id := range tunnelIDs {
		if err := a.DisconnectTunnel(id); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
