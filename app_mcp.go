package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"ssh-tunnel-manager/internal/config"
	"ssh-tunnel-manager/internal/mcp"
	"ssh-tunnel-manager/internal/prefs"
)

// The app serves MCP on a local socket; `<binary> mcp` passes a client's stdio
// session to it. Every call is checked against the level the user chose, for
// the whole app and per tunnel, and against the tools the user turned on.

const (
	eventMCPChanged = "mcp:changed"
	eventMCPLog     = "mcp:log"
)

// mcpHandler serves MCP sessions for the app. It is a type of its own so
// the handler's methods are not bound to the frontend.
type mcpHandler struct{ *App }

// mcpServer holds the sessions of connected agents.
type mcpServer struct {
	mu       sync.Mutex
	listener net.Listener
	sessions map[string]*mcpSessionState
	nextID   int
	// allowed holds what the user allowed "for this session", until the app
	// quits: tool and target.
	allowed map[mcpAllowance]bool
}

type mcpSessionState struct {
	session   *mcp.Session
	client    string
	connected time.Time
}

// MCPClient is a connected agent, as the settings show it.
type MCPClient struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Version   string    `json:"version"`
	Connected time.Time `json:"connected"`
}

// mcpLevel returns a saved level, with empty and unknown values as off.
func mcpLevel(level string) string {
	switch level {
	case prefs.MCPRead, prefs.MCPReadWrite, prefs.MCPBypass:
		return level
	}
	return prefs.MCPOff
}

func levelRank(level string) int {
	switch level {
	case prefs.MCPRead:
		return 1
	case prefs.MCPReadWrite:
		return 2
	case prefs.MCPBypass:
		return 3
	}
	return 0
}

// levelName is how the settings name a level.
func levelName(level string) string {
	switch level {
	case prefs.MCPRead:
		return "Read only"
	case prefs.MCPReadWrite:
		return "Read & write"
	case prefs.MCPBypass:
		return "Bypass"
	}
	return "Off"
}

// startMCP listens for agents. A failure only logs: the rest of the app works
// without MCP.
func (a *App) startMCP() {
	path, err := mcp.SocketPath()
	if err != nil {
		slog.Warn("mcp: no socket path", "error", err)
		return
	}
	listener, err := mcp.Listen(path)
	if err != nil {
		slog.Warn("mcp: not listening", "path", path, "error", err)
		return
	}
	a.mcp.mu.Lock()
	a.mcp.listener = listener
	a.mcp.mu.Unlock()
	slog.Info("mcp: listening", "path", path)
	go a.acceptMCP(listener)
	go a.expireAgentHolds(a.baseContext())
}

func (a *App) acceptMCP(listener net.Listener) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				slog.Warn("mcp: accept failed", "error", err)
			}
			return
		}
		a.mcp.mu.Lock()
		a.mcp.nextID++
		id := fmt.Sprintf("mcp-%d", a.mcp.nextID)
		a.mcp.mu.Unlock()
		go mcp.Serve(conn, id, mcp.ServerInfo{Name: "ssh-tunnel-manager", Title: "SSH Tunnel Manager", Version: Version}, mcpHandler{a})
	}
}

// stopMCP closes the listener and every session.
func (a *App) stopMCP() {
	a.mcp.mu.Lock()
	listener := a.mcp.listener
	a.mcp.listener = nil
	var sessions []*mcp.Session
	for _, s := range a.mcp.sessions {
		sessions = append(sessions, s.session)
	}
	a.mcp.mu.Unlock()
	if listener != nil {
		_ = listener.Close()
	}
	for _, s := range sessions {
		s.Close()
	}
}

// Opened implements mcp.Handler.
func (h mcpHandler) Opened(s *mcp.Session) {
	a := h.App
	a.mcp.mu.Lock()
	a.mcp.sessions[s.ID] = &mcpSessionState{session: s, client: s.Client.Name, connected: time.Now()}
	a.mcp.mu.Unlock()
	a.recordMCP(mcpLogEntry{Client: s.Client.Name, Session: s.ID, Tool: "", Result: mcpResultConnected})
	a.mcpSessionsChanged()
}

// Closed implements mcp.Handler.
func (h mcpHandler) Closed(s *mcp.Session) {
	a := h.App
	a.mcp.mu.Lock()
	delete(a.mcp.sessions, s.ID)
	a.mcp.mu.Unlock()
	a.recordMCP(mcpLogEntry{Client: s.Client.Name, Session: s.ID, Result: mcpResultDisconnected})
	a.releaseAgentSession(s.ID)
	a.mcpSessionsChanged()
}

// mcpSessionsChanged updates the tray and the settings. While MCP is off a
// connected client can only ask for its status, so the tray counts none.
func (a *App) mcpSessionsChanged() {
	clients := len(a.GetMCPClients())
	if mcpLevel(a.prefs.Get().MCP.Level) == prefs.MCPOff {
		clients = 0
	}
	a.tray.SetMCPClients(clients)
	a.emit(eventMCPChanged)
}

// GetMCPClients lists the connected agents.
func (a *App) GetMCPClients() []MCPClient {
	a.mcp.mu.Lock()
	defer a.mcp.mu.Unlock()
	out := make([]MCPClient, 0, len(a.mcp.sessions))
	for id, s := range a.mcp.sessions {
		out = append(out, MCPClient{ID: id, Name: s.client, Version: s.session.Client.Version, Connected: s.connected})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Connected.Before(out[j].Connected) })
	return out
}

// notifyMCPToolsChanged makes every client read the tool list again.
func (a *App) notifyMCPToolsChanged() {
	a.mcp.mu.Lock()
	var sessions []*mcp.Session
	for _, s := range a.mcp.sessions {
		sessions = append(sessions, s.session)
	}
	a.mcp.mu.Unlock()
	for _, s := range sessions {
		s.NotifyToolsChanged()
	}
}

// Instructions implements mcp.Handler.
func (h mcpHandler) Instructions(*mcp.Session) string {
	a := h.App
	settings := a.prefs.Get().MCP
	if mcpLevel(settings.Level) == prefs.MCPOff {
		return mcp.DisabledMessage
	}
	return "SSH Tunnel Manager runs the user's SSH tunnels. Its tools act on the tunnels the user configured, " +
		"over the app's own connections. Tunnels are named as in the app (their Host alias in ~/.ssh/config). " +
		"A tool that needs a connection opens it if the tunnel is off; that connection closes when this session ends " +
		"or after 30 minutes unused, unless connect_tunnel was called with persistent: true. Some actions wait for the " +
		"user to allow them in a window of the app. Call status to see what the user allowed."
}

// effectiveMCPLevel returns the level for a target: the tunnel's or remote
// desktop's override, or the app's level. With the app's level off, MCP is
// off for everything.
func (a *App) effectiveMCPLevel(targetID string) string {
	p := a.prefs.Get()
	global := mcpLevel(p.MCP.Level)
	if global == prefs.MCPOff || targetID == "" {
		return global
	}
	if override := p.Tunnels[targetID].MCP; override != "" {
		return mcpLevel(override)
	}
	return global
}

// highestMCPLevel is the highest level any target has.
func (a *App) highestMCPLevel() string {
	p := a.prefs.Get()
	global := mcpLevel(p.MCP.Level)
	if global == prefs.MCPOff {
		return global
	}
	best := global
	for _, settings := range p.Tunnels {
		if settings.MCP != "" && levelRank(mcpLevel(settings.MCP)) > levelRank(best) {
			best = mcpLevel(settings.MCP)
		}
	}
	return best
}

func (a *App) mcpToolEnabled(tool *mcpTool) bool {
	if enabled, ok := a.prefs.Get().MCP.Tools[tool.Name]; ok {
		return enabled
	}
	return tool.DefaultOn
}

func (a *App) mcpAskFirst(tool *mcpTool) bool {
	if ask, ok := a.prefs.Get().MCP.AskFirst[tool.Name]; ok {
		return ask
	}
	return true
}

// ListTools implements mcp.Handler: the status tool, and every tool the user
// turned on that some target's level allows.
func (h mcpHandler) ListTools(*mcp.Session) []mcp.Tool {
	a := h.App
	tools := []mcp.Tool{mcp.StatusTool()}
	highest := levelRank(a.highestMCPLevel())
	if highest == 0 {
		return tools
	}
	for _, tool := range mcpTools {
		if !a.mcpToolEnabled(tool) {
			continue
		}
		if tool.Write && highest < levelRank(prefs.MCPReadWrite) {
			continue
		}
		// A tool for the whole app goes by the app's level, not a tunnel's.
		if !tool.Targeted && levelRank(a.effectiveMCPLevel("")) < levelRank(tool.needs()) {
			continue
		}
		tools = append(tools, tool.describe())
	}
	return tools
}

// mcpCall is one tool call being run.
type mcpCall struct {
	app     *App
	ctx     context.Context
	session *mcp.Session
	tool    *mcpTool
	args    json.RawMessage
	// target is the tunnel or remote desktop the call acts on, once known.
	target string
	// sizes notes how much data the call moved, for the log.
	sizes string
	// consent notes how the user answered a consent window.
	consent string
}

// mcpDenied is an error the user's settings or answer caused.
type mcpDenied struct{ msg string }

func (e *mcpDenied) Error() string { return e.msg }

// CallTool implements mcp.Handler.
func (h mcpHandler) CallTool(ctx context.Context, s *mcp.Session, name string, args json.RawMessage) mcp.ToolResult {
	a := h.App
	if name == mcp.StatusToolName {
		status := a.mcpStatus()
		return jsonResult(status)
	}
	tool := mcpToolByName[name]
	call := &mcpCall{app: a, ctx: ctx, session: s, tool: tool, args: args}
	if tool == nil {
		return mcp.TextResult("Unknown tool "+name+". Call status to see what is available.", true)
	}
	var result any
	err := a.checkMCPAllowed(call, "")
	if err == nil {
		result, err = tool.Run(call)
	}
	entry := mcpLogEntry{Client: s.Client.Name, Session: s.ID, Tool: name, Tunnel: call.target, Args: summarizeArgs(args), Detail: call.sizes}
	var denied *mcpDenied
	switch {
	case err == nil:
		entry.Result = mcpResultOK
		if call.consent != "" {
			entry.Result = call.consent
		}
	case errors.As(err, &denied):
		entry.Result = mcpResultDenied
		entry.Detail = err.Error()
	default:
		entry.Result = mcpResultError
		entry.Detail = err.Error()
	}
	a.recordMCP(entry)
	if err != nil {
		return mcp.TextResult(err.Error(), true)
	}
	return jsonResult(result)
}

// checkMCPAllowed refuses a call the settings do not allow for target. It is
// called once with no target, and again by tools once they know theirs.
func (a *App) checkMCPAllowed(call *mcpCall, target string) error {
	tool := call.tool
	if mcpLevel(a.prefs.Get().MCP.Level) == prefs.MCPOff {
		return &mcpDenied{mcp.DisabledMessage}
	}
	if !a.mcpToolEnabled(tool) {
		return &mcpDenied{fmt.Sprintf("The user turned the tool %s off in Settings → MCP.", tool.Name)}
	}
	need := tool.needs()
	if target == "" {
		// Before the target is known, the highest level anywhere is enough;
		// a call without a target needs the app's own level.
		level := a.highestMCPLevel()
		if !tool.Targeted {
			level = a.effectiveMCPLevel("")
		}
		if levelRank(level) < levelRank(need) {
			return &mcpDenied{fmt.Sprintf("%s needs %s access; MCP is set to %s. The user can change it in Settings → MCP.",
				tool.Name, levelName(need), levelName(level))}
		}
		return nil
	}
	call.target = target
	level := a.effectiveMCPLevel(target)
	if levelRank(level) < levelRank(need) {
		if level == prefs.MCPOff {
			// Hidden from agents: answer as for a name that does not exist.
			return hiddenTargetError(target)
		}
		return &mcpDenied{fmt.Sprintf("%s needs %s access to %s; it has %s. The user can change it in the tunnel's settings.",
			tool.Name, levelName(need), displayTarget(target), levelName(level))}
	}
	return nil
}

// MCPStatus is what the status tool returns.
type MCPStatus struct {
	Enabled bool              `json:"enabled"`
	Level   string            `json:"level"`
	Version string            `json:"version"`
	Groups  map[string]string `json:"groups"`
	Message string            `json:"message"`
}

func (a *App) mcpStatus() MCPStatus {
	level := mcpLevel(a.prefs.Get().MCP.Level)
	status := MCPStatus{Enabled: level != prefs.MCPOff, Level: levelName(level), Version: Version, Groups: map[string]string{}}
	if !status.Enabled {
		status.Message = mcp.DisabledMessage
		return status
	}
	for _, group := range mcpGroups {
		var on, total int
		for _, tool := range mcpTools {
			if tool.Group != group.ID {
				continue
			}
			total++
			if a.mcpToolEnabled(tool) {
				on++
			}
		}
		switch {
		case on == 0:
			status.Groups[group.Label] = "off"
		case on == total:
			status.Groups[group.Label] = "on"
		default:
			status.Groups[group.Label] = fmt.Sprintf("%d of %d tools on", on, total)
		}
	}
	status.Message = "Tunnels may override the level; list_tunnels shows each tunnel's level. " +
		"Tools that are off or need a higher level are not listed."
	return status
}

func jsonResult(v any) mcp.ToolResult {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return mcp.TextResult("encoding the result: "+err.Error(), true)
	}
	result := mcp.ToolResult{Content: []mcp.Content{{Type: "text", Text: string(data)}}}
	// Structured content must be an object.
	if strings.HasPrefix(strings.TrimSpace(string(data)), "{") {
		result.StructuredContent = json.RawMessage(data)
	}
	return result
}

// hiddenTargetError is the error for a target that does not exist, given for
// one the user turned MCP off for, so an agent cannot tell the two apart.
func hiddenTargetError(target string) error {
	if isRemoteDesktopID(target) {
		return &remoteDesktopNotFoundError{strings.TrimPrefix(target, config.RemoteDesktopIDPrefix)}
	}
	return fmt.Errorf("no tunnel named %q; call list_tunnels for the names", target)
}
