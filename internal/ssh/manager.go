package ssh

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"ssh-tunnel-manager/internal/config"
	"ssh-tunnel-manager/internal/dns"
)

const (
	initialBackoff = 1 * time.Second
	maxBackoff     = 60 * time.Second
	backoffFactor  = 2.0
	// maxConnectAttempts is how many consecutive failed connection attempts a
	// tunnel gets before it stops retrying and stays in the error state until
	// the user connects it again.
	maxConnectAttempts = 3
	// disconnectTimeout caps how long DisconnectAndWait blocks waiting for the
	// tunnel's goroutine to fully exit. Tunnel.Connect already has its own
	// shorter shutdown timeout; this is a belt-and-suspenders bound so the
	// UpdateTunnel flow (which the UI awaits) cannot wedge.
	disconnectTimeout = 10 * time.Second
)

// StatusEvent is emitted when a tunnel's status changes.
type StatusEvent struct {
	TunnelID string              `json:"tunnelId"`
	Status   config.TunnelStatus `json:"status"`
	Error    string              `json:"error,omitempty"`
	// HeldByTools is true while only open tools keep the connection: a tool
	// opened it, and the user has not turned the tunnel on. The app layer sets it.
	HeldByTools bool `json:"heldByTools,omitempty"`
	// HeldByAgent is true while an agent connected over MCP keeps the
	// connection: it closes when the agent's session ends.
	HeldByAgent bool `json:"heldByAgent,omitempty"`
}

// EventEmitter is called whenever a tunnel status changes.
// The App layer wires this to Wails runtime.EventsEmit.
type EventEmitter func(event StatusEvent)

// PortlessBindError describes a portless forward that failed to bind its local
// listener. NeedsCapability flags the Linux privileged-port case, where
// SetcapCommand holds the exact command to grant CAP_NET_BIND_SERVICE.
type PortlessBindError struct {
	TunnelID        string `json:"tunnelId"`
	Domain          string `json:"domain"`
	Port            int    `json:"port"`
	Message         string `json:"message"`
	NeedsCapability bool   `json:"needsCapability"`
	SetcapCommand   string `json:"setcapCommand,omitempty"`
}

// BindErrorEmitter is called when a portless forward can't bind its listener.
type BindErrorEmitter func(err PortlessBindError)

// PortForwardError describes a local forward that the SSH server refused to
// open. The SSH transport itself can remain connected in this situation, so
// this is surfaced separately from StatusEvent.
type PortForwardError struct {
	TunnelID      string `json:"tunnelId"`
	LocalAddress  string `json:"localAddress"`
	RemoteAddress string `json:"remoteAddress"`
	Message       string `json:"message"`
}

// ForwardErrorEmitter is called when the SSH server blocks a port-forward
// channel after the tunnel itself has connected successfully.
type ForwardErrorEmitter func(err PortForwardError)

// Manager tracks running tunnels, one goroutine per tunnel.
type Manager struct {
	mu             sync.Mutex
	tunnels        map[string]*runningTunnel
	emitter        EventEmitter
	getPassphrase  PassphraseFunc
	getLogin       LoginFunc
	checkHostKey   HostKeyFunc
	dialAgent      AgentDialer // nil offers no agent keys
	logEmitter     func(tunnelID, level, msg string)
	bindErrEmit    BindErrorEmitter
	forwardErrEmit ForwardErrorEmitter
	dnsRegistry    dns.ForwardRegistry
}

// WithBindErrorEmitter sets a callback that receives portless bind failures.
func (m *Manager) WithBindErrorEmitter(fn BindErrorEmitter) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.bindErrEmit = fn
}

// WithForwardErrorEmitter sets a callback for server-side port-forward
// policy failures such as AllowTcpForwarding=no.
func (m *Manager) WithForwardErrorEmitter(fn ForwardErrorEmitter) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.forwardErrEmit = fn
}

// WithLogEmitter sets a callback that receives per-tunnel log entries.
func (m *Manager) WithLogEmitter(fn func(tunnelID, level, msg string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.logEmitter = fn
}

// WithDNSRegistry wires the portless DNS registry into every subsequent
// Tunnel. Forwards that aren't portless ignore it.
func (m *Manager) WithDNSRegistry(reg dns.ForwardRegistry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dnsRegistry = reg
}

// WithHostKeyCheck sets how the manager decides whether to trust a server.
func (m *Manager) WithHostKeyCheck(check HostKeyFunc) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.checkHostKey = check
}

// WithLoginProvider sets where the manager finds a tunnel's password login.
func (m *Manager) WithLoginProvider(getLogin LoginFunc) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.getLogin = getLogin
}

// WithAgentDialer sets how the manager reaches the SSH agent whose keys are
// offered. nil offers none; tests use it to keep the user's agent out.
func (m *Manager) WithAgentDialer(dial AgentDialer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dialAgent = dial
}

// isAuthError returns true if the error looks like an SSH authentication failure.
func isAuthError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unable to authenticate") ||
		// After a rejected password, x/crypto/ssh reports a server that also refuses
		// keyboard-interactive outright with this instead of an authentication error.
		strings.Contains(msg, "unexpected message type 51") ||
		strings.Contains(msg, "no supported methods remain") ||
		strings.Contains(msg, "permission denied") ||
		strings.Contains(msg, "no authentication methods available") ||
		strings.Contains(msg, "authentication failed")
}

// isDNSError returns true if the error is a DNS resolution failure.
// There is no point retrying these — the hostname doesn't exist or is unreachable.
func isDNSError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such host") ||
		strings.Contains(msg, "name or service not known") ||
		strings.Contains(msg, "nodename nor servname provided") ||
		strings.Contains(msg, "name resolution failure") ||
		strings.Contains(msg, "dns") && strings.Contains(msg, "lookup")
}

type runningTunnel struct {
	cancel context.CancelFunc
	done   chan struct{} // closed when runWithReconnect returns
	status config.TunnelStatus
	errMsg string
	tun    *Tunnel // current Tunnel for the active attempt; used by RunCommand
}

// NewManager creates a Manager with the given event callback.
func NewManager(emitter EventEmitter, getPassphrase PassphraseFunc) *Manager {
	return &Manager{
		tunnels:       make(map[string]*runningTunnel),
		emitter:       emitter,
		getPassphrase: getPassphrase,
		dialAgent:     dialSystemAgent,
	}
}

// Connect starts a tunnel in a new goroutine. Returns immediately.
// A failed connection is retried with exponential backoff, up to
// maxConnectAttempts consecutive attempts, after which the tunnel stays in the
// error state until Connect is called again.
func (m *Manager) Connect(cfg config.TunnelConfig) error {
	m.mu.Lock()
	if rt, exists := m.tunnels[cfg.ID]; exists && rt.status == config.StatusConnected {
		m.mu.Unlock()
		return fmt.Errorf("tunnel %q is already connected", cfg.Name)
	}
	if rt, exists := m.tunnels[cfg.ID]; exists && (rt.status == config.StatusConnecting || rt.status == config.StatusReconnecting) {
		// A second loop would orphan the first, with its listeners.
		m.mu.Unlock()
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	rt := &runningTunnel{cancel: cancel, status: config.StatusConnecting, done: make(chan struct{})}
	m.tunnels[cfg.ID] = rt
	m.mu.Unlock()

	m.emit(StatusEvent{TunnelID: cfg.ID, Status: config.StatusConnecting})

	go func() {
		defer close(rt.done)
		m.runWithReconnect(ctx, cancel, cfg, rt)
	}()

	return nil
}

// DisconnectAndWait disconnects the tunnel and blocks until its goroutine has
// fully exited so listeners, loopback IPs, and DNS registrations are released
// before the caller proceeds (e.g. immediately reconnecting with new config).
func (m *Manager) DisconnectAndWait(tunnelID string) error {
	m.mu.Lock()
	rt, exists := m.tunnels[tunnelID]
	if !exists {
		m.mu.Unlock()
		return fmt.Errorf("tunnel %q not found in manager", tunnelID)
	}
	rt.cancel()
	rt.status = config.StatusDisconnected
	rt.errMsg = ""
	done := rt.done
	m.mu.Unlock()

	m.emit(StatusEvent{TunnelID: tunnelID, Status: config.StatusDisconnected})
	if done != nil {
		select {
		case <-done:
		case <-time.After(disconnectTimeout):
			slog.Warn("DisconnectAndWait timed out; returning anyway",
				"tunnel", tunnelID, "timeout", disconnectTimeout)
		}
	}
	return nil
}

func (m *Manager) runWithReconnect(ctx context.Context, cancel context.CancelFunc, cfg config.TunnelConfig, rt *runningTunnel) {
	backoff := initialBackoff
	firstAttempt := true
	attempt := 0

	for {
		if ctx.Err() != nil {
			return
		}

		if !firstAttempt {
			m.mu.Lock()
			rt.status = config.StatusReconnecting
			m.mu.Unlock()
			reconnMsg := fmt.Sprintf("Retrying in %s (attempt %d of %d)", backoff.Truncate(time.Second), attempt+1, maxConnectAttempts)
			m.emitLog(cfg.ID, "warn", reconnMsg)
			m.emit(StatusEvent{
				TunnelID: cfg.ID,
				Status:   config.StatusReconnecting,
				Error:    reconnMsg,
			})

			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}

			if ctx.Err() != nil {
				return
			}

			m.mu.Lock()
			rt.status = config.StatusConnecting
			m.mu.Unlock()
			m.emit(StatusEvent{TunnelID: cfg.ID, Status: config.StatusConnecting})
		}
		firstAttempt = false
		attempt++

		tunnelID := cfg.ID
		m.mu.Lock()
		logEmitter := m.logEmitter
		bindErrEmit := m.bindErrEmit
		forwardErrEmit := m.forwardErrEmit
		dnsRegistry := m.dnsRegistry
		getLogin := m.getLogin
		checkHostKey := m.checkHostKey
		dialAgent := m.dialAgent
		m.mu.Unlock()

		tun := &Tunnel{
			Config:         cfg,
			GetPassphrase:  m.getPassphrase,
			GetLogin:       getLogin,
			CheckHostKey:   checkHostKey,
			DialAgent:      dialAgent,
			DNSRegistry:    dnsRegistry,
			OnBindError:    bindErrEmit,
			OnForwardError: forwardErrEmit,
			OnConnected: func() {
				m.mu.Lock()
				rt.status = config.StatusConnected
				rt.errMsg = ""
				m.mu.Unlock()
				m.emit(StatusEvent{TunnelID: cfg.ID, Status: config.StatusConnected})
				backoff = initialBackoff // reset backoff on successful connection
				attempt = 0
			},
		}
		if logEmitter != nil {
			tun.LogFunc = func(level, msg string) {
				logEmitter(tunnelID, level, msg)
			}
		}
		m.mu.Lock()
		rt.tun = tun
		m.mu.Unlock()
		err := tun.Connect(ctx)

		if ctx.Err() != nil {
			// Intentional disconnect. Disconnect has already reported it, and a
			// newer connection may have replaced this one: a second event would
			// arrive after the app acted on the first, or overwrite the newer
			// connection's status.
			m.mu.Lock()
			reported := rt.status == config.StatusDisconnected || m.tunnels[cfg.ID] != rt
			rt.status = config.StatusDisconnected
			rt.errMsg = ""
			m.mu.Unlock()
			if !reported {
				m.emit(StatusEvent{TunnelID: cfg.ID, Status: config.StatusDisconnected})
			}
			return
		}

		if err != nil {
			errMsg := err.Error()
			slog.Error("tunnel connection failed", "tunnel", cfg.Name, "error", err, "backoff", backoff)

			// Don't retry on authentication errors
			if isAuthError(err) {
				authMsg := "Authentication failed — check your SSH key or saved login. Not retrying."
				m.emitLog(cfg.ID, "error", authMsg)
				m.mu.Lock()
				rt.status = config.StatusError
				rt.errMsg = authMsg
				m.mu.Unlock()
				m.emit(StatusEvent{TunnelID: cfg.ID, Status: config.StatusError, Error: authMsg})
				cancel()
				return
			}

			if isHostKeyRefusal(err) {
				m.emitLog(cfg.ID, "error", errMsg)
				m.mu.Lock()
				rt.status = config.StatusError
				rt.errMsg = errMsg
				m.mu.Unlock()
				m.emit(StatusEvent{TunnelID: cfg.ID, Status: config.StatusError, Error: errMsg})
				cancel()
				return
			}

			// Don't retry on DNS resolution failures — the host doesn't exist.
			if isDNSError(err) {
				dnsMsg := fmt.Sprintf("Connection failed: %s — check hostname. Not retrying.", errMsg)
				m.emitLog(cfg.ID, "error", dnsMsg)
				m.mu.Lock()
				rt.status = config.StatusError
				rt.errMsg = dnsMsg
				m.mu.Unlock()
				m.emit(StatusEvent{TunnelID: cfg.ID, Status: config.StatusError, Error: dnsMsg})
				cancel()
				return
			}

			m.emitLog(cfg.ID, "error", fmt.Sprintf("Connection failed: %s", errMsg))

			// Out of attempts: stop until the user connects again.
			if attempt >= maxConnectAttempts {
				failedMsg := fmt.Sprintf("Connection failed after %d attempts: %s", attempt, errMsg)
				m.emitLog(cfg.ID, "error", "Giving up. Not retrying.")
				m.mu.Lock()
				rt.status = config.StatusError
				rt.errMsg = failedMsg
				m.mu.Unlock()
				m.emit(StatusEvent{TunnelID: cfg.ID, Status: config.StatusError, Error: failedMsg})
				cancel()
				return
			}

			// Increase backoff for next attempt
			backoff = time.Duration(math.Min(
				float64(backoff)*backoffFactor,
				float64(maxBackoff),
			))
			continue // retry
		}

		// Connection ended without error (e.g. server closed) — also reconnect
		slog.Info("tunnel connection ended, will reconnect", "tunnel", cfg.Name)
		backoff = initialBackoff
	}
}

// Disconnect stops a running tunnel. Cancels the context so the reconnect
// loop exits.
func (m *Manager) Disconnect(tunnelID string) error {
	m.mu.Lock()
	rt, exists := m.tunnels[tunnelID]
	if !exists {
		m.mu.Unlock()
		return fmt.Errorf("tunnel %q not found in manager", tunnelID)
	}
	rt.cancel()
	rt.status = config.StatusDisconnected
	rt.errMsg = ""
	m.mu.Unlock()

	m.emit(StatusEvent{TunnelID: tunnelID, Status: config.StatusDisconnected})
	return nil
}

// DisconnectAll stops all running tunnels.
func (m *Manager) DisconnectAll() {
	m.mu.Lock()
	for _, rt := range m.tunnels {
		rt.cancel()
		rt.status = config.StatusDisconnected
		rt.errMsg = ""
	}
	m.mu.Unlock()
}

// GetStatuses returns the current status of all tracked tunnels.
func (m *Manager) GetStatuses() map[string]StatusEvent {
	m.mu.Lock()
	defer m.mu.Unlock()

	out := make(map[string]StatusEvent, len(m.tunnels))
	for id, rt := range m.tunnels {
		out[id] = StatusEvent{
			TunnelID: id,
			Status:   rt.status,
			Error:    rt.errMsg,
		}
	}
	return out
}

// RunCommand runs a command on the live SSH client of a connected tunnel and
// returns its combined output. It errors if the tunnel is unknown or not
// currently connected.
func (m *Manager) RunCommand(ctx context.Context, tunnelID, cmd string) (string, error) {
	tun, err := m.connectedTunnel(tunnelID)
	if err != nil {
		return "", err
	}
	return tun.RunCommand(ctx, cmd)
}

// NewSession opens a session on the live SSH client of a connected tunnel.
func (m *Manager) NewSession(ctx context.Context, tunnelID string) (*ssh.Session, error) {
	tun, err := m.connectedTunnel(tunnelID)
	if err != nil {
		return nil, err
	}
	return tun.NewSession(ctx)
}

// NewSFTP opens an SFTP client over a connected tunnel's own connection.
func (m *Manager) NewSFTP(tunnelID string) (*sftp.Client, error) {
	tun, err := m.connectedTunnel(tunnelID)
	if err != nil {
		return nil, err
	}
	return tun.NewSFTP()
}

// DialRemote opens a TCP connection to addr through a connected tunnel.
func (m *Manager) DialRemote(ctx context.Context, tunnelID, addr string) (net.Conn, error) {
	tun, err := m.connectedTunnel(tunnelID)
	if err != nil {
		return nil, err
	}
	return tun.DialRemote(ctx, addr)
}

// RemoteDialerFor returns a dialer that reaches addresses through a tunnel.
func (m *Manager) RemoteDialerFor(tunnelID string) RemoteDialer {
	return func(ctx context.Context, addr string) (net.Conn, error) {
		return m.DialRemote(ctx, tunnelID, addr)
	}
}

func (m *Manager) connectedTunnel(tunnelID string) (*Tunnel, error) {
	m.mu.Lock()
	rt, exists := m.tunnels[tunnelID]
	if !exists {
		m.mu.Unlock()
		return nil, fmt.Errorf("tunnel %q not found in manager", tunnelID)
	}
	if rt.status != config.StatusConnected {
		m.mu.Unlock()
		return nil, fmt.Errorf("tunnel %q is not connected", tunnelID)
	}
	tun := rt.tun
	m.mu.Unlock()

	if tun == nil {
		return nil, fmt.Errorf("tunnel %q has no active connection", tunnelID)
	}
	return tun, nil
}

func (m *Manager) emit(event StatusEvent) {
	if m.emitter != nil {
		m.emitter(event)
	}
}

func (m *Manager) emitLog(tunnelID, level, msg string) {
	m.mu.Lock()
	fn := m.logEmitter
	m.mu.Unlock()
	if fn != nil {
		fn(tunnelID, level, msg)
	}
}
