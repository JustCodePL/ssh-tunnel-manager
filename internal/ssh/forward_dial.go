package ssh

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"

	"golang.org/x/crypto/ssh"

	"ssh-tunnel-manager/internal/config"
)

// ForwardConnectionClosedError reports that the SSH connection ended while the
// server was opening a forward, instead of the server answering. macOS sshd
// does this for every forward to a host name: its session process crashes
// while resolving the name.
type ForwardConnectionClosedError struct {
	// Address is the forward's target, as host:port.
	Address string
	// HostName is true when the SSH server was asked to resolve a host name.
	HostName bool
	cause    error
}

// Error says what happened and, for a host name, how to avoid it.
func (e *ForwardConnectionClosedError) Error() string {
	msg := fmt.Sprintf("the SSH server closed the connection while opening the forward to %s", e.Address)
	if e.HostName {
		msg += `. If the SSH server is a Mac, this is a known macOS sshd bug with forwards to host names: use the IP address instead, or turn on "resolve forward host names on this computer" in the host's Forwards settings`
	}
	return msg
}

// Unwrap returns the error x/crypto/ssh reported.
func (e *ForwardConnectionClosedError) Unwrap() error { return e.cause }

// LocalLookupError reports that a forward's host name, resolved on this
// computer because the tunnel asks for it, could not be resolved.
type LocalLookupError struct {
	Host  string
	cause error
}

// Error names the host and why it could not be resolved.
func (e *LocalLookupError) Error() string {
	return fmt.Sprintf("resolving %s on this computer: %v", e.Host, e.cause)
}

// Unwrap returns the resolver's error.
func (e *LocalLookupError) Unwrap() error { return e.cause }

// resolvesForwardsLocally reports whether forward host names are resolved on
// this computer rather than by the SSH server. An SSH server on this computer
// would resolve them the same way, so it always does; otherwise the host's
// option decides. Only the standard port counts as this computer's own SSH
// server: a loopback address on another port is usually a virtual machine or
// another tunnel's forward. Through a jump host or a proxy command,
// "localhost" is not this computer either.
func resolvesForwardsLocally(cfg config.TunnelConfig) bool {
	if cfg.ResolveForwardsLocally {
		return true
	}
	if cfg.ProxyJump != "" || cfg.ProxyCommand != "" {
		return false
	}
	return (cfg.Port == 22 || cfg.Port == 0) && isLoopbackHost(cfg.Host)
}

// isLoopbackHost reports whether host names this computer: localhost,
// 127.0.0.1 or ::1, the addresses the app treats as its own SSH server.
func isLoopbackHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"))
	switch strings.TrimSuffix(host, ".") {
	case "localhost", "127.0.0.1":
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.To4() == nil && ip.Equal(net.IPv6loopback)
}

// dialForward opens a direct-tcpip channel to addr through client, giving up
// when ctx ends. When the tunnel resolves forward host names locally, a name is
// resolved here and each address found is tried in turn.
func (t *Tunnel) dialForward(ctx context.Context, client *ssh.Client, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	isName := net.ParseIP(host) == nil
	targets := []string{addr}
	if isName && t.resolvesLocally() {
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, &LocalLookupError{Host: host, cause: err}
		}
		if len(ips) == 0 {
			return nil, &LocalLookupError{Host: host, cause: errors.New("no addresses found")}
		}
		// IPv4 first: an IPv6 address the SSH server cannot route to would
		// hold up every connection until the server's connect timeout.
		targets = targets[:0]
		for _, wantV4 := range []bool{true, false} {
			for _, ip := range ips {
				if (ip.IP.To4() != nil) == wantV4 {
					targets = append(targets, net.JoinHostPort(ip.IP.String(), port))
				}
			}
		}
		isName = false
	}

	var lastErr error
	for _, target := range targets {
		conn, err := openChannel(ctx, client, target)
		if err == nil {
			return conn, nil
		}
		if isClosedWhileOpening(err) {
			return nil, &ForwardConnectionClosedError{Address: addr, HostName: isName, cause: err}
		}
		var openErr *ssh.OpenChannelError
		if !errors.As(err, &openErr) {
			return nil, err
		}
		if lastErr == nil {
			lastErr = err // the first, IPv4 when there is one, says most
		}
	}
	return nil, lastErr
}

// isClosedWhileOpening reports whether x/crypto/ssh gave up waiting for the
// answer to a channel open because the connection ended. It then reports the
// nil message it read from the closed channel (mux.openChannel in
// golang.org/x/crypto/ssh/mux.go; the fixture tests pin this wording). A connection that was already
// closed fails earlier, with a different error, and is not the server's doing.
func isClosedWhileOpening(err error) bool {
	return err != nil && strings.Contains(err.Error(), "unexpected packet in response to channel open: <nil>")
}

// resolvesLocally reports whether this tunnel resolves forward host names on
// this computer. A tunnel carried over another one is never on this computer.
func (t *Tunnel) resolvesLocally() bool {
	if t.Config.ResolveForwardsLocally {
		return true
	}
	return t.Via == nil && resolvesForwardsLocally(t.Config)
}

// openChannel opens one direct-tcpip channel. ssh.Client.Dial has no context,
// so it is raced against ctx, and a channel that opens too late is closed.
func openChannel(ctx context.Context, client *ssh.Client, addr string) (net.Conn, error) {
	type result struct {
		conn net.Conn
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		conn, err := client.Dial("tcp", addr)
		ch <- result{conn, err}
	}()
	select {
	case r := <-ch:
		return r.conn, r.err
	case <-ctx.Done():
		go func() {
			if r := <-ch; r.conn != nil {
				_ = r.conn.Close()
			}
		}()
		return nil, ctx.Err()
	}
}
