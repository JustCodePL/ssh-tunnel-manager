package sshconfig

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// PortForwardEntry defines a single local-to-remote port mapping parsed from
// a LocalForward directive. Portless/Domain/ExposePort/HostHeader are picked
// up from "# stm:forward-..." comments placed on the lines immediately above
// the LocalForward.
type PortForwardEntry struct {
	LocalPort    int
	RemoteHost   string
	RemotePort   int
	Description  string
	Portless     bool
	Domain       string
	ExposePort   int
	HostHeader   string
	HostHeaderOn bool
	Protocol     string
	SSHUser      string
}

// HostEntry holds the parsed fields of a single Host block in an SSH config
// file, including app-specific stm metadata.
type HostEntry struct {
	Alias        string
	HostName     string
	Port         int
	User         string
	IdentityFile string
	PortForwards []PortForwardEntry
	ProxyCommand string
	ProxyJump    string
	Color        string
	Group        string
	AutoConnect  bool
	Pinned       bool
	RDPPort      int // non-default RDP port; 0 means the standard port
	// PortlessSuffix is the shared end of this host's Portless domains, before the TLD.
	PortlessSuffix string
	// ResolveForwardsLocally makes the app resolve forward host names itself
	// and open each forward to the address it found.
	ResolveForwardsLocally bool
	// Description is free text about the host, kept as "# stm:description="
	// lines, one per line of text.
	Description string
	SourceFile  string // absolute path to the file this entry was parsed from
}

// hostMeta holds the host-level stm comments read before a Host line.
type hostMeta struct {
	group                  string
	color                  string
	autoConnect            bool
	pinned                 bool
	rdpPort                int
	portlessSuffix         string
	resolveForwardsLocally bool
	description            []string
}

// ParseFile reads an SSH config file and returns host entries for all
// non-wildcard, non-Match Host entries. Wildcard hosts (containing * or ?)
// and Match blocks are skipped. Returns nil, nil for a missing file.
// Include directives are expanded: globs are resolved and included files
// are parsed recursively. Each returned HostEntry has SourceFile set to
// the absolute path of the file it was parsed from.
func ParseFile(path string) ([]HostEntry, error) {
	return parseFileWithVisited(path, nil)
}

func parseFileWithVisited(path string, visited map[string]bool) ([]HostEntry, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolving path %s: %w", path, err)
	}

	if visited == nil {
		visited = make(map[string]bool)
	}
	if visited[absPath] {
		return nil, nil // avoid circular includes
	}
	visited[absPath] = true

	f, err := os.Open(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("opening ssh config %s: %w", absPath, err)
	}
	defer f.Close()

	// First pass: collect Include directives and their line positions
	var lines []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scanning ssh config %s: %w", absPath, err)
	}

	var allEntries []HostEntry
	var chunk []string
	baseDir := filepath.Dir(absPath)

	flushChunk := func() error {
		if len(chunk) == 0 {
			return nil
		}
		s := bufio.NewScanner(strings.NewReader(strings.Join(chunk, "\n")))
		entries, err := Parse(s)
		if err != nil {
			return err
		}
		for i := range entries {
			entries[i].SourceFile = absPath
		}
		allEntries = append(allEntries, entries...)
		chunk = nil
		return nil
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if isIncludeDirective(trimmed) {
			// Flush any accumulated lines before the Include
			if err := flushChunk(); err != nil {
				return nil, err
			}
			pattern := extractIncludePattern(trimmed, baseDir)
			matches, err := filepath.Glob(pattern)
			if err != nil {
				return nil, fmt.Errorf("expanding Include glob %q: %w", pattern, err)
			}
			for _, m := range matches {
				included, err := parseFileWithVisited(m, visited)
				if err != nil {
					return nil, fmt.Errorf("parsing included file %s: %w", m, err)
				}
				allEntries = append(allEntries, included...)
			}
		} else {
			chunk = append(chunk, line)
		}
	}

	if err := flushChunk(); err != nil {
		return nil, err
	}

	return allEntries, nil
}

// Parse reads SSH config lines from a scanner and returns host entries.
func Parse(scanner *bufio.Scanner) ([]HostEntry, error) {
	var entries []HostEntry
	var current *HostEntry
	// meta collects the host-level stm comments written above a Host line.
	var meta hostMeta
	var pendingFwdPortless bool
	var pendingFwdDomain string
	var pendingFwdExposePort int
	var pendingFwdHostHeader string
	var pendingFwdHostHeaderOn bool
	var pendingFwdProtocol string
	var pendingFwdSSHUser string
	inMatch := false
	inSection := false

	resetPendingForward := func() {
		pendingFwdPortless = false
		pendingFwdDomain = ""
		pendingFwdExposePort = 0
		pendingFwdHostHeader = ""
		pendingFwdHostHeaderOn = false
		pendingFwdProtocol = ""
		pendingFwdSSHUser = ""
	}

	for scanner.Scan() {
		line := scanner.Text()
		trimmed := strings.TrimSpace(line)

		// The remote desktops section ends any Host block before it, and its
		// lines never belong to a host.
		if isSectionBegin(trimmed) {
			if current != nil {
				entries = appendIfValid(entries, current)
				current = nil
			}
			inSection = true
			inMatch = false
			meta = hostMeta{}
			resetPendingForward()
			continue
		}
		if inSection {
			if isSectionEnd(trimmed) {
				inSection = false
				continue
			}
			if inSectionLine(trimmed) {
				continue
			}
			// The end marker is missing: the section ends here.
			inSection = false
		}

		// Collect stm metadata comments
		if strings.HasPrefix(trimmed, "# stm:") {
			key, val := parseMetaComment(trimmed)
			switch key {
			case "group":
				meta.group = val
			case "color":
				meta.color = val
			case "autoconnect":
				meta.autoConnect = val == "true"
			case "pinned":
				meta.pinned = val == "true"
			case "portless-suffix":
				meta.portlessSuffix = val
			case "rdp-port":
				meta.rdpPort = 0
				if n, err := strconv.Atoi(val); err == nil && n >= 1 && n <= 65535 {
					meta.rdpPort = n
				}
			case "resolve-forwards-locally":
				meta.resolveForwardsLocally = val == "true"
			case "description":
				meta.description = append(meta.description, descriptionLineValue(trimmed))
			case "forward-portless":
				pendingFwdPortless = val == "true"
			case "forward-domain":
				pendingFwdDomain = val
			case "forward-expose-port", "forward-local-port":
				// forward-local-port is the legacy key from an earlier
				// iteration of this feature; accepted for backward compat.
				if n, err := strconv.Atoi(val); err == nil {
					pendingFwdExposePort = n
				}
			case "forward-host-header":
				pendingFwdHostHeader = val
				// Migration: an explicit header value written by an older
				// version (before the rewrite became opt-in) implies the user
				// wanted the rewrite on. Keep it working without a re-toggle.
				pendingFwdHostHeaderOn = true
			case "forward-host-header-on":
				pendingFwdHostHeaderOn = val == "true"
			case "forward-protocol":
				pendingFwdProtocol = ""
				if val == "rdp" || val == "ssh" || val == "vnc" || val == "none" {
					pendingFwdProtocol = val
				}
			case "forward-ssh-user":
				pendingFwdSSHUser = val
			}
			continue
		}

		// Match block — skip until next Host or Match
		if isMatchDirective(trimmed) {
			if current != nil {
				entries = appendIfValid(entries, current)
				current = nil
			}
			inMatch = true
			meta = hostMeta{}
			continue
		}

		// Host directive
		if isHostDirective(trimmed) {
			if current != nil {
				entries = appendIfValid(entries, current)
			}
			inMatch = false
			alias := extractHostAlias(trimmed)

			if isWildcard(alias) {
				current = nil
				meta = hostMeta{}
				resetPendingForward()
				continue
			}

			current = &HostEntry{
				Alias:                  alias,
				Port:                   22,
				Color:                  meta.color,
				Group:                  meta.group,
				AutoConnect:            meta.autoConnect,
				Pinned:                 meta.pinned,
				RDPPort:                meta.rdpPort,
				PortlessSuffix:         meta.portlessSuffix,
				ResolveForwardsLocally: meta.resolveForwardsLocally,
				Description:            joinDescription(meta.description),
			}
			meta = hostMeta{}
			resetPendingForward()
			continue
		}

		if inMatch || current == nil {
			// Reset pending metadata if we see a non-comment, non-Host line
			// while not in a Host block
			if current == nil && !strings.HasPrefix(trimmed, "#") && trimmed != "" {
				meta = hostMeta{}
			}
			continue
		}

		// Parse directives within a Host block
		key, val := parseDirective(trimmed)
		if key == "" {
			continue
		}

		lowered := strings.ToLower(key)
		// Any directive other than LocalForward consumes/drops the pending
		// per-forward metadata so it doesn't bleed into an unrelated forward.
		if lowered != "localforward" {
			resetPendingForward()
		}
		switch lowered {
		case "hostname":
			current.HostName = val
		case "port":
			if p, err := strconv.Atoi(val); err == nil {
				current.Port = p
			}
		case "user":
			current.User = val
		case "identityfile":
			current.IdentityFile = expandTilde(unquoteDirectiveValue(val))
		case "localforward":
			if pf, err := parseLocalForward(val); err == nil {
				pf.Portless = pendingFwdPortless
				pf.Domain = pendingFwdDomain
				pf.ExposePort = pendingFwdExposePort
				pf.HostHeader = pendingFwdHostHeader
				pf.HostHeaderOn = pendingFwdHostHeaderOn
				pf.Protocol = pendingFwdProtocol
				pf.SSHUser = pendingFwdSSHUser
				current.PortForwards = append(current.PortForwards, pf)
			}
			resetPendingForward()
		case "proxycommand":
			current.ProxyCommand = val
		case "proxyjump":
			current.ProxyJump = val
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scanning ssh config: %w", err)
	}

	if current != nil {
		entries = appendIfValid(entries, current)
	}

	// If HostName is absent, default to the alias
	for i := range entries {
		if entries[i].HostName == "" {
			entries[i].HostName = entries[i].Alias
		}
	}

	return entries, nil
}

// RenderHostBlock produces SSH config text for a single HostEntry,
// including stm metadata comments. The block is ready to append to a file.
func RenderHostBlock(e HostEntry) string {
	var b strings.Builder

	if e.Group != "" {
		fmt.Fprintf(&b, "# stm:group=%s\n", e.Group)
	}
	if e.Color != "" {
		fmt.Fprintf(&b, "# stm:color=%s\n", e.Color)
	}
	if e.AutoConnect {
		b.WriteString("# stm:autoconnect=true\n")
	}
	if e.Pinned {
		b.WriteString("# stm:pinned=true\n")
	}
	if e.RDPPort > 0 {
		fmt.Fprintf(&b, "# stm:rdp-port=%d\n", e.RDPPort)
	}
	if e.PortlessSuffix != "" {
		fmt.Fprintf(&b, "# stm:portless-suffix=%s\n", e.PortlessSuffix)
	}
	if e.ResolveForwardsLocally {
		b.WriteString("# stm:resolve-forwards-locally=true\n")
	}
	for _, line := range DescriptionLines(e.Description) {
		fmt.Fprintf(&b, "%s%s\n", descriptionPrefix, line)
	}

	fmt.Fprintf(&b, "Host %s\n", e.Alias)

	if e.HostName != "" && e.HostName != e.Alias {
		fmt.Fprintf(&b, "    HostName %s\n", e.HostName)
	}
	if e.User != "" {
		fmt.Fprintf(&b, "    User %s\n", e.User)
	}
	if e.Port != 0 && e.Port != 22 {
		fmt.Fprintf(&b, "    Port %d\n", e.Port)
	}
	if e.IdentityFile != "" {
		fmt.Fprintf(&b, "    IdentityFile %s\n", quoteDirectiveValue(collapseTilde(e.IdentityFile)))
	}
	if e.ProxyCommand != "" {
		fmt.Fprintf(&b, "    ProxyCommand %s\n", e.ProxyCommand)
	}
	if e.ProxyJump != "" {
		fmt.Fprintf(&b, "    ProxyJump %s\n", e.ProxyJump)
	}
	for _, pf := range e.PortForwards {
		if pf.Portless {
			b.WriteString("    # stm:forward-portless=true\n")
		}
		if pf.Domain != "" {
			fmt.Fprintf(&b, "    # stm:forward-domain=%s\n", pf.Domain)
		}
		if pf.ExposePort > 0 {
			fmt.Fprintf(&b, "    # stm:forward-expose-port=%d\n", pf.ExposePort)
		}
		// The rewrite is opt-in; persist header config only when enabled so a
		// disabled forward stays raw TCP and the explicit-header migration rule
		// can't silently re-enable it on the next read.
		if pf.HostHeaderOn {
			b.WriteString("    # stm:forward-host-header-on=true\n")
			if pf.HostHeader != "" {
				fmt.Fprintf(&b, "    # stm:forward-host-header=%s\n", pf.HostHeader)
			}
		}
		if pf.Protocol != "" {
			fmt.Fprintf(&b, "    # stm:forward-protocol=%s\n", pf.Protocol)
		}
		if pf.SSHUser != "" {
			fmt.Fprintf(&b, "    # stm:forward-ssh-user=%s\n", pf.SSHUser)
		}
		// LocalForward needs a numeric port — use LocalPort if set, otherwise
		// fall back to RemotePort so the line stays valid for plain `ssh`
		// users invoking this host from a terminal.
		writtenLocalPort := pf.LocalPort
		if writtenLocalPort <= 0 {
			writtenLocalPort = pf.RemotePort
		}
		if pf.Description != "" {
			fmt.Fprintf(&b, "    LocalForward %d %s:%d # %s\n", writtenLocalPort, pf.RemoteHost, pf.RemotePort, pf.Description)
		} else {
			fmt.Fprintf(&b, "    LocalForward %d %s:%d\n", writtenLocalPort, pf.RemoteHost, pf.RemotePort)
		}
	}

	return b.String()
}

// descriptionPrefix starts each line of a host's description.
const descriptionPrefix = "# stm:description="

// descriptionLineValue returns the text of one description line. Unlike other
// metadata it keeps the spaces inside the text; only the line's end is trimmed.
func descriptionLineValue(trimmed string) string {
	return strings.TrimRight(strings.TrimPrefix(trimmed, descriptionPrefix), " \t")
}

// joinDescription turns the description lines of a host back into its text.
func joinDescription(lines []string) string {
	return strings.Trim(strings.Join(lines, "\n"), "\n")
}

// DescriptionLines splits a description into the lines it is written as. Line
// breaks of any platform end a line; trailing spaces and empty lines at both
// ends are dropped, so the text reads back exactly as it was written.
func DescriptionLines(description string) []string {
	description = strings.ReplaceAll(description, "\r\n", "\n")
	description = strings.ReplaceAll(description, "\r", "\n")
	lines := strings.Split(description, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " \t")
	}
	for len(lines) > 0 && lines[0] == "" {
		lines = lines[1:]
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// NormalizeDescription returns a description as it reads back from the file.
func NormalizeDescription(description string) string {
	return strings.Join(DescriptionLines(description), "\n")
}

func appendIfValid(entries []HostEntry, e *HostEntry) []HostEntry {
	if e != nil && e.Alias != "" {
		return append(entries, *e)
	}
	return entries
}

func parseMetaComment(line string) (key, val string) {
	// "# stm:key=value"
	after := strings.TrimPrefix(line, "# stm:")
	parts := strings.SplitN(after, "=", 2)
	if len(parts) != 2 {
		return "", ""
	}
	return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
}

func isHostDirective(line string) bool {
	lower := strings.ToLower(line)
	return strings.HasPrefix(lower, "host ") || strings.HasPrefix(lower, "host\t")
}

func isMatchDirective(line string) bool {
	lower := strings.ToLower(line)
	return strings.HasPrefix(lower, "match ") || strings.HasPrefix(lower, "match\t")
}

func extractHostAlias(line string) string {
	// "Host alias" or "Host  alias"
	fields := strings.Fields(line)
	if len(fields) >= 2 {
		return fields[1]
	}
	return ""
}

func isWildcard(alias string) bool {
	return strings.ContainsAny(alias, "*?")
}

func parseDirective(line string) (key, val string) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return "", ""
	}

	// Handle "Key=Value" syntax
	if idx := strings.Index(trimmed, "="); idx > 0 {
		k := strings.TrimSpace(trimmed[:idx])
		v := strings.TrimSpace(trimmed[idx+1:])
		if !strings.ContainsAny(k, " \t") {
			return k, v
		}
	}

	// Handle "Key Value" syntax
	fields := strings.SplitN(trimmed, " ", 2)
	if len(fields) == 1 {
		fields = strings.SplitN(trimmed, "\t", 2)
	}
	if len(fields) != 2 {
		return "", ""
	}
	return strings.TrimSpace(fields[0]), strings.TrimSpace(fields[1])
}

// parseLocalForward parses "localPort remoteHost:remotePort" with an optional
// inline comment used as description: "localPort remoteHost:remotePort # desc".
func parseLocalForward(val string) (PortForwardEntry, error) {
	// Extract inline comment as description
	var description string
	if idx := strings.Index(val, "#"); idx >= 0 {
		description = strings.TrimSpace(val[idx+1:])
		val = strings.TrimSpace(val[:idx])
	}

	fields := strings.Fields(val)
	if len(fields) < 2 {
		return PortForwardEntry{}, fmt.Errorf("invalid LocalForward: %q", val)
	}

	localPort, err := strconv.Atoi(fields[0])
	if err != nil {
		return PortForwardEntry{}, fmt.Errorf("invalid local port in LocalForward %q: %w", val, err)
	}

	remote := fields[1]
	lastColon := strings.LastIndex(remote, ":")
	if lastColon < 0 {
		return PortForwardEntry{}, fmt.Errorf("invalid remote in LocalForward %q: missing colon", val)
	}

	remoteHost := remote[:lastColon]
	remotePort, err := strconv.Atoi(remote[lastColon+1:])
	if err != nil {
		return PortForwardEntry{}, fmt.Errorf("invalid remote port in LocalForward %q: %w", val, err)
	}

	return PortForwardEntry{
		LocalPort:   localPort,
		RemoteHost:  remoteHost,
		RemotePort:  remotePort,
		Description: description,
	}, nil
}

func expandTilde(path string) string {
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return path
		}
		return filepath.Join(home, path[2:])
	}
	return path
}

func collapseTilde(path string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	if strings.HasPrefix(path, home+"/") {
		return "~/" + path[len(home)+1:]
	}
	return path
}

func isIncludeDirective(line string) bool {
	lower := strings.ToLower(line)
	return strings.HasPrefix(lower, "include ") || strings.HasPrefix(lower, "include\t")
}

func extractIncludePattern(line, baseDir string) string {
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return ""
	}
	pattern := fields[1]
	pattern = expandTilde(pattern)
	if !filepath.IsAbs(pattern) {
		pattern = filepath.Join(baseDir, pattern)
	}
	return pattern
}

// CollapseTildePath collapses an absolute path to use ~/ prefix if it's
// under the user's home directory. Exported for use by the frontend.
func CollapseTildePath(path string) string {
	return collapseTilde(path)
}

// IncludedConfigFiles returns the main config path followed by the files
// referenced by any Include directives found while scanning the given file.
func IncludedConfigFiles(path string) ([]string, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolving path %s: %w", path, err)
	}

	seen := make(map[string]bool)
	files := []string{}

	var collect func(string) error
	collect = func(p string) error {
		abs, err := filepath.Abs(p)
		if err != nil {
			return fmt.Errorf("resolving path %s: %w", p, err)
		}
		if seen[abs] {
			return nil
		}
		seen[abs] = true
		files = append(files, abs)

		f, err := os.Open(abs)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return fmt.Errorf("opening ssh config %s: %w", abs, err)
		}
		defer f.Close()

		scanner := bufio.NewScanner(f)
		baseDir := filepath.Dir(abs)
		for scanner.Scan() {
			trimmed := strings.TrimSpace(scanner.Text())
			if isIncludeDirective(trimmed) {
				pattern := extractIncludePattern(trimmed, baseDir)
				if pattern == "" {
					continue
				}
				matches, err := filepath.Glob(pattern)
				if err != nil {
					return fmt.Errorf("expanding Include glob %q: %w", pattern, err)
				}
				for _, match := range matches {
					if err := collect(match); err != nil {
						return err
					}
				}
			}
		}
		if err := scanner.Err(); err != nil {
			return fmt.Errorf("scanning ssh config %s: %w", abs, err)
		}
		return nil
	}

	if err := collect(absPath); err != nil {
		return nil, err
	}
	return files, nil
}

// quoteDirectiveValue puts a value with spaces in double quotes, as OpenSSH reads it.
func quoteDirectiveValue(v string) string {
	if strings.ContainsAny(v, " \t") {
		return `"` + v + `"`
	}
	return v
}

// unquoteDirectiveValue removes the double quotes around a whole value.
func unquoteDirectiveValue(v string) string {
	if len(v) >= 2 && strings.HasPrefix(v, `"`) && strings.HasSuffix(v, `"`) {
		return v[1 : len(v)-1]
	}
	return v
}
