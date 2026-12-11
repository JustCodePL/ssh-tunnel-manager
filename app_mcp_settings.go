package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	"ssh-tunnel-manager/internal/prefs"
)

// The MCP tab of the settings: the app's level, the tools in groups, the
// connected agents and the config to copy into an MCP client.

// mcpServerName is the name the copied config gives the server.
const mcpServerName = "stm"

// MCPToolView is a tool as the settings show it.
type MCPToolView struct {
	Name        string `json:"name"`
	Title       string `json:"title"`
	Group       string `json:"group"`
	Description string `json:"description"`
	Write       bool   `json:"write"`
	Enabled     bool   `json:"enabled"`
	DefaultOn   bool   `json:"defaultOn"`
	// Consent is "always" or "sometimes" for a tool that can ask the user
	// first; ConsentNote says when.
	Consent     string `json:"consent,omitempty"`
	ConsentNote string `json:"consentNote,omitempty"`
	AskFirst    bool   `json:"askFirst"`
}

// MCPGroupView is a group of tools.
type MCPGroupView struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// MCPSettingsView is everything the MCP tab shows.
type MCPSettingsView struct {
	Level   string         `json:"level"`
	Groups  []MCPGroupView `json:"groups"`
	Tools   []MCPToolView  `json:"tools"`
	Clients []MCPClient    `json:"clients"`
	// Listening is false when the app could not open its socket.
	Listening bool `json:"listening"`
	// Executable is the app's binary; ClaudeCommand and JSONConfig register
	// it with an MCP client.
	Executable    string `json:"executable"`
	ClaudeCommand string `json:"claudeCommand"`
	JSONConfig    string `json:"jsonConfig"`
}

// GetMCPSettings returns the MCP tab's state.
func (a *App) GetMCPSettings() MCPSettingsView {
	view := MCPSettingsView{
		Level:   mcpLevel(a.prefs.Get().MCP.Level),
		Groups:  make([]MCPGroupView, 0, len(mcpGroups)),
		Tools:   make([]MCPToolView, 0, len(mcpTools)),
		Clients: a.GetMCPClients(),
	}
	for _, g := range mcpGroups {
		view.Groups = append(view.Groups, MCPGroupView(g))
	}
	for _, t := range mcpTools {
		view.Tools = append(view.Tools, MCPToolView{
			Name: t.Name, Title: t.Title, Group: t.Group, Description: t.Description, Write: t.Write,
			Enabled: a.mcpToolEnabled(t), DefaultOn: t.DefaultOn,
			Consent: t.Consent, ConsentNote: t.ConsentNote, AskFirst: t.Consent != consentNever && a.mcpAskFirst(t),
		})
	}
	a.mcp.mu.Lock()
	view.Listening = a.mcp.listener != nil
	a.mcp.mu.Unlock()
	if exe, err := appExecutable(); err == nil {
		view.Executable = exe
		view.ClaudeCommand, view.JSONConfig = mcpClientConfig(exe)
	}
	return view
}

// mcpClientConfig returns the claude mcp add command and the JSON entry
// that register the app's binary as an MCP server.
func mcpClientConfig(exe string) (string, string) {
	command := fmt.Sprintf("claude mcp add %s -- %s %s", mcpServerName, shellQuoteForDisplay(exe), mcpCommand)
	config := map[string]any{"mcpServers": map[string]any{
		mcpServerName: map[string]any{"command": exe, "args": []string{mcpCommand}},
	}}
	data, _ := json.MarshalIndent(config, "", "  ")
	return command, string(data)
}

// shellQuoteForDisplay quotes a path for a command the user pastes into a
// shell: double quotes, which also work in PowerShell and cmd.
func shellQuoteForDisplay(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}

// SetMCPLevel sets the app's MCP level.
func (a *App) SetMCPLevel(level string) error {
	switch level {
	case prefs.MCPOff, prefs.MCPRead, prefs.MCPReadWrite, prefs.MCPBypass:
	default:
		return fmt.Errorf("unknown MCP level %q", level)
	}
	p := a.prefs.Get()
	if mcpLevel(p.MCP.Level) == level {
		return nil
	}
	p.MCP.Level = level
	return a.saveMCPSettings(p)
}

// SetMCPToolsEnabled turns tools on or off, by name.
func (a *App) SetMCPToolsEnabled(names []string, enabled bool) error {
	p := a.prefs.Get()
	tools := maps.Clone(p.MCP.Tools)
	if tools == nil {
		tools = map[string]bool{}
	}
	for _, name := range names {
		tool := mcpToolByName[name]
		if tool == nil {
			return fmt.Errorf("unknown MCP tool %q", name)
		}
		if enabled == tool.DefaultOn {
			delete(tools, name)
		} else {
			tools[name] = enabled
		}
	}
	p.MCP.Tools = tools
	return a.saveMCPSettings(p)
}

// SetMCPAskFirst turns a tool's consent window on or off.
func (a *App) SetMCPAskFirst(name string, ask bool) error {
	tool := mcpToolByName[name]
	if tool == nil {
		return fmt.Errorf("unknown MCP tool %q", name)
	}
	if tool.Consent == consentNever {
		return fmt.Errorf("%s never asks first", name)
	}
	p := a.prefs.Get()
	askFirst := maps.Clone(p.MCP.AskFirst)
	if askFirst == nil {
		askFirst = map[string]bool{}
	}
	if ask {
		delete(askFirst, name)
	} else {
		askFirst[name] = false
	}
	p.MCP.AskFirst = askFirst
	return a.saveMCPSettings(p)
}

func (a *App) saveMCPSettings(p prefs.Prefs) error {
	if err := a.prefs.Set(p); err != nil {
		return err
	}
	a.clearMCPAllowances()
	a.notifyMCPToolsChanged()
	a.mcpSessionsChanged()
	a.emit(eventSettingsChange)
	return nil
}

// clearMCPAllowances forgets what the user allowed "for this session": a
// changed setting asks again.
func (a *App) clearMCPAllowances() {
	a.mcp.mu.Lock()
	a.mcp.allowed = make(map[mcpAllowance]bool)
	a.mcp.mu.Unlock()
}

// clearMCPAllowancesFor forgets what the user allowed for these tunnels or
// remote desktops, which now name another server or nothing.
func (a *App) clearMCPAllowancesFor(targets ...string) {
	a.mcp.mu.Lock()
	defer a.mcp.mu.Unlock()
	for key := range a.mcp.allowed {
		for _, target := range targets {
			// Allowing the change itself for the session stays.
			if key.target == target && key.tool != "update_tunnel" {
				delete(a.mcp.allowed, key)
			}
		}
	}
}

// validateMCPOverride checks a tunnel's or remote desktop's MCP level.
func validateMCPOverride(level string) error {
	switch level {
	case "", prefs.MCPOff, prefs.MCPRead, prefs.MCPReadWrite, prefs.MCPBypass:
		return nil
	}
	return fmt.Errorf("unknown MCP level %q", level)
}
