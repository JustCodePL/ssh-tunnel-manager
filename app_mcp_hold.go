package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"ssh-tunnel-manager/internal/config"
)

// A connection an agent opened belongs to the agent, as one a tool opened
// belongs to the tools (app_toolhold.go): it closes when the MCP session that
// opened it ends, or after agentIdleTimeout without the agent using it. Open
// tools keep it open after that, and the user turning the tunnel on makes it
// the user's. The agent uses a connection the user opened without owning it.

const (
	agentIdleTimeout  = 30 * time.Minute
	agentHoldCheck    = time.Minute
	agentConnectWait  = 30 * time.Second
	agentConnectPoll  = 200 * time.Millisecond
	connectedByAgent  = "Connected for an agent over MCP"
	releasedFromAgent = "Disconnected: the agent no longer uses this connection"
)

// isAgentHeld reports a connection that some MCP session holds.
func (a *App) isAgentHeld(tunnelID string) bool {
	a.holdMu.Lock()
	defer a.holdMu.Unlock()
	return len(a.agentHeld[tunnelID]) > 0
}

// connectForAgent opens a tunnel's connection for an MCP session. An open
// connection keeps its owner; one only tools hold becomes the agent's too.
func (a *App) connectForAgent(sessionID, tunnelID string) error {
	status, known := a.manager.GetStatuses()[tunnelID]
	active := known && isActiveStatus(status.Status)
	a.holdMu.Lock()
	marked := false
	if !a.userOn[tunnelID] && (!active || a.toolHeld[tunnelID] || len(a.agentHeld[tunnelID]) > 0) {
		if a.agentHeld[tunnelID] == nil {
			a.agentHeld[tunnelID] = map[string]time.Time{}
		}
		_, had := a.agentHeld[tunnelID][sessionID]
		a.agentHeld[tunnelID][sessionID] = time.Now()
		a.agentOpened[tunnelID] = true
		marked = !had
	}
	a.holdMu.Unlock()
	if active {
		if marked {
			a.emitOwnership(tunnelID)
		}
		return nil
	}
	a.appendTunnelLog(tunnelID, "info", connectedByAgent)
	if err := a.connectTunnel(tunnelID); err != nil {
		if marked {
			a.dropAgentHold(sessionID, tunnelID)
		}
		return err
	}
	return nil
}

// forgetAgentHolds drops every agent's hold on a tunnel. The caller holds
// holdMu.
func (a *App) forgetAgentHolds(tunnelID string) {
	delete(a.agentHeld, tunnelID)
	delete(a.agentOpened, tunnelID)
}

// takeAgentHolds removes and returns the agents' holds on a connection the
// user did not turn on, for UpdateTunnel to give back after it reconnects.
func (a *App) takeAgentHolds(tunnelID string) map[string]time.Time {
	a.holdMu.Lock()
	defer a.holdMu.Unlock()
	if a.userOn[tunnelID] || len(a.agentHeld[tunnelID]) == 0 {
		return nil
	}
	holds := a.agentHeld[tunnelID]
	a.forgetAgentHolds(tunnelID)
	return holds
}

// restoreAgentHolds gives agents back their holds, under a tunnel's new name,
// next to any a session took meanwhile.
func (a *App) restoreAgentHolds(tunnelID string, holds map[string]time.Time) {
	if len(holds) == 0 {
		return
	}
	a.holdMu.Lock()
	defer a.holdMu.Unlock()
	if a.agentHeld[tunnelID] == nil {
		a.agentHeld[tunnelID] = map[string]time.Time{}
	}
	for session, used := range holds {
		a.agentHeld[tunnelID][session] = used
	}
	a.agentOpened[tunnelID] = true
}

// beginTunnelUpdate marks tunnels whose connection UpdateTunnel replaces, so
// an agent's call waits instead of reconnecting the old settings. The
// returned function ends the update.
func (a *App) beginTunnelUpdate(ids ...string) func() {
	done := make(chan struct{})
	a.holdMu.Lock()
	for _, id := range ids {
		a.updating[id] = done
	}
	a.holdMu.Unlock()
	return func() {
		a.holdMu.Lock()
		for _, id := range ids {
			if a.updating[id] == done {
				delete(a.updating, id)
			}
		}
		a.holdMu.Unlock()
		close(done)
	}
}

// waitTunnelUpdate waits for an update of the tunnel to end.
func (a *App) waitTunnelUpdate(ctx context.Context, tunnelID string) error {
	a.holdMu.Lock()
	done := a.updating[tunnelID]
	a.holdMu.Unlock()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// touchAgentHold notes that a session used a connection it holds.
func (a *App) touchAgentHold(sessionID, tunnelID string) {
	a.holdMu.Lock()
	defer a.holdMu.Unlock()
	if holders := a.agentHeld[tunnelID]; holders != nil {
		if _, ok := holders[sessionID]; ok {
			holders[sessionID] = time.Now()
		}
	}
}

func (a *App) dropAgentHold(sessionID, tunnelID string) {
	a.holdMu.Lock()
	if holders := a.agentHeld[tunnelID]; holders != nil {
		delete(holders, sessionID)
		if len(holders) == 0 {
			delete(a.agentHeld, tunnelID)
		}
	}
	a.holdMu.Unlock()
}

// releaseAgentSession drops every hold of a session that ended.
func (a *App) releaseAgentSession(sessionID string) {
	a.holdMu.Lock()
	for id, holders := range a.agentHeld {
		delete(holders, sessionID)
		if len(holders) == 0 {
			delete(a.agentHeld, id)
		}
	}
	a.holdMu.Unlock()
	a.releaseIdleAgentConnections()
}

// expireAgentHolds drops holds unused for agentIdleTimeout.
func (a *App) expireAgentHolds(ctx context.Context) {
	ticker := time.NewTicker(agentHoldCheck)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		a.dropAgentHoldsIdleSince(time.Now().Add(-agentIdleTimeout))
	}
}

func (a *App) dropAgentHoldsIdleSince(cutoff time.Time) {
	a.holdMu.Lock()
	for id, holders := range a.agentHeld {
		for session, used := range holders {
			if used.Before(cutoff) {
				delete(holders, session)
			}
		}
		if len(holders) == 0 {
			delete(a.agentHeld, id)
		}
	}
	a.holdMu.Unlock()
	a.releaseIdleAgentConnections()
}

// releaseIdleAgentConnections closes connections nobody holds any more: not
// the user, no agent, no open tool. A connection open tools still use passes
// to the tools.
func (a *App) releaseIdleAgentConnections() {
	var idle, toTools []string
	statuses := a.manager.GetStatuses()
	a.holdMu.Lock()
	for id, status := range statuses {
		if !isActiveStatus(status.Status) || a.userOn[id] || len(a.agentHeld[id]) > 0 || !a.agentOpened[id] {
			continue
		}
		delete(a.agentOpened, id)
		if a.toolOpening[id] > 0 || len(a.connectionTabs(id)) > 0 {
			a.toolHeld[id] = true
			toTools = append(toTools, id)
			continue
		}
		if a.toolHeld[id] {
			continue
		}
		idle = append(idle, id)
		a.releasing[id]++
	}
	a.holdMu.Unlock()
	for _, id := range toTools {
		a.emitOwnership(id)
	}
	for _, id := range idle {
		slog.Info("closing a connection no agent uses", "tunnel", id)
		a.appendTunnelLog(id, "info", releasedFromAgent)
		if err := a.manager.Disconnect(id); err != nil {
			slog.Debug("closing an unused agent connection", "tunnel", id, "error", err)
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

// errHostKeyPending says the user has to answer about the server's key first.
var errHostKeyPending = errors.New("the app is asking the user to confirm the server's host key; an agent cannot answer that. " +
	"Ask the user to check the main window, then try again")

// ensureAgentConnection makes sure a tunnel is connected for a call, opening
// it for the session when it is off, and waits until it is up.
func (a *App) ensureAgentConnection(ctx context.Context, sessionID, tunnelID string) error {
	if err := a.waitTunnelUpdate(ctx, tunnelID); err != nil {
		return err
	}
	if _, ok := a.store.GetTunnel(tunnelID); !ok {
		return &tunnelNotFoundError{tunnelID}
	}
	status := a.manager.GetStatuses()[tunnelID]
	if status.Status != config.StatusConnected {
		if err := a.connectForAgent(sessionID, tunnelID); err != nil {
			return fmt.Errorf("connecting %s: %w", tunnelID, err)
		}
	} else {
		a.connectForAgentIfHeld(sessionID, tunnelID)
	}
	return a.waitConnected(ctx, tunnelID)
}

// connectForAgentIfHeld lets a session share a connection that only tools or
// other agents hold, so it stays open while this session uses it.
func (a *App) connectForAgentIfHeld(sessionID, tunnelID string) {
	a.holdMu.Lock()
	shared := !a.userOn[tunnelID] && (a.toolHeld[tunnelID] || len(a.agentHeld[tunnelID]) > 0)
	a.holdMu.Unlock()
	if shared {
		_ = a.connectForAgent(sessionID, tunnelID)
	}
	a.touchAgentHold(sessionID, tunnelID)
}

// hostKeyQuestionFor reports that the user is being asked about the host key
// of a tunnel's server.
func (a *App) hostKeyQuestionFor(tunnelID string) bool {
	a.hostKeyMu.Lock()
	defer a.hostKeyMu.Unlock()
	return a.hostKeyPending != nil && a.hostKeyPending.prompt.TunnelName == tunnelID
}

// waitConnected waits until a tunnel is connected, it fails, or ctx ends.
func (a *App) waitConnected(ctx context.Context, tunnelID string) error {
	deadline := time.NewTimer(agentConnectWait)
	defer deadline.Stop()
	ticker := time.NewTicker(agentConnectPoll)
	defer ticker.Stop()
	for {
		status := a.manager.GetStatuses()[tunnelID]
		switch status.Status {
		case config.StatusConnected:
			return nil
		case config.StatusError:
			return fmt.Errorf("%s did not connect: %s", tunnelID, status.Error)
		case config.StatusDisconnected, "":
			return fmt.Errorf("%s is not connected", tunnelID)
		}
		if a.hostKeyQuestionFor(tunnelID) {
			return errHostKeyPending
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("%s did not connect within %s (status: %s)", tunnelID, agentConnectWait, status.Status)
		case <-ticker.C:
		}
	}
}
