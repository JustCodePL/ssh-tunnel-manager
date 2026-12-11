package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Every MCP call is recorded: in memory for the settings (the last 1000), in
// mcp.log next to app.log, and in the tunnel's own log. File contents and
// command output are never recorded, only their sizes.

const (
	mcpLogLimit       = 1000
	mcpLogFileMaxSize = 5 << 20
	maxLoggedArg      = 200
)

// Results of a logged call.
const (
	mcpResultOK           = "ok"
	mcpResultError        = "error"
	mcpResultDenied       = "denied"
	mcpResultAllowed      = "allowed by the user"
	mcpResultConnected    = "connected"
	mcpResultDisconnected = "disconnected"
)

// mcpLogEntry is one line of the MCP log.
type mcpLogEntry struct {
	Time    time.Time `json:"time"`
	Client  string    `json:"client"`
	Session string    `json:"session"`
	Tool    string    `json:"tool,omitempty"`
	Tunnel  string    `json:"tunnel,omitempty"`
	Args    string    `json:"args,omitempty"`
	Result  string    `json:"result"`
	Detail  string    `json:"detail,omitempty"`
}

// MCPLogEntry is the exported shape for the frontend bindings.
type MCPLogEntry = mcpLogEntry

type mcpAudit struct {
	mu      sync.Mutex
	entries []mcpLogEntry
	path    string
}

// recordMCP adds an entry to the MCP log, the file and the tunnel's log.
func (a *App) recordMCP(entry mcpLogEntry) {
	if entry.Time.IsZero() {
		entry.Time = time.Now()
	}
	a.mcpLog.mu.Lock()
	a.mcpLog.entries = append(a.mcpLog.entries, entry)
	if over := len(a.mcpLog.entries) - mcpLogLimit; over > 0 {
		a.mcpLog.entries = append([]mcpLogEntry(nil), a.mcpLog.entries[over:]...)
	}
	path := a.mcpLog.path
	if path != "" {
		appendMCPLogFile(path, entry)
	}
	a.mcpLog.mu.Unlock()

	if entry.Tunnel != "" && entry.Tool != "" && !isRemoteDesktopID(entry.Tunnel) {
		level := "info"
		if entry.Result == mcpResultError || entry.Result == mcpResultDenied {
			level = "warn"
		}
		msg := fmt.Sprintf("[MCP: %s] %s: %s", entry.Client, entry.Tool, entry.Result)
		if entry.Detail != "" {
			msg += " (" + entry.Detail + ")"
		}
		a.appendTunnelLog(entry.Tunnel, level, msg)
	}
	a.emit(eventMCPLog, entry)
}

// appendMCPLogFile writes one JSON line, starting a new file past 5 MB and
// keeping one previous one.
func appendMCPLogFile(path string, entry mcpLogEntry) {
	if info, err := os.Stat(path); err == nil && info.Size() >= mcpLogFileMaxSize {
		_ = os.Rename(path, path+".old")
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		slog.Debug("mcp: writing the log failed", "error", err)
		return
	}
	defer f.Close()
	data, err := json.Marshal(entry)
	if err == nil {
		_, _ = f.Write(append(data, '\n'))
	}
}

// mcpLogFilePath is mcp.log next to app.log.
func mcpLogFilePath() string {
	path, err := logFilePath()
	if err != nil {
		return ""
	}
	return filepath.Join(filepath.Dir(path), "mcp.log")
}

// GetMCPLog returns the MCP log, newest last, optionally only one tunnel's or
// one client's entries.
func (a *App) GetMCPLog(tunnel, client string) []MCPLogEntry {
	a.mcpLog.mu.Lock()
	defer a.mcpLog.mu.Unlock()
	out := make([]MCPLogEntry, 0, len(a.mcpLog.entries))
	for _, e := range a.mcpLog.entries {
		if tunnel != "" && e.Tunnel != tunnel {
			continue
		}
		if client != "" && e.Client != client {
			continue
		}
		out = append(out, e)
	}
	return out
}

// GetMCPLogClients lists the clients in the MCP log, for its filter.
func (a *App) GetMCPLogClients() []string {
	a.mcpLog.mu.Lock()
	defer a.mcpLog.mu.Unlock()
	seen := map[string]bool{}
	for _, e := range a.mcpLog.entries {
		seen[e.Client] = true
	}
	out := make([]string, 0, len(seen))
	for c := range seen {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// ClearMCPLog empties the log the settings show. The file keeps its lines.
func (a *App) ClearMCPLog() {
	a.mcpLog.mu.Lock()
	a.mcpLog.entries = nil
	a.mcpLog.mu.Unlock()
	a.emit(eventMCPChanged)
}

// summarizeArgs writes a call's arguments for the log: long values cut, and
// file contents replaced by their size.
func summarizeArgs(raw json.RawMessage) string {
	var args map[string]any
	if json.Unmarshal(raw, &args) != nil || len(args) == 0 {
		return ""
	}
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		var value string
		switch v := args[k].(type) {
		case string:
			if k == "content" {
				value = fmt.Sprintf("<%d bytes>", len(v))
			} else {
				value = cutText(v, maxLoggedArg)
			}
		default:
			data, _ := json.Marshal(v)
			value = cutText(string(data), maxLoggedArg)
		}
		parts = append(parts, k+"="+value)
	}
	return strings.Join(parts, " ")
}

func cutText(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", "⏎")
	if len([]rune(s)) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}
