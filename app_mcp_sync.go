package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"

	"ssh-tunnel-manager/internal/config"
	"ssh-tunnel-manager/internal/prefs"
	"ssh-tunnel-manager/internal/sshconfig"
)

// Exporting and importing the app's config over MCP. The export is the same
// SSH config text the Export button writes, for the tunnels and remote
// desktops agents may see. The import makes the app match a file: it adds
// what is new, changes what differs and deletes what the file leaves out,
// after the user agreed to the whole change.

// mcpVisible reports a tunnel or remote desktop agents may see.
func (a *App) mcpVisible(id string) bool {
	return a.effectiveMCPLevel(id) != prefs.MCPOff
}

// mcpWritable reports a tunnel or remote desktop agents may change.
func (a *App) mcpWritable(id string) bool {
	return levelRank(a.effectiveMCPLevel(id)) >= levelRank(prefs.MCPReadWrite)
}

func toolExportConfig(call *mcpCall) (any, error) {
	if err := call.decode(&struct{}{}); err != nil {
		return nil, err
	}
	a := call.app
	var tunnels []config.TunnelConfig
	for _, t := range a.store.GetTunnels() {
		if a.mcpVisible(t.ID) {
			// A ProxyCommand often carries a token; it stays on this computer.
			t.ProxyCommand = ""
			tunnels = append(tunnels, t)
		}
	}
	var desktops []config.RemoteDesktop
	for _, d := range a.store.GetRemoteDesktops() {
		if a.mcpVisible(d.ID) {
			desktops = append(desktops, d)
		}
	}
	content := exportContent(tunnels, desktops)
	call.sizes = fmt.Sprintf("%d hosts, %d remote desktops", len(tunnels), len(desktops))
	return map[string]any{"config": content, "hosts": len(tunnels), "remoteDesktops": len(desktops)}, nil
}

// configSyncPlan is what an import changes.
type configSyncPlan struct {
	AddHosts      []string `json:"addHosts"`
	ChangeHosts   []string `json:"changeHosts"`
	DeleteHosts   []string `json:"deleteHosts"`
	AddDesktops   []string `json:"addRemoteDesktops"`
	ChangeDesktop []string `json:"changeRemoteDesktops"`
	DeleteDesktop []string `json:"deleteRemoteDesktops"`
	// Unavailable names entries left as they are: the name belongs to a
	// tunnel or remote desktop agents may not change.
	Unavailable []string `json:"unavailable"`

	addHosts      []config.TunnelConfig
	changeHosts   []config.TunnelConfig
	addDesktops   []config.RemoteDesktop
	changeDesktop []config.RemoteDesktop
	details       []string
	syncDesktops  bool
	// targets are the existing tunnels and remote desktops the plan changes
	// or deletes.
	targets []string
}

// bypass reports a plan the user lets agents carry out without asking:
// every target it touches, and the app for what it adds, is at Bypass.
func (p *configSyncPlan) bypass(a *App) bool {
	if len(p.addHosts)+len(p.addDesktops) > 0 && a.effectiveMCPLevel("") != prefs.MCPBypass {
		return false
	}
	for _, id := range p.targets {
		if a.effectiveMCPLevel(id) != prefs.MCPBypass {
			return false
		}
	}
	return true
}

func (p *configSyncPlan) empty() bool {
	return len(p.addHosts)+len(p.changeHosts)+len(p.DeleteHosts)+
		len(p.addDesktops)+len(p.changeDesktop)+len(p.DeleteDesktop) == 0
}

func toolImportConfig(call *mcpCall) (any, error) {
	var args struct {
		Config string `json:"config"`
		DryRun bool   `json:"dry_run"`
	}
	if err := call.decode(&args); err != nil {
		return nil, err
	}
	if len(args.Config) > mcpMaxText {
		return nil, fmt.Errorf("the config has %d bytes, at most %d are allowed", len(args.Config), mcpMaxText)
	}
	plan, err := call.app.planConfigSync(args.Config)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"plan": plan, "dryRun": args.DryRun}
	if args.DryRun || plan.empty() {
		out["applied"] = false
		return out, nil
	}
	// "For this session" covers this same change again, not any change.
	detail := strings.Join(plan.details, "\n")
	sum := sha256.Sum256([]byte(detail))
	if err := call.askConsentBypass(plan.bypass(call.app), "", "Make the app's config match a file", detail, hex.EncodeToString(sum[:])); err != nil {
		return nil, err
	}
	// Apply only what the user saw: the app's config may have changed
	// while the window was open.
	now, err := call.app.planConfigSync(args.Config)
	if err != nil {
		return nil, err
	}
	if strings.Join(now.details, "\n") != strings.Join(plan.details, "\n") {
		return nil, fmt.Errorf("the app's config changed while waiting for the user; nothing was changed")
	}
	failed := call.app.applyConfigSync(plan)
	out["applied"] = true
	if len(failed) > 0 {
		out["applied"] = "partly"
		out["failed"] = failed
	}
	call.sizes = fmt.Sprintf("+%d ~%d -%d hosts", len(plan.AddHosts), len(plan.ChangeHosts), len(plan.DeleteHosts))
	return out, nil
}

// planConfigSync compares the config text with the app's tunnels and remote
// desktops. It refuses a file with no Host blocks, which would delete every
// tunnel, and a file with an entry it could not save.
func (a *App) planConfigSync(text string) (*configSyncPlan, error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	scanner := bufio.NewScanner(strings.NewReader(text))
	scanner.Buffer(make([]byte, 64*1024), mcpMaxText)
	entries, err := sshconfig.Parse(scanner)
	if err != nil {
		return nil, fmt.Errorf("reading the config: %w", err)
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("the config has no Host blocks (wildcard hosts are not tunnels); nothing was changed. " +
			"An import makes the app match the file, so an empty one would delete every tunnel")
	}
	lines := strings.Split(text, "\n")
	plan := &configSyncPlan{syncDesktops: sshconfig.HasRemoteDesktopsSection(lines)}

	inFile := map[string]bool{}
	for _, e := range entries {
		if inFile[e.Alias] {
			return nil, fmt.Errorf("the config has two Host blocks named %q", e.Alias)
		}
		inFile[e.Alias] = true
		cfg := entryToTunnel(e)
		cfg.SourceFile = ""
		if isRemoteDesktopID(cfg.Name) {
			return nil, fmt.Errorf("host %q: a host name cannot start with %q", cfg.Name, config.RemoteDesktopIDPrefix)
		}
		if err := checkTunnelFields(cfg); err != nil {
			return nil, fmt.Errorf("host %q: %w", cfg.Name, err)
		}
		if err := checkImportedHost(cfg); err != nil {
			return nil, fmt.Errorf("host %q: %w", cfg.Name, err)
		}
		current, exists := a.store.GetTunnel(cfg.Name)
		// A ProxyCommand runs on this computer: an agent can neither add
		// nor change one. The export leaves it out, and a host keeps its own.
		limited := exists && !a.mcpWritable(current.ID)
		if !limited && cfg.ProxyCommand != "" && (!exists || cfg.ProxyCommand != current.ProxyCommand) {
			return nil, &mcpDenied{fmt.Sprintf("host %q: an agent cannot set ProxyCommand; the user can add it in the app", cfg.Name)}
		}
		if exists {
			cfg.ProxyCommand = current.ProxyCommand
		}
		switch {
		case !exists:
			if _, taken := a.store.GetRemoteDesktop(cfg.Name); taken {
				return nil, fmt.Errorf("host %q: the name is not available", cfg.Name)
			}
			if why := a.limitedServer(cfg, a.effectiveMCPLevel("")); why != "" {
				return nil, &mcpDenied{"Host " + cfg.Name + ": " + why}
			}
			plan.addHosts = append(plan.addHosts, cfg)
			plan.AddHosts = append(plan.AddHosts, cfg.Name)
			plan.details = append(plan.details, "+ Host "+cfg.Name+" ("+tunnelAddress(cfg)+")")
		case !a.mcpWritable(current.ID):
			// A hidden tunnel is not named back.
			if a.mcpVisible(current.ID) {
				plan.Unavailable = append(plan.Unavailable, cfg.Name)
			}
		default:
			cfg.ID = current.ID
			cfg.SourceFile = current.SourceFile
			moved := !strings.EqualFold(cfg.Host, current.Host) || !strings.EqualFold(cfg.ProxyJump, current.ProxyJump)
			if why := a.limitedServer(cfg, a.effectiveMCPLevel(current.ID)); moved && why != "" {
				return nil, &mcpDenied{"Host " + cfg.Name + ": " + why}
			}
			if changes := hostChanges(current, cfg); changes != "" {
				plan.targets = append(plan.targets, current.ID)
				plan.changeHosts = append(plan.changeHosts, cfg)
				plan.ChangeHosts = append(plan.ChangeHosts, cfg.Name)
				plan.details = append(plan.details, "~ Host "+cfg.Name+": "+changes)
			}
		}
	}
	for _, t := range a.store.GetTunnels() {
		if !inFile[t.Name] && a.mcpWritable(t.ID) {
			plan.targets = append(plan.targets, t.ID)
			plan.DeleteHosts = append(plan.DeleteHosts, t.Name)
			plan.details = append(plan.details, "- Host "+t.Name+" ("+tunnelAddress(t)+")")
		}
	}

	if plan.syncDesktops {
		if err := a.planDesktopSync(plan, sshconfig.ParseRemoteDesktops(lines), inFile); err != nil {
			return nil, err
		}
	}
	sort.Strings(plan.details)
	if !plan.syncDesktops {
		plan.details = append(plan.details, "Remote desktops stay as they are: the file has no remote desktops section.")
	}
	return plan, nil
}

func (a *App) planDesktopSync(plan *configSyncPlan, entries []sshconfig.RemoteDesktopEntry, hosts map[string]bool) error {
	inFile := map[string]bool{}
	for _, e := range entries {
		d, err := cleanRemoteDesktop(config.FromDesktopEntry(e))
		if err != nil {
			return fmt.Errorf("remote desktop %q: %w", e.Name, err)
		}
		if inFile[d.Name] {
			return fmt.Errorf("the config has two remote desktops named %q", d.Name)
		}
		if hosts[d.Name] {
			return fmt.Errorf("remote desktop %q: a host in the file has this name", d.Name)
		}
		inFile[d.Name] = true
		d.SourceFile = ""
		current, exists := a.store.GetRemoteDesktop(d.Name)
		switch {
		case !exists:
			if _, taken := a.store.GetTunnel(d.Name); taken {
				return fmt.Errorf("remote desktop %q: the name is not available", d.Name)
			}
			if why := a.limitedAddress(d.Address, a.effectiveMCPLevel(""), ""); why != "" {
				return &mcpDenied{"Remote desktop " + d.Name + ": " + why}
			}
			plan.addDesktops = append(plan.addDesktops, d)
			plan.AddDesktops = append(plan.AddDesktops, d.Name)
			plan.details = append(plan.details, "+ Remote desktop "+d.Name+" ("+d.Protocol+" "+remoteDesktopAddress(d)+")")
		case !a.mcpWritable(current.ID):
			if a.mcpVisible(current.ID) {
				plan.Unavailable = append(plan.Unavailable, d.Name)
			}
		default:
			d.SourceFile = current.SourceFile
			before := sshconfig.RenderRemoteDesktopLine(config.ToDesktopEntry(current))
			after := sshconfig.RenderRemoteDesktopLine(config.ToDesktopEntry(d))
			if before != after {
				if !strings.EqualFold(d.Address, current.Address) {
					if why := a.limitedAddress(d.Address, a.effectiveMCPLevel(current.ID), current.ID); why != "" {
						return &mcpDenied{"Remote desktop " + d.Name + ": " + why}
					}
				}
				plan.targets = append(plan.targets, current.ID)
				plan.changeDesktop = append(plan.changeDesktop, d)
				plan.ChangeDesktop = append(plan.ChangeDesktop, d.Name)
				plan.details = append(plan.details, "~ Remote desktop "+d.Name+": "+desktopChanges(current, d))
			}
		}
	}
	for _, d := range a.store.GetRemoteDesktops() {
		if !inFile[d.Name] && a.mcpWritable(d.ID) {
			plan.targets = append(plan.targets, d.ID)
			plan.DeleteDesktop = append(plan.DeleteDesktop, d.Name)
			plan.details = append(plan.details, "- Remote desktop "+d.Name+" ("+remoteDesktopAddress(d)+")")
		}
	}
	return nil
}

// applyConfigSync carries out a plan the user agreed to: deletions first, so
// a name freed in one place can be taken in another. It returns what failed.
func (a *App) applyConfigSync(plan *configSyncPlan) []string {
	var failed []string
	fail := func(what string, err error) {
		if err != nil {
			failed = append(failed, what+": "+err.Error())
		}
	}
	for _, name := range plan.DeleteHosts {
		a.closeConnectionTools(name)
		fail("delete host "+name, a.DeleteTunnel(name))
	}
	for _, name := range plan.DeleteDesktop {
		fail("delete remote desktop "+name, a.DeleteRemoteDesktop(name))
	}
	for _, cfg := range plan.changeHosts {
		fail("change host "+cfg.Name, a.UpdateTunnel(cfg))
	}
	for _, d := range plan.changeDesktop {
		fail("change remote desktop "+d.Name, a.UpdateRemoteDesktop(d.Name, d))
	}
	for _, cfg := range plan.addHosts {
		fail("add host "+cfg.Name, a.AddTunnel(cfg))
	}
	for _, d := range plan.addDesktops {
		fail("add remote desktop "+d.Name, a.AddRemoteDesktop(d))
	}
	return failed
}

// hostChanges names what differs between a saved tunnel and the file's
// entry, or returns "" when the file would write the same block.
func hostChanges(current, next config.TunnelConfig) string {
	if sshconfig.RenderHostBlock(tunnelToEntry(current)) == sshconfig.RenderHostBlock(tunnelToEntry(next)) {
		return ""
	}
	var parts []string
	if c := connectionChanges(current, next); c != "" {
		parts = append(parts, strings.ReplaceAll(c, "\n", "; "))
	}
	if renderForwards(current) != renderForwards(next) {
		parts = append(parts, fmt.Sprintf("forwards: %d → %d", len(current.PortForwards), len(next.PortForwards)))
	}
	if current.Description != next.Description {
		parts = append(parts, "description")
	}
	if current.Group != next.Group {
		parts = append(parts, fmt.Sprintf("group: %s → %s", orNone(current.Group), orNone(next.Group)))
	}
	if len(parts) == 0 {
		parts = append(parts, "other settings")
	}
	return strings.Join(parts, "; ")
}

// checkImportedHost runs on a host from an imported file the checks the
// app runs when a tunnel is saved, so a plan never fails half-way.
func checkImportedHost(cfg config.TunnelConfig) error {
	if err := config.ValidateDescription(cfg.Description); err != nil {
		return err
	}
	if err := validateRDPPort(cfg.RDPPort); err != nil {
		return err
	}
	if err := validatePortlessSuffix(cfg.PortlessSuffix); err != nil {
		return err
	}
	if err := validateForwardProtocols(cfg.PortForwards); err != nil {
		return err
	}
	for _, pf := range cfg.PortForwards {
		if pf.LocalPort < 0 || pf.LocalPort > 65535 {
			return fmt.Errorf("local port %d is out of range", pf.LocalPort)
		}
		if err := checkPort("remote port", pf.RemotePort); err != nil {
			return err
		}
	}
	return nil
}

// desktopChanges names what differs between a saved remote desktop and the
// file's entry.
func desktopChanges(current, next config.RemoteDesktop) string {
	var parts []string
	if remoteDesktopAddress(current) != remoteDesktopAddress(next) {
		parts = append(parts, remoteDesktopAddress(current)+" → "+remoteDesktopAddress(next))
	}
	if current.Protocol != next.Protocol {
		parts = append(parts, fmt.Sprintf("protocol: %s → %s (its assigned login is removed)", current.Protocol, next.Protocol))
	}
	if current.Group != next.Group {
		parts = append(parts, fmt.Sprintf("group: %s → %s", orNone(current.Group), orNone(next.Group)))
	}
	if current.Description != next.Description {
		parts = append(parts, "description")
	}
	if len(parts) == 0 {
		parts = append(parts, "other settings")
	}
	return strings.Join(parts, "; ")
}

func renderForwards(t config.TunnelConfig) string {
	only := config.TunnelConfig{Name: t.Name, PortForwards: t.PortForwards}
	return sshconfig.RenderHostBlock(tunnelToEntry(only))
}

func tunnelAddress(t config.TunnelConfig) string {
	addr := t.Host
	if t.User != "" {
		addr = t.User + "@" + addr
	}
	if t.Port != 0 && t.Port != 22 {
		addr = fmt.Sprintf("%s:%d", addr, t.Port)
	}
	return addr
}
