package config

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"ssh-tunnel-manager/internal/sshconfig"
)

// LogEntry holds a single log line for a tunnel connection.
type LogEntry struct {
	Timestamp time.Time `json:"timestamp"`
	Level     string    `json:"level"` // "info", "warn", "error"
	Message   string    `json:"message"`
}

// TunnelStatus represents the current state of a tunnel.
type TunnelStatus string

const (
	StatusDisconnected TunnelStatus = "disconnected"
	StatusConnecting   TunnelStatus = "connecting"
	StatusConnected    TunnelStatus = "connected"
	StatusReconnecting TunnelStatus = "reconnecting"
	StatusError        TunnelStatus = "error"
)

// PortForward defines a single local-to-remote port mapping.
//
// LocalPort is the bind port for the standard 127.0.0.1 listener and is also
// what plain `ssh` writes to disk respects. It is preserved across toggles of
// Portless so the user does not lose their setting when switching modes.
//
// When Portless is true, ExposePort (or RemotePort if ExposePort is 0) is the
// public port on a dynamically allocated 127.0.1.x loopback address. The
// runtime normally binds that port directly; macOS maps ports below 1024 to an
// unprivileged internal listener through PF. Domain is published under the
// .ssh-local TLD by the embedded DNS server.
//
// HostHeaderOn opts in to HTTP-aware mode for a portless forward: the request
// Host header is rewritten before being sent upstream. It is OFF by default —
// the rewrite caused unexpected breakage for plain TCP / non-HTTP services, so
// it only happens when the user explicitly enables it on a forward.
//
// When HostHeaderOn is set, HostHeader (if non-empty) is the literal value sent
// upstream. If HostHeader is empty and RemoteHost looks like an FQDN
// (e.g. "dev.mix-dev.com"), RemoteHost is used automatically so a service
// behind a host-routing reverse proxy (Traefik, nginx, Portainer) "just works".
//
// When HostHeaderOn is false (the default), the forward is raw TCP: the
// browser's Host header (e.g. db.ssh-local) passes through unchanged.
type PortForward struct {
	LocalPort    int    `json:"localPort"`
	RemoteHost   string `json:"remoteHost"`
	RemotePort   int    `json:"remotePort"`
	Description  string `json:"description"`
	Portless     bool   `json:"portless,omitempty"`
	Domain       string `json:"domain,omitempty"`
	ExposePort   int    `json:"exposePort,omitempty"`
	HostHeader   string `json:"hostHeader,omitempty"`
	HostHeaderOn bool   `json:"hostHeaderOn,omitempty"`
	// Protocol says what runs on the remote end, which decides the actions shown
	// next to the forward. Empty means it is inferred from RemotePort.
	Protocol string `json:"protocol,omitempty"`
	// SSHUser overrides the tunnel's user when connecting to an SSH forward.
	SSHUser string `json:"sshUser,omitempty"`
}

// Forward protocols. ForwardProtocolNone marks a forward whose port would
// otherwise be inferred as RDP, SSH or VNC.
const (
	ForwardProtocolRDP  = "rdp"
	ForwardProtocolSSH  = "ssh"
	ForwardProtocolVNC  = "vnc"
	ForwardProtocolNone = "none"
)

// EffectiveProtocol returns the forward's protocol: the explicit choice if there
// is one, otherwise the one inferred from the standard port numbers.
func (pf PortForward) EffectiveProtocol() string {
	if pf.Protocol != "" {
		return pf.Protocol
	}
	switch pf.RemotePort {
	case 3389:
		return ForwardProtocolRDP
	case 22:
		return ForwardProtocolSSH
	case 5900:
		return ForwardProtocolVNC
	}
	return ForwardProtocolNone
}

// TunnelConfig holds the persistent configuration for a single SSH tunnel.
type TunnelConfig struct {
	ID           string        `json:"id"`
	Name         string        `json:"name"`
	Host         string        `json:"host"`
	Port         int           `json:"port"`
	User         string        `json:"user"`
	KeyPath      string        `json:"keyPath"`
	PortForwards []PortForward `json:"portForwards"`
	ProxyCommand string        `json:"proxyCommand,omitempty"`
	ProxyJump    string        `json:"proxyJump,omitempty"`
	Color        string        `json:"color,omitempty"`
	Group        string        `json:"group"`
	AutoConnect  bool          `json:"autoConnect"`
	Pinned       bool          `json:"pinned"`
	RDPPort      int           `json:"rdpPort,omitempty"` // 0 means the standard RDP port
	// PortlessSuffix is the shared end of this tunnel's Portless domains, before
	// the TLD. Each forward's Domain already includes it.
	PortlessSuffix string `json:"portlessSuffix,omitempty"`
	// ResolveForwardsLocally resolves forward host names on this computer and
	// opens each forward to the address found, instead of letting the SSH
	// server resolve the name. A workaround for SSH servers that cannot, such
	// as macOS sshd, which crashes on a forward to a host name.
	ResolveForwardsLocally bool `json:"resolveForwardsLocally,omitempty"`
	// Description is free text about the host, up to MaxDescriptionLength
	// characters over several lines.
	Description     string `json:"description,omitempty"`
	SourceFile      string `json:"sourceFile,omitempty"`
	SourceFileLabel string `json:"sourceFileLabel,omitempty"`
}

// ConfigFileInfo describes an SSH config file that can be edited.
type ConfigFileInfo struct {
	Path  string `json:"path"`
	Label string `json:"label"`
}

// RemoteDesktopIDPrefix starts the ID of a remote desktop reached without SSH,
// and the key of everything stored for it: logins, certificate, settings.
const RemoteDesktopIDPrefix = "rd:"

// RemoteDesktop is an RDP or VNC server reached directly, with no SSH server in
// between. It lives in a comment-only section of an SSH config file.
type RemoteDesktop struct {
	// ID is RemoteDesktopIDPrefix followed by Name.
	ID              string `json:"id"`
	Name            string `json:"name"`
	Address         string `json:"address"`
	Port            int    `json:"port"`
	Protocol        string `json:"protocol"`
	Group           string `json:"group"`
	Color           string `json:"color,omitempty"`
	Pinned          bool   `json:"pinned"`
	Description     string `json:"description,omitempty"`
	SourceFile      string `json:"sourceFile,omitempty"`
	SourceFileLabel string `json:"sourceFileLabel,omitempty"`
}

// MaxDescriptionLength is the longest description of a tunnel or remote
// desktop, in characters.
const MaxDescriptionLength = 500

// ValidateDescription checks a description's length, counted in characters
// after line breaks are normalized.
func ValidateDescription(description string) error {
	normalized := sshconfig.NormalizeDescription(description)
	if n := utf8.RuneCountInString(normalized); n > MaxDescriptionLength {
		return fmt.Errorf("the description has %d characters, at most %d are allowed", n, MaxDescriptionLength)
	}
	if strings.ContainsFunc(normalized, func(r rune) bool { return (r < 0x20 && r != '\n' && r != '\t') || r == 0x7f }) {
		return fmt.Errorf("the description cannot contain control characters")
	}
	return nil
}

// RemoteDesktopID returns the ID of the remote desktop with the given name.
func RemoteDesktopID(name string) string {
	return RemoteDesktopIDPrefix + name
}
