package main

import (
	"log/slog"
	"time"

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

// statusWithHold marks an event of a connection that only tools or agents hold.
func (a *App) statusWithHold(event ssh.StatusEvent) ssh.StatusEvent {
	active := isActiveStatus(event.Status)
	event.HeldByTools = a.isToolHeld(event.TunnelID) && active
	event.HeldByAgent = a.isAgentHeld(event.TunnelID) && active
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
		// A connection an agent opened stays open for its tools after the agent.
		a.holdMu.Lock()
		shared := !a.userOn[tunnelID] && !a.toolHeld[tunnelID] && len(a.agentHeld[tunnelID]) > 0
		if shared {
			a.toolHeld[tunnelID] = true
		}
		a.holdMu.Unlock()
		if shared {
			a.emitOwnership(tunnelID)
		}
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
// who held it before, for ConnectTunnel to give it back if connecting fails.
func (a *App) claimForUser(tunnelID string) priorOwner {
	a.holdMu.Lock()
	defer a.holdMu.Unlock()
	prior := priorOwner{toolHeld: a.toolHeld[tunnelID], agentHolds: a.agentHeld[tunnelID],
		agentOpened: a.agentOpened[tunnelID], wasOn: a.userOn[tunnelID]}
	delete(a.toolHeld, tunnelID)
	a.forgetAgentHolds(tunnelID)
	a.userOn[tunnelID] = true
	return prior
}

// priorOwner is who held a connection before the user claimed it.
type priorOwner struct {
	toolHeld    bool
	agentHolds  map[string]time.Time
	agentOpened bool
	wasOn       bool
}

// held reports a connection tools or agents held.
func (p priorOwner) held() bool { return p.toolHeld || len(p.agentHolds) > 0 }

// restore gives a connection back to whoever held it before claimForUser.
func (a *App) restoreOwner(tunnelID string, p priorOwner) {
	a.holdMu.Lock()
	defer a.holdMu.Unlock()
	if p.toolHeld {
		a.toolHeld[tunnelID] = true
	}
	if len(p.agentHolds) > 0 {
		a.agentHeld[tunnelID] = p.agentHolds
		a.agentOpened[tunnelID] = p.agentOpened
	}
	if !p.wasOn {
		delete(a.userOn, tunnelID)
	}
}

// forgetOwner records that nobody wants a tunnel's connection any more.
func (a *App) forgetOwner(tunnelID string) {
	a.holdMu.Lock()
	defer a.holdMu.Unlock()
	delete(a.toolHeld, tunnelID)
	delete(a.userOn, tunnelID)
	a.forgetAgentHolds(tunnelID)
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
	if holders := a.agentHeld[oldID]; len(holders) > 0 && !active {
		a.agentHeld[newID] = holders
		a.agentOpened[newID] = true
	}
	delete(a.toolHeld, oldID)
	delete(a.userOn, oldID)
	a.forgetAgentHolds(oldID)
}

// handedToUser reports a connection the user took from its tools, and that the
// app is not closing for want of tools.
func (a *App) handedToUser(tunnelID string) bool {
	a.holdMu.Lock()
	defer a.holdMu.Unlock()
	return !a.toolHeld[tunnelID] && len(a.agentHeld[tunnelID]) == 0 && a.releasing[tunnelID] == 0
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
	if (event.HeldByTools || event.HeldByAgent) && a.handedToUser(event.TunnelID) {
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
	var toAgents []string
	for id := range a.toolHeld {
		if a.toolOpening[id] > 0 || len(a.connectionTabs(id)) > 0 {
			continue
		}
		delete(a.toolHeld, id)
		// An agent still uses the connection: it stays open for the agent.
		if len(a.agentHeld[id]) > 0 {
			toAgents = append(toAgents, id)
			continue
		}
		idle = append(idle, id)
		a.releasing[id]++
	}
	a.holdMu.Unlock()
	for _, id := range toAgents {
		a.emitOwnership(id)
	}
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
