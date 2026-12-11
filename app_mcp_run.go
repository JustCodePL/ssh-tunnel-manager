package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"ssh-tunnel-manager/internal/config"
	"ssh-tunnel-manager/internal/keychain"
	"ssh-tunnel-manager/internal/prefs"
	"ssh-tunnel-manager/internal/ssh"
	"ssh-tunnel-manager/internal/sysstats"
	"ssh-tunnel-manager/internal/windows"
)

// What the MCP tools do. Each runs after CallTool checked the tool against the
// app's level; each checks its target's own level through call.tunnel.

const (
	// mcpMaxText is the most text read_file returns and write_file accepts.
	mcpMaxText = 1 << 20
	// mcpRemoteTimeout bounds the monitoring commands.
	mcpRemoteTimeout = 30 * time.Second
	// agentBusyTouch keeps a connection held while a long call runs.
	agentBusyTouch = time.Minute
)

// busy keeps a tunnel held for the session while a long call runs, so the
// idle timeout does not close it under the call. The returned func ends it.
func (call *mcpCall) busy(tunnelID string) func() {
	a, session := call.app, call.session.ID
	a.touchAgentHold(session, tunnelID)
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(agentBusyTouch)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				a.touchAgentHold(session, tunnelID)
				return
			case <-ticker.C:
				a.touchAgentHold(session, tunnelID)
			}
		}
	}()
	return func() { close(done) }
}

// ---- Tunnels ----

// MCPTunnel is a tunnel as the MCP tools describe it.
type MCPTunnel struct {
	Name        string       `json:"name"`
	Description string       `json:"description,omitempty"`
	Group       string       `json:"group,omitempty"`
	State       string       `json:"state"`
	Error       string       `json:"error,omitempty"`
	HeldBy      string       `json:"heldBy,omitempty"`
	Host        string       `json:"host"`
	Port        int          `json:"port,omitempty"`
	User        string       `json:"user,omitempty"`
	KeyName     string       `json:"keyName,omitempty"`
	ProxyJump   string       `json:"proxyJump,omitempty"`
	AutoConnect bool         `json:"autoConnect,omitempty"`
	Forwards    []MCPForward `json:"forwards"`
	Logins      []MCPLogin   `json:"logins,omitempty"`
	MCPLevel    string       `json:"mcpLevel"`
}

// MCPForward is a port forward, with its index for the forward tools.
type MCPForward struct {
	Index       int    `json:"index"`
	LocalPort   int    `json:"localPort"`
	LocalURL    string `json:"local,omitempty"`
	RemoteHost  string `json:"remoteHost"`
	RemotePort  int    `json:"remotePort"`
	Description string `json:"description,omitempty"`
	Protocol    string `json:"protocol,omitempty"`
}

// MCPLogin is a login assigned to a tunnel or forward: names only.
type MCPLogin struct {
	Protocol string `json:"protocol"`
	Target   string `json:"target,omitempty"`
	Login    string `json:"login"`
	User     string `json:"user,omitempty"`
	Domain   string `json:"domain,omitempty"`
}

func (a *App) mcpTunnel(cfg config.TunnelConfig, status ssh.StatusEvent, p prefs.Prefs, withLogins bool) MCPTunnel {
	t := MCPTunnel{
		Name: cfg.Name, Description: cfg.Description, Group: cfg.Group,
		State: string(status.Status), Error: status.Error,
		Host: cfg.Host, Port: cfg.Port, User: cfg.User, KeyName: keyName(cfg.KeyPath),
		ProxyJump: cfg.ProxyJump, AutoConnect: cfg.AutoConnect,
		Forwards: []MCPForward{}, MCPLevel: levelName(a.effectiveMCPLevel(cfg.ID)),
	}
	if t.State == "" {
		t.State = string(config.StatusDisconnected)
	}
	if isActiveStatus(status.Status) {
		switch {
		case status.HeldByAgent:
			t.HeldBy = "agent"
		case status.HeldByTools:
			t.HeldBy = "tools"
		default:
			t.HeldBy = "user"
		}
	}
	for i, pf := range cfg.PortForwards {
		f := MCPForward{Index: i, LocalPort: pf.LocalPort, RemoteHost: pf.RemoteHost, RemotePort: pf.RemotePort,
			Description: pf.Description, Protocol: pf.EffectiveProtocol()}
		if f.Protocol == config.ForwardProtocolNone {
			f.Protocol = ""
		}
		if pf.Portless && pf.Domain != "" {
			f.LocalURL = pf.Domain
		} else if pf.LocalPort > 0 {
			f.LocalURL = "127.0.0.1:" + strconv.Itoa(pf.LocalPort)
		}
		t.Forwards = append(t.Forwards, f)
	}
	if withLogins {
		t.Logins = mcpLogins(cfg.ID, p)
	}
	return t
}

// mcpLogins lists the logins assigned to a tunnel and its forwards. The
// password stays in the keychain: only the user name and domain are read.
func mcpLogins(tunnelID string, p prefs.Prefs) []MCPLogin {
	names := make(map[string]string, len(p.Credentials))
	for _, c := range p.Credentials {
		names[c.ID] = c.Name
	}
	var out []MCPLogin
	for key, credentialID := range p.CredentialBindings {
		protocol, stateKey, ok := strings.Cut(key, ":")
		if !ok {
			continue
		}
		var target string
		if stateKey != tunnelID {
			rest, found := strings.CutPrefix(stateKey, tunnelID+">")
			if !found {
				continue
			}
			target = rest
		}
		login := MCPLogin{Protocol: protocol, Target: target, Login: names[credentialID]}
		if stored, found, err := keychain.GetLogin(credentialID); err == nil && found {
			login.User, login.Domain = stored.Username, stored.Domain
		}
		out = append(out, login)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Protocol != out[j].Protocol {
			return out[i].Protocol < out[j].Protocol
		}
		return out[i].Target < out[j].Target
	})
	return out
}

func toolListTunnels(call *mcpCall) (any, error) {
	a := call.app
	statuses := a.GetTunnelStatuses()
	p := a.prefs.Get()
	out := []MCPTunnel{}
	for _, cfg := range a.store.GetTunnels() {
		if a.effectiveMCPLevel(cfg.ID) == prefs.MCPOff {
			continue
		}
		out = append(out, a.mcpTunnel(cfg, statuses[cfg.ID], p, true))
	}
	return map[string]any{"tunnels": out}, nil
}

func toolGetTunnel(call *mcpCall) (any, error) {
	var args struct {
		Tunnel string `json:"tunnel"`
	}
	if err := call.decode(&args); err != nil {
		return nil, err
	}
	cfg, err := call.tunnel(args.Tunnel)
	if err != nil {
		return nil, err
	}
	a := call.app
	return a.mcpTunnel(cfg, a.GetTunnelStatuses()[cfg.ID], a.prefs.Get(), true), nil
}

func toolConnectTunnel(call *mcpCall) (any, error) {
	var args struct {
		Tunnel     string `json:"tunnel"`
		Persistent bool   `json:"persistent"`
	}
	if err := call.decode(&args); err != nil {
		return nil, err
	}
	cfg, err := call.tunnel(args.Tunnel)
	if err != nil {
		return nil, err
	}
	a := call.app
	if args.Persistent {
		if err := a.ConnectTunnel(cfg.ID); err != nil {
			return nil, err
		}
		if err := a.waitConnected(call.ctx, cfg.ID); err != nil {
			return nil, err
		}
	} else if err := a.ensureAgentConnection(call.ctx, call.session.ID, cfg.ID); err != nil {
		return nil, err
	}
	status := a.GetTunnelStatuses()[cfg.ID]
	return a.mcpTunnel(cfg, status, a.prefs.Get(), false), nil
}

func toolDisconnectTunnel(call *mcpCall) (any, error) {
	var args struct {
		Tunnel string `json:"tunnel"`
	}
	if err := call.decode(&args); err != nil {
		return nil, err
	}
	cfg, err := call.tunnel(args.Tunnel)
	if err != nil {
		return nil, err
	}
	a := call.app
	if tools := a.GetConnectionTools([]string{cfg.ID}); len(tools) > 0 {
		titles := make([]string, 0, len(tools))
		for _, t := range tools {
			titles = append(titles, t.Title)
		}
		if err := call.askConsent(cfg.ID, "Turn off "+cfg.Name+" and close its windows",
			strings.Join(titles, "\n")); err != nil {
			return nil, err
		}
	}
	if err := a.DisconnectTunnel(cfg.ID); err != nil {
		return nil, err
	}
	return map[string]any{"name": cfg.Name, "state": string(config.StatusDisconnected)}, nil
}

type mcpForwardArgs struct {
	LocalPort   *int    `json:"local_port"`
	RemoteHost  *string `json:"remote_host"`
	RemotePort  *int    `json:"remote_port"`
	Description *string `json:"description"`
	Protocol    *string `json:"protocol"`
}

func (f mcpForwardArgs) apply(pf *config.PortForward) {
	if f.LocalPort != nil {
		pf.LocalPort = *f.LocalPort
	}
	if f.RemoteHost != nil {
		pf.RemoteHost = strings.TrimSpace(*f.RemoteHost)
	}
	if f.RemotePort != nil {
		pf.RemotePort = *f.RemotePort
	}
	if f.Description != nil {
		pf.Description = *f.Description
	}
	if f.Protocol != nil {
		pf.Protocol = *f.Protocol
	}
}

// checkConfigField refuses a value that would break out of its line in
// ~/.ssh/config: control characters, newlines among them, and for a single
// word also spaces and quotes.
func checkConfigField(field, value string, word bool) error {
	for _, r := range value {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return fmt.Errorf("%s cannot contain control characters or line breaks", field)
		}
		if word && (unicode.IsSpace(r) || r == '"' || r == '\'' || r == '#') {
			return fmt.Errorf("%s must be one word, without spaces, quotes or #", field)
		}
	}
	return nil
}

func checkPort(field string, port int) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("%s must be between 1 and 65535", field)
	}
	return nil
}

// checkTunnelFields checks what an agent may write into a Host block.
func checkTunnelFields(cfg config.TunnelConfig) error {
	for _, f := range []struct {
		field, value string
		word         bool
	}{
		{"name", cfg.Name, true}, {"host", cfg.Host, true}, {"user", cfg.User, true},
		{"proxy_jump", cfg.ProxyJump, true}, {"key_path", cfg.KeyPath, false}, {"group", cfg.Group, false},
	} {
		if err := checkConfigField(f.field, f.value, f.word); err != nil {
			return err
		}
	}
	// A pattern would make the Host block apply to other servers too.
	if strings.ContainsAny(cfg.Name, "*?!,") {
		return fmt.Errorf("name cannot contain *, ?, ! or a comma")
	}
	if strings.Contains(cfg.KeyPath, `"`) {
		return fmt.Errorf("key_path cannot contain double quotes")
	}
	// 0 leaves the port out of the Host block: OpenSSH uses 22.
	if cfg.Port != 0 {
		if err := checkPort("port", cfg.Port); err != nil {
			return err
		}
	}
	// Forwards saved earlier keep their ports (the UI allows an empty local
	// port); their text still goes into the file again.
	for _, pf := range cfg.PortForwards {
		if err := checkConfigField("remote_host", pf.RemoteHost, true); err != nil {
			return err
		}
		if err := checkConfigField("forward description", pf.Description, false); err != nil {
			return err
		}
	}
	return nil
}

func validateForward(pf config.PortForward) error {
	if err := checkConfigField("remote_host", pf.RemoteHost, true); err != nil {
		return err
	}
	if err := checkConfigField("forward description", pf.Description, false); err != nil {
		return err
	}
	if pf.LocalPort < 1 || pf.LocalPort > 65535 {
		return fmt.Errorf("local_port must be between 1 and 65535")
	}
	if pf.RemotePort < 1 || pf.RemotePort > 65535 {
		return fmt.Errorf("remote_port must be between 1 and 65535")
	}
	if pf.RemoteHost == "" {
		return fmt.Errorf("remote_host is required")
	}
	return nil
}

func toolAddTunnel(call *mcpCall) (any, error) {
	var args struct {
		Name        string           `json:"name"`
		Host        string           `json:"host"`
		Port        int              `json:"port"`
		User        string           `json:"user"`
		KeyPath     string           `json:"key_path"`
		Group       string           `json:"group"`
		Description string           `json:"description"`
		ProxyJump   string           `json:"proxy_jump"`
		Forwards    []mcpForwardArgs `json:"forwards"`
	}
	if err := call.decode(&args); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(args.Name)
	if name == "" || strings.ContainsAny(name, " \t\"'#") {
		return nil, fmt.Errorf("name must be one word without quotes or #")
	}
	if call.app.nameTaken(name) {
		return nil, fmt.Errorf("the name %q is not available", name)
	}
	cfg := config.TunnelConfig{
		Name: name, Host: strings.TrimSpace(args.Host), Port: args.Port, User: strings.TrimSpace(args.User),
		KeyPath: strings.TrimSpace(args.KeyPath), Group: strings.TrimSpace(args.Group),
		Description: args.Description, ProxyJump: strings.TrimSpace(args.ProxyJump),
	}
	if cfg.Host == "" {
		return nil, fmt.Errorf("host is required")
	}
	if cfg.Port == 0 {
		cfg.Port = 22
	}
	for _, f := range args.Forwards {
		var pf config.PortForward
		f.apply(&pf)
		if err := validateForward(pf); err != nil {
			return nil, err
		}
		cfg.PortForwards = append(cfg.PortForwards, pf)
	}
	if err := checkTunnelFields(cfg); err != nil {
		return nil, err
	}
	if why := call.app.limitedServer(cfg, call.app.effectiveMCPLevel("")); why != "" {
		return nil, &mcpDenied{why}
	}
	call.target = name
	if err := call.app.AddTunnel(cfg); err != nil {
		return nil, err
	}
	added, _ := call.app.store.GetTunnel(name)
	return call.app.mcpTunnel(added, ssh.StatusEvent{}, call.app.prefs.Get(), false), nil
}

func toolUpdateTunnel(call *mcpCall) (any, error) {
	var args struct {
		Tunnel      string  `json:"tunnel"`
		NewName     *string `json:"new_name"`
		Host        *string `json:"host"`
		Port        *int    `json:"port"`
		User        *string `json:"user"`
		KeyPath     *string `json:"key_path"`
		Group       *string `json:"group"`
		Description *string `json:"description"`
		ProxyJump   *string `json:"proxy_jump"`
		AutoConnect *bool   `json:"auto_connect"`
	}
	if err := call.decode(&args); err != nil {
		return nil, err
	}
	before, err := call.tunnel(args.Tunnel)
	if err != nil {
		return nil, err
	}
	// apply changes a copy of the tunnel as the arguments say.
	apply := func(cfg config.TunnelConfig) (config.TunnelConfig, error) {
		if args.NewName != nil {
			name := strings.TrimSpace(*args.NewName)
			if name == "" || strings.ContainsAny(name, " \t\"'#") {
				return cfg, fmt.Errorf("new_name must be one word without quotes or #")
			}
			if name != cfg.ID && call.app.nameTaken(name) {
				return cfg, fmt.Errorf("the name %q is not available", name)
			}
			cfg.Name = name
		}
		setString := func(dst *string, src *string) {
			if src != nil {
				*dst = strings.TrimSpace(*src)
			}
		}
		setString(&cfg.Host, args.Host)
		setString(&cfg.User, args.User)
		setString(&cfg.KeyPath, args.KeyPath)
		setString(&cfg.Group, args.Group)
		setString(&cfg.ProxyJump, args.ProxyJump)
		if args.Description != nil {
			cfg.Description = *args.Description
		}
		if args.Port != nil {
			cfg.Port = *args.Port
			if err := checkPort("port", cfg.Port); err != nil {
				return cfg, err
			}
		}
		if args.AutoConnect != nil {
			cfg.AutoConnect = *args.AutoConnect
		}
		if cfg.Host == "" {
			return cfg, fmt.Errorf("host cannot be empty")
		}
		if err := checkTunnelFields(cfg); err != nil {
			return cfg, err
		}
		// Moving to another server must not reach one the user limited; an
		// edit that keeps the server is fine.
		moved := !strings.EqualFold(cfg.Host, before.Host) || !strings.EqualFold(cfg.ProxyJump, before.ProxyJump)
		if why := call.app.limitedServer(cfg, call.app.effectiveMCPLevel(before.ID)); moved && why != "" {
			return cfg, &mcpDenied{why}
		}
		return cfg, nil
	}
	cfg, err := apply(before)
	if err != nil {
		return nil, err
	}
	// Another server under a trusted name would inherit what the user allowed
	// for this one: its level, its logins and its saved password.
	if changes := connectionChanges(before, cfg); changes != "" {
		if err := call.askConsent(before.ID, "Change the server "+before.Name+" connects to", changes); err != nil {
			return nil, err
		}
		// Apply the arguments to the tunnel as it is now: the user or
		// another call may have saved it while the window was open.
		fresh, ok := call.app.store.GetTunnel(before.ID)
		if !ok || connectionChanges(before, fresh) != "" {
			return nil, fmt.Errorf("%s changed while waiting for the user; nothing was saved", before.Name)
		}
		if cfg, err = apply(fresh); err != nil {
			return nil, err
		}
	}
	if err := call.app.UpdateTunnel(cfg); err != nil {
		return nil, err
	}
	updated, _ := call.app.store.GetTunnel(cfg.Name)
	return call.app.mcpTunnel(updated, call.app.GetTunnelStatuses()[updated.ID], call.app.prefs.Get(), false), nil
}

// nameTaken reports a name a tunnel or remote desktop already has.
func (a *App) nameTaken(name string) bool {
	if _, ok := a.store.GetTunnel(name); ok {
		return true
	}
	_, ok := a.store.GetRemoteDesktop(name)
	return ok
}

// limitedServer refuses a tunnel config that reaches a server through which
// the user gave agents less than level: the same host as, or a jump through,
// a tunnel with a lower level. It returns why, or "".
func (a *App) limitedServer(cfg config.TunnelConfig, level string) string {
	var hops []string
	for _, hop := range strings.Split(cfg.ProxyJump, ",") {
		if hop = strings.TrimSpace(hop); hop != "" {
			hops = append(hops, hopHost(hop))
		}
	}
	for _, d := range a.store.GetRemoteDesktops() {
		if strings.EqualFold(d.Address, cfg.Host) && levelRank(a.effectiveMCPLevel(d.ID)) < levelRank(level) {
			return fmt.Sprintf("The user limited what agents may do on %s; a tunnel to the same server gets no more.", cfg.Host)
		}
	}
	for _, t := range a.store.GetTunnels() {
		if t.ID == cfg.ID || levelRank(a.effectiveMCPLevel(t.ID)) >= levelRank(level) {
			continue
		}
		if strings.EqualFold(t.Host, cfg.Host) {
			return fmt.Sprintf("The user limited what agents may do on %s; a tunnel to the same server gets no more.", cfg.Host)
		}
		for _, hop := range hops {
			if strings.EqualFold(hop, t.Name) || strings.EqualFold(hop, t.Host) {
				return fmt.Sprintf("The user limited what agents may do on %s; a tunnel cannot jump through it.", hop)
			}
		}
	}
	return ""
}

// limitedAddress refuses a remote desktop address that is the address of a
// remote desktop, or the server of a tunnel, agents have less than level on.
func (a *App) limitedAddress(address, level, selfID string) string {
	for _, d := range a.store.GetRemoteDesktops() {
		if d.ID != selfID && strings.EqualFold(d.Address, address) && levelRank(a.effectiveMCPLevel(d.ID)) < levelRank(level) {
			return fmt.Sprintf("The user limited what agents may do on %s; a remote desktop at the same address gets no more.", address)
		}
	}
	for _, t := range a.store.GetTunnels() {
		if strings.EqualFold(t.Host, address) && levelRank(a.effectiveMCPLevel(t.ID)) < levelRank(level) {
			return fmt.Sprintf("The user limited what agents may do on %s; a remote desktop at the same address gets no more.", address)
		}
	}
	return ""
}

// hopHost is the host of one ProxyJump hop, [user@]host[:port].
func hopHost(hop string) string {
	if i := strings.LastIndex(hop, "@"); i >= 0 {
		hop = hop[i+1:]
	}
	if strings.HasPrefix(hop, "[") {
		if i := strings.Index(hop, "]"); i > 0 {
			return hop[1:i]
		}
	}
	if i := strings.LastIndex(hop, ":"); i >= 0 && strings.Count(hop, ":") == 1 {
		hop = hop[:i]
	}
	return hop
}

// connectionChanges describes the changes to where a tunnel connects, one per
// line, or returns "" when there are none.
func connectionChanges(before, after config.TunnelConfig) string {
	var lines []string
	add := func(field, from, to string) {
		if from != to {
			lines = append(lines, fmt.Sprintf("%s: %s → %s", field, orNone(from), orNone(to)))
		}
	}
	add("Host", before.Host, after.Host)
	add("Port", strconv.Itoa(before.Port), strconv.Itoa(after.Port))
	add("User", before.User, after.User)
	add("Key", before.KeyPath, after.KeyPath)
	add("ProxyJump", before.ProxyJump, after.ProxyJump)
	return strings.Join(lines, "\n")
}

func orNone(v string) string {
	if v == "" || v == "0" {
		return "(none)"
	}
	return v
}

func toolSetDescription(call *mcpCall) (any, error) {
	var args struct {
		Target      string `json:"target"`
		Description string `json:"description"`
	}
	if err := call.decode(&args); err != nil {
		return nil, err
	}
	a := call.app
	if isRemoteDesktopID(args.Target) {
		d, err := a.remoteDesktop(args.Target)
		if err != nil {
			return nil, err
		}
		if err := a.checkMCPAllowed(call, d.ID); err != nil {
			return nil, err
		}
		d.Description = args.Description
		if err := a.UpdateRemoteDesktop(d.Name, d); err != nil {
			return nil, err
		}
		saved, _ := a.store.GetRemoteDesktop(d.Name)
		return map[string]any{"target": saved.ID, "description": saved.Description}, nil
	}
	cfg, err := call.tunnel(args.Target)
	if err != nil {
		return nil, err
	}
	cfg.Description = args.Description
	if err := a.UpdateTunnel(cfg); err != nil {
		return nil, err
	}
	saved, _ := a.store.GetTunnel(cfg.ID)
	return map[string]any{"target": saved.Name, "description": saved.Description}, nil
}

func toolDeleteTunnel(call *mcpCall) (any, error) {
	var args struct {
		Tunnel string `json:"tunnel"`
	}
	if err := call.decode(&args); err != nil {
		return nil, err
	}
	cfg, err := call.tunnel(args.Tunnel)
	if err != nil {
		return nil, err
	}
	detail := fmt.Sprintf("Host %s (%s)", cfg.Name, cfg.Host)
	if n := len(cfg.PortForwards); n > 0 {
		detail += fmt.Sprintf(", %d port forwards", n)
	}
	if err := call.askConsent(cfg.ID, "Delete the tunnel "+cfg.Name, detail); err != nil {
		return nil, err
	}
	call.app.closeConnectionTools(cfg.ID)
	if err := call.app.DeleteTunnel(cfg.ID); err != nil {
		return nil, err
	}
	return map[string]any{"deleted": cfg.Name}, nil
}

func forwardLabel(pf config.PortForward) string {
	return fmt.Sprintf("127.0.0.1:%d → %s:%d", pf.LocalPort, pf.RemoteHost, pf.RemotePort)
}

func toolAddForward(call *mcpCall) (any, error) {
	var args struct {
		Tunnel string `json:"tunnel"`
		mcpForwardArgs
	}
	if err := call.decode(&args); err != nil {
		return nil, err
	}
	cfg, err := call.tunnel(args.Tunnel)
	if err != nil {
		return nil, err
	}
	var pf config.PortForward
	args.apply(&pf)
	if err := validateForward(pf); err != nil {
		return nil, err
	}
	cfg.PortForwards = append(cfg.PortForwards, pf)
	if err := call.app.UpdateTunnel(cfg); err != nil {
		return nil, err
	}
	updated, _ := call.app.store.GetTunnel(cfg.ID)
	return call.app.mcpTunnel(updated, call.app.GetTunnelStatuses()[updated.ID], call.app.prefs.Get(), false), nil
}

func (call *mcpCall) forwardAt(cfg config.TunnelConfig, index int) error {
	if index < 0 || index >= len(cfg.PortForwards) {
		return fmt.Errorf("%s has no forward with index %d; get_tunnel lists them", cfg.Name, index)
	}
	return nil
}

func toolUpdateForward(call *mcpCall) (any, error) {
	var args struct {
		Tunnel string `json:"tunnel"`
		Index  int    `json:"index"`
		mcpForwardArgs
	}
	if err := call.decode(&args); err != nil {
		return nil, err
	}
	cfg, err := call.tunnel(args.Tunnel)
	if err != nil {
		return nil, err
	}
	if err := call.forwardAt(cfg, args.Index); err != nil {
		return nil, err
	}
	forwards := append([]config.PortForward(nil), cfg.PortForwards...)
	args.apply(&forwards[args.Index])
	if err := validateForward(forwards[args.Index]); err != nil {
		return nil, err
	}
	cfg.PortForwards = forwards
	if err := call.app.UpdateTunnel(cfg); err != nil {
		return nil, err
	}
	updated, _ := call.app.store.GetTunnel(cfg.ID)
	return call.app.mcpTunnel(updated, call.app.GetTunnelStatuses()[updated.ID], call.app.prefs.Get(), false), nil
}

func toolDeleteForward(call *mcpCall) (any, error) {
	var args struct {
		Tunnel string `json:"tunnel"`
		Index  int    `json:"index"`
	}
	if err := call.decode(&args); err != nil {
		return nil, err
	}
	cfg, err := call.tunnel(args.Tunnel)
	if err != nil {
		return nil, err
	}
	if err := call.forwardAt(cfg, args.Index); err != nil {
		return nil, err
	}
	pf := cfg.PortForwards[args.Index]
	if err := call.askConsent(cfg.ID, "Delete a port forward of "+cfg.Name, forwardLabel(pf)); err != nil {
		return nil, err
	}
	// Re-read: the tunnel may have changed while the user decided.
	cfg, err = call.tunnel(args.Tunnel)
	if err != nil {
		return nil, err
	}
	index := -1
	for i, f := range cfg.PortForwards {
		if f.LocalPort == pf.LocalPort && f.RemoteHost == pf.RemoteHost && f.RemotePort == pf.RemotePort {
			index = i
			break
		}
	}
	if index < 0 {
		return nil, fmt.Errorf("the forward %s no longer exists", forwardLabel(pf))
	}
	cfg.PortForwards = append(append([]config.PortForward(nil), cfg.PortForwards[:index]...), cfg.PortForwards[index+1:]...)
	if err := call.app.UpdateTunnel(cfg); err != nil {
		return nil, err
	}
	return map[string]any{"tunnel": cfg.Name, "deleted": forwardLabel(pf)}, nil
}

// ---- Files ----

// withSFTP runs fn with SFTP on a tunnel, connected for the session.
func (call *mcpCall) withSFTP(tunnel string, fn func(cfg config.TunnelConfig, s *ssh.SFTPSession) (any, error)) (any, error) {
	cfg, err := call.connected(tunnel)
	if err != nil {
		return nil, err
	}
	defer call.busy(cfg.ID)()
	client, err := call.app.manager.NewSFTP(cfg.ID)
	if err != nil {
		return nil, fmt.Errorf("opening SFTP on %s: %w", cfg.Name, err)
	}
	s := ssh.NewSFTPSessionOn(client)
	defer s.Close()
	return fn(cfg, s)
}

func toolListDir(call *mcpCall) (any, error) {
	var args struct {
		Tunnel string `json:"tunnel"`
		Path   string `json:"path"`
	}
	if err := call.decode(&args); err != nil {
		return nil, err
	}
	return call.withSFTP(args.Tunnel, func(_ config.TunnelConfig, s *ssh.SFTPSession) (any, error) {
		dir := s.ResolvePath(args.Path)
		entries, err := s.List(dir)
		if err != nil {
			return nil, err
		}
		call.sizes = fmt.Sprintf("%d entries", len(entries))
		if entries == nil {
			entries = []ssh.FileEntry{}
		}
		return map[string]any{"path": dir, "entries": entries}, nil
	})
}

func toolReadFile(call *mcpCall) (any, error) {
	var args struct {
		Tunnel string `json:"tunnel"`
		Path   string `json:"path"`
		Offset int64  `json:"offset"`
		Limit  int64  `json:"limit"`
	}
	if err := call.decode(&args); err != nil {
		return nil, err
	}
	if args.Offset < 0 {
		return nil, fmt.Errorf("offset cannot be negative")
	}
	if args.Limit <= 0 || args.Limit > mcpMaxText {
		args.Limit = mcpMaxText
	}
	return call.withSFTP(args.Tunnel, func(_ config.TunnelConfig, s *ssh.SFTPSession) (any, error) {
		p := s.ResolvePath(args.Path)
		r, err := s.ReadRange(p, args.Offset, args.Limit)
		if err != nil {
			return nil, err
		}
		out := map[string]any{"path": p, "size": r.Size, "type": r.MimeType, "modTime": r.ModTime}
		if r.Binary {
			out["binary"] = true
			out["message"] = "This is a binary file; its content is not returned. download_file copies it to this computer."
			call.sizes = fmt.Sprintf("binary, %d bytes", r.Size)
			return out, nil
		}
		data := r.Data
		// A file that reports size 0 (/proc) may go on past a full read.
		more := args.Offset+int64(len(data)) < r.Size || r.Size == 0 && int64(len(data)) == args.Limit
		// Cut at a character boundary: a cut character is read on the next
		// call, unless nothing would be left to return.
		if more {
			if trimmed := trimPartialRune(data); len(trimmed) > 0 {
				data = trimmed
			}
		}
		next := args.Offset + int64(len(data))
		out["offset"] = args.Offset
		out["content"] = strings.ToValidUTF8(string(data), "�")
		out["bytes"] = len(data)
		if more {
			out["nextOffset"] = next
			out["truncated"] = true
		}
		call.sizes = fmt.Sprintf("%d of %d bytes", len(data), r.Size)
		return out, nil
	})
}

func toolFileInfo(call *mcpCall) (any, error) {
	var args struct {
		Tunnel string `json:"tunnel"`
		Path   string `json:"path"`
	}
	if err := call.decode(&args); err != nil {
		return nil, err
	}
	return call.withSFTP(args.Tunnel, func(_ config.TunnelConfig, s *ssh.SFTPSession) (any, error) {
		return s.Stat(s.ResolvePath(args.Path))
	})
}

func localAbsolute(p string) (string, error) {
	p = strings.TrimSpace(p)
	if strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		p = filepath.Join(home, p[2:])
	}
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("the local path must be absolute: %q", p)
	}
	return filepath.Clean(p), nil
}

func toolDownload(call *mcpCall) (any, error) {
	var args struct {
		Tunnel     string `json:"tunnel"`
		RemotePath string `json:"remote_path"`
		LocalPath  string `json:"local_path"`
	}
	if err := call.decode(&args); err != nil {
		return nil, err
	}
	local, err := localAbsolute(args.LocalPath)
	if err != nil {
		return nil, err
	}
	if why := protectedLocalPath(local); why != "" {
		return nil, &mcpDenied{fmt.Sprintf("%s belongs to %s; agents cannot write there.", local, why)}
	}
	return call.withSFTP(args.Tunnel, func(cfg config.TunnelConfig, s *ssh.SFTPSession) (any, error) {
		remote := s.ResolvePath(args.RemotePath)
		info, err := s.Stat(remote)
		if err != nil {
			return nil, err
		}
		if info.IsDir {
			return nil, fmt.Errorf("%s is a directory; download_file copies one file", remote)
		}
		mode := os.FileMode(0o644)
		if st, statErr := os.Stat(local); statErr == nil {
			if st.IsDir() {
				return nil, fmt.Errorf("%s is a directory on this computer; give the file's full path", local)
			}
			// "For this session" covers this one local file, not every file.
			if err := call.askConsent(cfg.ID, "Overwrite a file on this computer",
				fmt.Sprintf("%s\nwith %s:%s (%d bytes)", local, cfg.Name, remote, info.Size), local); err != nil {
				return nil, err
			}
			mode = st.Mode().Perm()
		}
		if err := downloadReplacing(call.ctx, s, remote, local, mode); err != nil {
			return nil, err
		}
		call.sizes = fmt.Sprintf("%d bytes", info.Size)
		return map[string]any{"remotePath": remote, "localPath": local, "bytes": info.Size}, nil
	})
}

// downloadReplacing downloads into a temporary file next to local and renames
// it into place, so a failed copy leaves the old file whole and a symlink at
// local is replaced rather than followed.
func downloadReplacing(ctx context.Context, s *ssh.SFTPSession, remote, local string, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(local), "."+filepath.Base(local)+".stm-*")
	if err != nil {
		return fmt.Errorf("creating a temporary file next to %s: %w", local, err)
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	if err := s.Download(ctx, remote, tmpPath, nil); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Chmod(tmpPath, mode); err != nil {
		slog.Warn("setting the mode of a downloaded file", "path", local, "error", err)
	}
	if err := os.Rename(tmpPath, local); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("moving the download to %s: %w", local, err)
	}
	return nil
}

// trimPartialRune drops a UTF-8 character cut off at the end of data, and
// nothing else: invalid bytes earlier on stay as they are.
func trimPartialRune(data []byte) []byte {
	for back := 1; back <= utf8.UTFMax && back <= len(data); back++ {
		start := len(data) - back
		if !utf8.RuneStart(data[start]) {
			continue
		}
		if data[start] >= utf8.RuneSelf && !utf8.FullRune(data[start:]) {
			return data[:start]
		}
		return data
	}
	return data
}

func toolWriteFile(call *mcpCall) (any, error) {
	var args struct {
		Tunnel  string `json:"tunnel"`
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := call.decode(&args); err != nil {
		return nil, err
	}
	if len(args.Content) > mcpMaxText {
		return nil, fmt.Errorf("the content has %d bytes, at most %d are allowed; upload_file copies larger files", len(args.Content), mcpMaxText)
	}
	return call.withSFTP(args.Tunnel, func(cfg config.TunnelConfig, s *ssh.SFTPSession) (any, error) {
		p := s.ResolvePath(args.Path)
		existing, statErr := s.Stat(p)
		created := statErr != nil
		if !created {
			if existing.IsDir {
				return nil, fmt.Errorf("%s is a directory", p)
			}
			if err := call.askConsent(cfg.ID, "Overwrite a file on "+cfg.Name,
				fmt.Sprintf("%s (%d bytes now, %d bytes after)", p, existing.Size, len(args.Content))); err != nil {
				return nil, err
			}
		}
		if _, _, err := s.WriteText(p, args.Content, time.Time{}); err != nil {
			return nil, err
		}
		call.sizes = fmt.Sprintf("%d bytes", len(args.Content))
		return map[string]any{"path": p, "bytes": len(args.Content), "created": created}, nil
	})
}

func toolUpload(call *mcpCall) (any, error) {
	var args struct {
		Tunnel     string `json:"tunnel"`
		LocalPath  string `json:"local_path"`
		RemotePath string `json:"remote_path"`
	}
	if err := call.decode(&args); err != nil {
		return nil, err
	}
	local, err := localAbsolute(args.LocalPath)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(local)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", local, err)
	}
	if st.IsDir() {
		return nil, fmt.Errorf("%s is a directory; upload_file copies one file", local)
	}
	if err := call.app.refuseSecretFile(local); err != nil {
		return nil, err
	}
	return call.withSFTP(args.Tunnel, func(cfg config.TunnelConfig, s *ssh.SFTPSession) (any, error) {
		remote := s.ResolvePath(args.RemotePath)
		if existing, statErr := s.Stat(remote); statErr == nil {
			if existing.IsDir {
				return nil, fmt.Errorf("%s is a directory; give the file's full path", remote)
			}
			if err := call.askConsent(cfg.ID, "Overwrite a file on "+cfg.Name,
				fmt.Sprintf("%s (%d bytes now)\nwith %s (%d bytes)", remote, existing.Size, local, st.Size())); err != nil {
				return nil, err
			}
		}
		n, err := s.UploadTo(call.ctx, local, remote)
		if err != nil {
			return nil, err
		}
		call.sizes = fmt.Sprintf("%d bytes", n)
		return map[string]any{"localPath": local, "remotePath": remote, "bytes": n}, nil
	})
}

// refuseSecretFile keeps the user's keys on this computer: an agent must not
// copy a private key to a server, where it could read it.
func (a *App) refuseSecretFile(local string) error {
	refused := &mcpDenied{fmt.Sprintf("%s looks like an SSH key or SSH configuration; agents cannot upload those.", local)}
	resolved := local
	if r, err := filepath.EvalSymlinks(local); err == nil {
		resolved = r
	}
	if insideSSHDir(resolved) {
		return refused
	}
	for _, t := range a.store.GetTunnels() {
		if t.KeyPath == "" {
			continue
		}
		key := expandHome(t.KeyPath)
		if r, err := filepath.EvalSymlinks(key); err == nil {
			key = r
		}
		if key == resolved {
			return refused
		}
	}
	f, err := os.Open(resolved)
	if err != nil {
		return fmt.Errorf("reading %s: %w", local, err)
	}
	defer f.Close()
	head := make([]byte, 4096)
	n, _ := f.Read(head)
	if strings.Contains(string(head[:n]), "PRIVATE KEY-----") || strings.Contains(string(head[:n]), "PuTTY-User-Key-File") {
		return refused
	}
	return nil
}

// insideSSHDir reports a path in ~/.ssh, where the SSH config, keys and
// known hosts live.
func insideSSHDir(p string) bool {
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	return withinDir(p, filepath.Join(home, ".ssh"))
}

// withinDir reports a path that is dir or inside it. It compares files, not
// names, so another spelling on a case-insensitive disk or a symbolic link
// still counts; for a path that does not exist yet its nearest existing
// parent decides. When dir does not exist yet either, its nearest existing
// parent is compared as a file and the rest by name, ignoring case.
func withinDir(p, dir string) bool {
	base, rest := filepath.Clean(dir), ""
	target, err := os.Stat(base)
	for err != nil {
		parent := filepath.Dir(base)
		if parent == base {
			return false
		}
		rest = filepath.Join(filepath.Base(base), rest)
		base = parent
		target, err = os.Stat(base)
	}
	below := ""
	for current := filepath.Clean(p); ; {
		if info, err := os.Stat(current); err == nil && os.SameFile(info, target) {
			return rest == "" || strings.EqualFold(below, rest) ||
				strings.HasPrefix(strings.ToLower(below), strings.ToLower(rest)+string(filepath.Separator))
		}
		parent := filepath.Dir(current)
		if parent == current {
			return false
		}
		below = filepath.Join(filepath.Base(current), below)
		current = parent
	}
}

// sameFile reports two paths that name one existing file.
func sameFile(a, b string) bool {
	ia, errA := os.Stat(a)
	ib, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(ia, ib)
}

// protectedLocalPath refuses places an agent must not write on this
// computer: the SSH directory, the app's own data and log files, and what
// runs at login. It returns why.
func protectedLocalPath(p string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	dirs := map[string]string{
		filepath.Join(home, ".ssh"):                          "the SSH directory",
		filepath.Join(home, ".config", "ssh-tunnel-manager"): "the app's settings and logs",
		filepath.Join(home, "Library", "LaunchAgents"):       "programs that start at login",
		filepath.Join(home, ".config", "autostart"):          "programs that start at login",
		filepath.Join(home, ".config", "systemd"):            "services that start at login",
		filepath.Join(home, ".config", "fish"):               "the shell's startup files",
		filepath.Join(home, "AppData", "Roaming", "Microsoft", "Windows", "Start Menu", "Programs", "Startup"): "programs that start at login",
	}
	for dir, why := range dirs {
		if withinDir(p, dir) {
			return why
		}
	}
	// Hidden files and folders in the home folder hold settings that run
	// code (shell, git, editors); Library and AppData hold the system's.
	if rel, ok := relativeToHome(p, home); ok {
		parts := strings.Split(rel, string(filepath.Separator))
		lower := make([]string, len(parts))
		for i, part := range parts {
			if strings.HasPrefix(part, ".") && part != "." {
				return "the hidden settings in your home folder"
			}
			lower[i] = strings.ToLower(part)
		}
		// iCloud Drive and the cloud storage folders live in Library too.
		synced := len(lower) > 1 && (lower[1] == "mobile documents" || lower[1] == "cloudstorage")
		if lower[0] == "library" && !synced || lower[0] == "appdata" {
			return "your system settings"
		}
		// Documents may sit in OneDrive.
		for i := 0; i+1 < len(lower); i++ {
			if lower[i] == "documents" && (lower[i+1] == "powershell" || lower[i+1] == "windowspowershell") {
				return "PowerShell's startup files"
			}
		}
	}
	return ""
}

// relativeToHome returns p below the home folder, or false when p is not in
// it. It compares folders as files, so another spelling of the home folder
// (case, firmlinks) counts, and it also tries p with its symbolic links
// resolved, so a link into a hidden folder counts as that folder.
func relativeToHome(p, home string) (string, bool) {
	homeInfo, err := os.Stat(home)
	if err != nil {
		return "", false
	}
	for _, candidate := range []string{resolveExisting(filepath.Clean(p)), filepath.Clean(p)} {
		below := ""
		for current := candidate; ; {
			if info, err := os.Stat(current); err == nil && os.SameFile(info, homeInfo) {
				if below != "" {
					return below, true
				}
				break
			}
			parent := filepath.Dir(current)
			if parent == current {
				break
			}
			below = filepath.Join(filepath.Base(current), below)
			current = parent
		}
	}
	return "", false
}

// resolveExisting resolves the symbolic links in the longest existing part
// of p and keeps the rest as written.
func resolveExisting(p string) string {
	rest := ""
	for current := p; ; {
		if real, err := filepath.EvalSymlinks(current); err == nil {
			return filepath.Join(real, rest)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return p
		}
		rest = filepath.Join(filepath.Base(current), rest)
		current = parent
	}
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

func toolMakeDir(call *mcpCall) (any, error) {
	var args struct {
		Tunnel string `json:"tunnel"`
		Path   string `json:"path"`
	}
	if err := call.decode(&args); err != nil {
		return nil, err
	}
	return call.withSFTP(args.Tunnel, func(_ config.TunnelConfig, s *ssh.SFTPSession) (any, error) {
		p := s.ResolvePath(args.Path)
		if err := s.Mkdir(p); err != nil {
			return nil, err
		}
		return map[string]any{"path": p, "created": true}, nil
	})
}

func toolRename(call *mcpCall) (any, error) {
	var args struct {
		Tunnel string `json:"tunnel"`
		From   string `json:"from"`
		To     string `json:"to"`
	}
	if err := call.decode(&args); err != nil {
		return nil, err
	}
	return call.withSFTP(args.Tunnel, func(cfg config.TunnelConfig, s *ssh.SFTPSession) (any, error) {
		from, to := s.ResolvePath(args.From), s.ResolvePath(args.To)
		if _, err := s.Stat(from); err != nil {
			return nil, err
		}
		replace := false
		if existing, err := s.Stat(to); err == nil {
			if existing.IsDir {
				return nil, fmt.Errorf("%s is a directory; it is not replaced", to)
			}
			if err := call.askConsent(cfg.ID, "Replace a file on "+cfg.Name,
				fmt.Sprintf("%s (%d bytes)\nwith %s", to, existing.Size, from)); err != nil {
				return nil, err
			}
			replace = true
		}
		var err error
		if replace {
			err = s.RenameReplace(from, to)
		} else {
			err = s.Rename(from, to)
		}
		if err != nil {
			return nil, err
		}
		return map[string]any{"from": from, "to": to}, nil
	})
}

func toolDelete(call *mcpCall) (any, error) {
	var args struct {
		Tunnel string `json:"tunnel"`
		Path   string `json:"path"`
	}
	if err := call.decode(&args); err != nil {
		return nil, err
	}
	return call.withSFTP(args.Tunnel, func(cfg config.TunnelConfig, s *ssh.SFTPSession) (any, error) {
		p := s.ResolvePath(args.Path)
		if p == "/" || p == s.Home() {
			return nil, fmt.Errorf("refusing to delete %s", p)
		}
		info, err := s.Stat(p)
		if err != nil {
			return nil, err
		}
		what := fmt.Sprintf("%s (%d bytes)", p, info.Size)
		if info.IsDir && !info.IsLink {
			what = p + " and everything in it"
		}
		if err := call.askConsent(cfg.ID, "Delete on "+cfg.Name, what); err != nil {
			return nil, err
		}
		// Delete only what the user saw.
		if now, err := s.Stat(p); err != nil || now.IsDir != info.IsDir || now.IsLink != info.IsLink ||
			now.Size != info.Size || !now.ModTime.Equal(info.ModTime) {
			return nil, fmt.Errorf("%s changed while waiting for the user; nothing was deleted", p)
		}
		if err := s.Remove(p); err != nil {
			return nil, err
		}
		return map[string]any{"deleted": p}, nil
	})
}

// ---- Commands ----

// MCPCommandResult is what run_command returns.
type MCPCommandResult struct {
	ExitCode   *int   `json:"exitCode"`
	Signal     string `json:"signal,omitempty"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	Omitted    string `json:"omitted,omitempty"`
	TimedOut   bool   `json:"timedOut,omitempty"`
	DurationMs int64  `json:"durationMs"`
	Hint       string `json:"hint,omitempty"`
}

func toolRunCommand(call *mcpCall) (any, error) {
	var args struct {
		Tunnel  string `json:"tunnel"`
		Command string `json:"command"`
		Timeout int    `json:"timeout_seconds"`
	}
	if err := call.decode(&args); err != nil {
		return nil, err
	}
	if err := validateCommand(args.Command); err != nil {
		return nil, err
	}
	cfg, err := call.tunnel(args.Tunnel)
	if err != nil {
		return nil, err
	}
	timeout := ssh.CommandTimeoutFromSeconds(args.Timeout)
	if err := call.askConsent(cfg.ID, "Run a command on "+cfg.Name, args.Command); err != nil {
		return nil, err
	}
	if err := call.app.ensureAgentConnection(call.ctx, call.session.ID, cfg.ID); err != nil {
		return nil, err
	}
	defer call.busy(cfg.ID)()
	result, err := call.app.runTunnelCommand(call.ctx, cfg.ID, args.Command, timeout, nil)
	if err != nil {
		return nil, err
	}
	out := MCPCommandResult{
		ExitCode: result.ExitCode, Signal: result.Signal, Stdout: result.Stdout, Stderr: result.Stderr,
		TimedOut: result.TimedOut, DurationMs: result.DurationMs, Hint: result.Hint,
	}
	var omitted []string
	if result.StdoutOmitted > 0 {
		omitted = append(omitted, fmt.Sprintf("%d bytes from the middle of stdout", result.StdoutOmitted))
	}
	if result.StderrOmitted > 0 {
		omitted = append(omitted, fmt.Sprintf("%d bytes from the middle of stderr", result.StderrOmitted))
	}
	out.Omitted = strings.Join(omitted, "; ")
	exit := "no exit code"
	if result.ExitCode != nil {
		exit = "exit " + strconv.Itoa(*result.ExitCode)
	}
	call.sizes = fmt.Sprintf("%s, stdout %d bytes, stderr %d bytes", exit, result.StdoutBytes, result.StderrBytes)
	return out, nil
}

// ---- Monitoring ----

// monitored finds a tunnel for a monitoring call and connects it.
func (call *mcpCall) monitored(tunnel string) (config.TunnelConfig, func(), error) {
	cfg, err := call.connected(tunnel)
	if err != nil {
		return cfg, nil, err
	}
	return cfg, call.busy(cfg.ID), nil
}

func toolServerStats(call *mcpCall) (any, error) {
	var args struct {
		Tunnel string `json:"tunnel"`
	}
	if err := call.decode(&args); err != nil {
		return nil, err
	}
	cfg, done, err := call.monitored(args.Tunnel)
	if err != nil {
		return nil, err
	}
	defer done()
	stats, err := call.app.GetServerStats(cfg.ID)
	if err != nil {
		return nil, err
	}
	disks, diskErr := call.app.GetDiskUsage(cfg.ID)
	out := map[string]any{"stats": stats}
	if diskErr != nil {
		out["disksError"] = diskErr.Error()
	} else {
		if disks == nil {
			disks = []sysstats.DiskMount{}
		}
		out["disks"] = disks
	}
	return out, nil
}

func toolListProcesses(call *mcpCall) (any, error) {
	var args struct {
		Tunnel string `json:"tunnel"`
		Limit  int    `json:"limit"`
	}
	if err := call.decode(&args); err != nil {
		return nil, err
	}
	cfg, done, err := call.monitored(args.Tunnel)
	if err != nil {
		return nil, err
	}
	defer done()
	stats, err := call.app.GetProcessStats(cfg.ID)
	if err != nil {
		return nil, err
	}
	if stats.UnsupportedOS != "" {
		return nil, fmt.Errorf("the process list needs a Linux server; %s runs %s", cfg.Name, stats.UnsupportedOS)
	}
	limit := args.Limit
	if limit <= 0 {
		limit = 40
	}
	if len(stats.Processes) > limit {
		stats.Processes = stats.Processes[:limit]
	}
	return stats, nil
}

func toolListContainers(call *mcpCall) (any, error) {
	var args struct {
		Tunnel string `json:"tunnel"`
	}
	if err := call.decode(&args); err != nil {
		return nil, err
	}
	cfg, done, err := call.monitored(args.Tunnel)
	if err != nil {
		return nil, err
	}
	defer done()
	containers, err := call.app.ListDockerContainers(cfg.ID, true)
	if err != nil {
		return nil, err
	}
	return map[string]any{"containers": containers}, nil
}

func toolContainerAction(call *mcpCall) (any, error) {
	var args struct {
		Tunnel    string `json:"tunnel"`
		Container string `json:"container"`
		Action    string `json:"action"`
	}
	if err := call.decode(&args); err != nil {
		return nil, err
	}
	switch args.Action {
	case "start", "stop", "restart":
	default:
		return nil, fmt.Errorf("action must be start, stop or restart")
	}
	container := strings.TrimSpace(args.Container)
	if container == "" || strings.HasPrefix(container, "-") {
		return nil, fmt.Errorf("give a container ID or name")
	}
	cfg, err := call.tunnel(args.Tunnel)
	if err != nil {
		return nil, err
	}
	if args.Action != "start" {
		if err := call.askConsent(cfg.ID, strings.ToUpper(args.Action[:1])+args.Action[1:]+" a container on "+cfg.Name,
			"docker "+args.Action+" "+container); err != nil {
			return nil, err
		}
	}
	if err := call.app.ensureAgentConnection(call.ctx, call.session.ID, cfg.ID); err != nil {
		return nil, err
	}
	defer call.busy(cfg.ID)()
	out, err := call.app.runRemoteTimeout(cfg.ID, "docker "+args.Action+" "+shellSingleQuote(container)+" 2>&1", dockerCommandTimeout)
	if err != nil {
		if msg := strings.TrimSpace(out); msg != "" {
			return nil, errors.New(msg)
		}
		return nil, err
	}
	return map[string]any{"container": container, "action": args.Action, "done": true}, nil
}

func toolKillProcess(call *mcpCall) (any, error) {
	var args struct {
		Tunnel string `json:"tunnel"`
		PID    int    `json:"pid"`
		Signal string `json:"signal"`
	}
	if err := call.decode(&args); err != nil {
		return nil, err
	}
	if args.PID <= 1 {
		return nil, fmt.Errorf("give a process ID above 1")
	}
	signal := strings.ToUpper(strings.TrimPrefix(strings.ToUpper(args.Signal), "SIG"))
	if signal == "" {
		signal = "TERM"
	}
	switch signal {
	case "TERM", "KILL", "HUP", "INT":
	default:
		return nil, fmt.Errorf("signal must be TERM, KILL, HUP or INT")
	}
	cfg, err := call.tunnel(args.Tunnel)
	if err != nil {
		return nil, err
	}
	if err := call.app.ensureAgentConnection(call.ctx, call.session.ID, cfg.ID); err != nil {
		return nil, err
	}
	defer call.busy(cfg.ID)()
	pid := strconv.Itoa(args.PID)
	// Show the user what the process is before asking.
	what, _ := call.app.runRemoteTimeout(cfg.ID, "ps -o user=,args= -p "+pid+" 2>/dev/null", mcpRemoteTimeout)
	what = strings.TrimSpace(what)
	if what == "" {
		return nil, fmt.Errorf("no process %s on %s", pid, cfg.Name)
	}
	if err := call.askConsent(cfg.ID, "Kill a process on "+cfg.Name,
		fmt.Sprintf("kill -%s %s\n%s", signal, pid, cutText(what, 500))); err != nil {
		return nil, err
	}
	// The ID may belong to another process after the wait.
	now, _ := call.app.runRemoteTimeout(cfg.ID, "ps -o user=,args= -p "+pid+" 2>/dev/null", mcpRemoteTimeout)
	if strings.TrimSpace(now) != what {
		return nil, fmt.Errorf("process %s changed or ended while waiting for the user; nothing was sent", pid)
	}
	out, err := call.app.runRemoteTimeout(cfg.ID, "kill -"+signal+" "+pid+" 2>&1", mcpRemoteTimeout)
	if err != nil {
		if msg := strings.TrimSpace(out); msg != "" {
			return nil, errors.New(msg)
		}
		return nil, err
	}
	return map[string]any{"pid": args.PID, "signal": signal, "sent": true}, nil
}

// ---- Logs ----

func toolTunnelLogs(call *mcpCall) (any, error) {
	var args struct {
		Tunnel string `json:"tunnel"`
		Limit  int    `json:"limit"`
	}
	if err := call.decode(&args); err != nil {
		return nil, err
	}
	cfg, err := call.tunnel(args.Tunnel)
	if err != nil {
		return nil, err
	}
	logs := call.app.GetTunnelLogs(cfg.ID)
	limit := args.Limit
	if limit <= 0 {
		limit = 100
	}
	if len(logs) > limit {
		logs = logs[len(logs)-limit:]
	}
	return map[string]any{"tunnel": cfg.Name, "entries": logs}, nil
}

// ---- Remote desktops ----

// MCPDesktop is a remote desktop the app can open.
type MCPDesktop struct {
	Target      string `json:"target"`
	Name        string `json:"name"`
	Protocol    string `json:"protocol"`
	Address     string `json:"address"`
	Via         string `json:"via,omitempty"`
	RemoteHost  string `json:"remoteHost,omitempty"`
	RemotePort  int    `json:"remotePort,omitempty"`
	Description string `json:"description,omitempty"`
	State       string `json:"state"`
}

func toolListDesktops(call *mcpCall) (any, error) {
	a := call.app
	p := a.prefs.Get()
	out := []MCPDesktop{}
	var direct []string
	for _, d := range a.GetRemoteDesktops() {
		if a.effectiveMCPLevel(d.ID) == prefs.MCPOff {
			continue
		}
		direct = append(direct, d.ID)
		out = append(out, MCPDesktop{Target: d.ID, Name: d.Name, Protocol: d.Protocol,
			Address: remoteDesktopAddress(d), Description: d.Description})
	}
	reachable := a.CheckRemoteDesktops(direct)
	for i := range out {
		out[i].State = "unreachable"
		if reachable[out[i].Target] {
			out[i].State = "reachable"
		}
	}
	statuses := a.GetTunnelStatuses()
	for _, cfg := range a.store.GetTunnels() {
		if a.effectiveMCPLevel(cfg.ID) == prefs.MCPOff {
			continue
		}
		state := string(statuses[cfg.ID].Status)
		if state == "" {
			state = string(config.StatusDisconnected)
		}
		state = "tunnel " + state
		tools := p.HostTools[cfg.ID]
		for _, protocol := range []string{config.ForwardProtocolRDP, config.ForwardProtocolVNC} {
			if protocol == config.ForwardProtocolRDP && tools.RDP || protocol == config.ForwardProtocolVNC && tools.VNC {
				out = append(out, MCPDesktop{Target: cfg.Name, Name: cfg.Name, Protocol: protocol,
					Address: cfg.Host, Via: cfg.Name, Description: cfg.Description, State: state})
			}
		}
		for _, pf := range cfg.PortForwards {
			protocol := pf.EffectiveProtocol()
			if protocol != config.ForwardProtocolRDP && protocol != config.ForwardProtocolVNC {
				continue
			}
			name := pf.Description
			if name == "" {
				name = fmt.Sprintf("%s:%d", pf.RemoteHost, pf.RemotePort)
			}
			out = append(out, MCPDesktop{Target: cfg.Name, Name: name, Protocol: protocol,
				Address: fmt.Sprintf("%s:%d", pf.RemoteHost, pf.RemotePort), Via: cfg.Name,
				RemoteHost: pf.RemoteHost, RemotePort: pf.RemotePort, State: state})
		}
	}
	return map[string]any{"desktops": out}, nil
}

func toolOpenDesktop(call *mcpCall) (any, error) {
	var args struct {
		Target     string `json:"target"`
		Protocol   string `json:"protocol"`
		RemoteHost string `json:"remote_host"`
		RemotePort int    `json:"remote_port"`
	}
	if err := call.decode(&args); err != nil {
		return nil, err
	}
	a := call.app
	if isRemoteDesktopID(args.Target) {
		d, err := a.remoteDesktop(args.Target)
		if err != nil {
			return nil, err
		}
		if err := a.checkMCPAllowed(call, d.ID); err != nil {
			return nil, err
		}
		if err := a.OpenRemoteDesktop(d.ID); err != nil {
			return nil, err
		}
		return map[string]any{"opened": d.Name, "protocol": d.Protocol}, nil
	}
	cfg, err := call.tunnel(args.Target)
	if err != nil {
		return nil, err
	}
	protocol := args.Protocol
	if args.RemoteHost != "" || args.RemotePort != 0 {
		found := false
		for _, pf := range cfg.PortForwards {
			if pf.RemoteHost == args.RemoteHost && pf.RemotePort == args.RemotePort {
				found = true
				if protocol == "" {
					protocol = pf.EffectiveProtocol()
				}
			}
		}
		if !found {
			return nil, fmt.Errorf("%s has no forward to %s:%d", cfg.Name, args.RemoteHost, args.RemotePort)
		}
	}
	var tool windows.Tool
	switch protocol {
	case config.ForwardProtocolRDP:
		tool = windows.ToolRDP
	case config.ForwardProtocolVNC:
		tool = windows.ToolVNC
	default:
		return nil, fmt.Errorf("protocol must be rdp or vnc")
	}
	if _, err := a.OpenTool(windows.Spec{Tool: tool, TunnelID: cfg.ID, RemoteHost: args.RemoteHost, RemotePort: args.RemotePort}); err != nil {
		return nil, err
	}
	return map[string]any{"opened": cfg.Name, "protocol": protocol}, nil
}
