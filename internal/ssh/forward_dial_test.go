package ssh

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"ssh-tunnel-manager/internal/config"
	"ssh-tunnel-manager/internal/e2efixture"
)

func TestResolvesForwardsLocally(t *testing.T) {
	cases := []struct {
		name string
		cfg  config.TunnelConfig
		want bool
	}{
		{"remote server, option off", config.TunnelConfig{Host: "mac.example"}, false},
		{"remote server, option on", config.TunnelConfig{Host: "mac.example", ResolveForwardsLocally: true}, true},
		{"localhost", config.TunnelConfig{Host: "localhost"}, true},
		{"localhost on the standard port", config.TunnelConfig{Host: "localhost", Port: 22}, true},
		{"loopback on another port, such as a VM or another tunnel's forward", config.TunnelConfig{Host: "127.0.0.1", Port: 2222}, false},
		{"loopback on another port with the option on", config.TunnelConfig{Host: "127.0.0.1", Port: 2222, ResolveForwardsLocally: true}, true},
		{"localhost in capitals with a dot", config.TunnelConfig{Host: "LocalHost."}, true},
		{"IPv4 loopback", config.TunnelConfig{Host: "127.0.0.1"}, true},
		{"other IPv4 loopback addresses are not named in the rule", config.TunnelConfig{Host: "127.0.1.5"}, false},
		{"long IPv6 loopback", config.TunnelConfig{Host: "0:0:0:0:0:0:0:1"}, true},
		{"IPv4-mapped loopback is not named in the rule", config.TunnelConfig{Host: "::ffff:127.0.0.1"}, false},
		{"IPv6 loopback", config.TunnelConfig{Host: "::1"}, true},
		{"bracketed IPv6 loopback", config.TunnelConfig{Host: "[::1]"}, true},
		{"private address", config.TunnelConfig{Host: "10.0.0.1"}, false},
		{"localhost behind a jump host", config.TunnelConfig{Host: "localhost", ProxyJump: "jump"}, false},
		{"localhost behind a proxy command", config.TunnelConfig{Host: "127.0.0.1", ProxyCommand: "nc %h %p"}, false},
		{"jump host with the option on", config.TunnelConfig{Host: "localhost", ProxyJump: "jump", ResolveForwardsLocally: true}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolvesForwardsLocally(tc.cfg); got != tc.want {
				t.Fatalf("resolvesForwardsLocally(%+v) = %v, want %v", tc.cfg, got, tc.want)
			}
		})
	}
}

// fixtureClient starts a fake SSH server that closes the connection on a
// forward to a host name, as macOS sshd does, and connects to it.
func fixtureClient(t *testing.T) (*e2efixture.Server, func() *ssh.Client) {
	t.Helper()
	setup, err := e2efixture.PrepareHome(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	server, err := e2efixture.New(setup.FilesDir, setup.Signer.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	server.CloseOnHostNames(true)
	connect := func() *ssh.Client {
		t.Helper()
		client, err := ssh.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", server.Port), &ssh.ClientConfig{
			User:            "demo",
			Auth:            []ssh.AuthMethod{ssh.PublicKeys(setup.Signer)},
			HostKeyCallback: ssh.InsecureIgnoreHostKey(),
			Timeout:         5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close() })
		return client
	}
	return server, connect
}

func dialThrough(t *testing.T, cfg config.TunnelConfig, client *ssh.Client, addr string) (net.Conn, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tun := &Tunnel{Config: cfg, client: client}
	return tun.DialRemote(ctx, addr)
}

func TestDialRemoteExplainsConnectionClosedWhileOpeningForward(t *testing.T) {
	_, connect := fixtureClient(t)
	_, err := dialThrough(t, config.TunnelConfig{Host: "mac.example"}, connect(), "win-host.example:3389")
	var closed *ForwardConnectionClosedError
	if !errors.As(err, &closed) {
		t.Fatalf("err = %v, want a ForwardConnectionClosedError", err)
	}
	if IsRemoteDialRefused(err) {
		t.Fatal("a closed connection must not read as a refused forward")
	}
	msg := err.Error()
	for _, want := range []string{"closed the connection while opening the forward to win-host.example:3389", "macOS sshd", "IP address", "resolve forward host names on this computer"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q lacks %q", msg, want)
		}
	}
}

func TestConnectionClosedOnAnAddressGetsNoHostNameHint(t *testing.T) {
	err := &ForwardConnectionClosedError{Address: "10.9.9.9:3389"}
	if msg := err.Error(); !strings.Contains(msg, "10.9.9.9:3389") || strings.Contains(msg, "macOS sshd") {
		t.Fatalf("message %q: want the address and no host name hint", msg)
	}
}

func TestLocalForwardLogsConnectionClosedWhileOpening(t *testing.T) {
	_, connect := fixtureClient(t)
	var logged []string
	tun := &Tunnel{
		Config:  config.TunnelConfig{Name: "mac", Host: "mac.example"},
		LogFunc: func(level, msg string) { logged = append(logged, level+": "+msg) },
	}
	local, peer := net.Pipe()
	defer peer.Close()
	pf := config.PortForward{LocalPort: 13389, RemoteHost: "win-host.example", RemotePort: 3389}
	tun.handleForwardConn(context.Background(), connect(), local, pf, "127.0.0.1:13389", nil)
	if len(logged) != 1 || !strings.HasPrefix(logged[0], "error: the SSH server closed the connection while opening the forward to win-host.example:3389") {
		t.Fatalf("log = %q, want the closed connection explained", logged)
	}
}

func TestDialRemoteOnAClosedConnectionIsNotBlamedOnTheServer(t *testing.T) {
	_, connect := fixtureClient(t)
	client := connect()
	_ = client.Close()
	_, err := dialThrough(t, config.TunnelConfig{Host: "mac.example"}, client, "win-host.example:3389")
	var closed *ForwardConnectionClosedError
	if err == nil || errors.As(err, &closed) {
		t.Fatalf("err = %v, want a plain dial error", err)
	}
}

func TestLocalForwardLogsTheClosedConnectionOnce(t *testing.T) {
	_, connect := fixtureClient(t)
	var logged []string
	tun := &Tunnel{
		Config:  config.TunnelConfig{Name: "mac", Host: "mac.example"},
		LogFunc: func(level, msg string) { logged = append(logged, msg) },
	}
	pf := config.PortForward{LocalPort: 13389, RemoteHost: "win-host.example", RemotePort: 3389}
	for range 2 {
		local, peer := net.Pipe()
		tun.handleForwardConn(context.Background(), connect(), local, pf, "127.0.0.1:13389", nil)
		_ = peer.Close()
	}
	if len(logged) != 1 {
		t.Fatalf("log = %q, want one entry", logged)
	}
}

// The connection's context ends when the server closes the connection, at the
// same moment the dial fails: the explanation must still reach the log.
func TestLocalForwardExplainsTheCloseDespiteTheConnectionContext(t *testing.T) {
	_, connect := fixtureClient(t)
	pf := config.PortForward{LocalPort: 13389, RemoteHost: "win-host.example", RemotePort: 3389}
	for i := range 20 {
		client := connect()
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			_ = client.Wait()
			cancel()
		}()
		var logged []string
		tun := &Tunnel{
			Config:  config.TunnelConfig{Name: "mac", Host: "mac.example"},
			LogFunc: func(level, msg string) { logged = append(logged, msg) },
		}
		local, peer := net.Pipe()
		tun.handleForwardConn(ctx, client, local, pf, "127.0.0.1:13389", nil)
		_ = peer.Close()
		cancel()
		if len(logged) != 1 {
			t.Fatalf("attempt %d: log = %q, want the closed connection explained", i, logged)
		}
	}
}

// The HTTP proxy dials in the transport's goroutine, which logs the
// explanation when the dial fails. That can happen after the request has
// already ended with "context canceled" and the proxy has stopped, so the test
// waits for the entry instead of reading the log when the proxy returns.
func TestHTTPProxyForwardExplainsTheCloseDespiteTheConnectionContext(t *testing.T) {
	_, connect := fixtureClient(t)
	pf := config.PortForward{RemoteHost: "win-host.example", RemotePort: 8080, Portless: true, HostHeaderOn: true, HostHeader: "app.example"}
	for i := range 10 {
		client := connect()
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			_ = client.Wait()
			cancel()
		}()
		errorsLogged := make(chan string, 10)
		tun := &Tunnel{
			Config: config.TunnelConfig{Name: "mac", Host: "mac.example"},
			LogFunc: func(level, msg string) {
				if level == "error" {
					select {
					case errorsLogged <- msg:
					default:
					}
				}
			},
		}
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		served := make(chan struct{})
		go func() {
			tun.serveHTTPProxy(ctx, client, listener, pf, "app.example", listener.Addr().String(), &sync.Once{})
			close(served)
		}()
		httpClient := &http.Client{Timeout: 5 * time.Second}
		if resp, err := httpClient.Get("http://" + listener.Addr().String() + "/"); err == nil {
			_ = resp.Body.Close()
		}
		<-served
		cancel()
		var got string
		select {
		case got = <-errorsLogged:
		case <-time.After(5 * time.Second):
			t.Fatalf("attempt %d: nothing logged, want the closed connection explained", i)
		}
		if !strings.Contains(got, "closed the connection while opening the forward to win-host.example:8080") {
			t.Fatalf("attempt %d: logged %q, want the closed connection explained", i, got)
		}
	}
}

// A cancelled dial context must not cut the dial short: the explanation comes
// only from the dial. net/http detaches the dial from the request today; this
// keeps the proxy safe if a transport ever passes the request's context.
func TestHTTPProxyDialExplainsTheCloseDespiteACancelledContext(t *testing.T) {
	_, connect := fixtureClient(t)
	pf := config.PortForward{RemoteHost: "win-host.example", RemotePort: 8080, Portless: true, HostHeaderOn: true, HostHeader: "app.example"}
	var logged []string
	tun := &Tunnel{
		Config:  config.TunnelConfig{Name: "mac", Host: "mac.example"},
		LogFunc: func(level, msg string) { logged = append(logged, level+": "+msg) },
	}
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	dial := tun.httpProxyDial(connect(), pf, "127.0.0.1:8080", &sync.Once{})
	done := make(chan error, 1)
	go func() {
		_, err := dial(cancelledCtx, "tcp", "win-host.example:8080")
		done <- err
	}()
	var err error
	select {
	case err = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the dial did not end")
	}
	var closed *ForwardConnectionClosedError
	if !errors.As(err, &closed) {
		t.Fatalf("err = %v, want a ForwardConnectionClosedError", err)
	}
	if len(logged) != 1 || !strings.HasPrefix(logged[0], "error: the SSH server closed the connection while opening the forward to win-host.example:8080") {
		t.Fatalf("log = %q, want the closed connection explained", logged)
	}
}

func TestDialRemoteResolvesLocallyWhenTheHostAsksForIt(t *testing.T) {
	server, connect := fixtureClient(t)
	conn, err := dialThrough(t, config.TunnelConfig{Host: "mac.example", ResolveForwardsLocally: true}, connect(), "localhost:4000")
	if err != nil {
		t.Fatalf("dialing with local resolution: %v", err)
	}
	_ = conn.Close()
	assertForwardedToLoopbackIP(t, server)
}

func TestDialRemoteAlwaysResolvesLocallyForAServerOnThisComputer(t *testing.T) {
	server, connect := fixtureClient(t)
	conn, err := dialThrough(t, config.TunnelConfig{Host: "127.0.0.1"}, connect(), "localhost:4000")
	if err != nil {
		t.Fatalf("dialing through a server on this computer: %v", err)
	}
	_ = conn.Close()
	assertForwardedToLoopbackIP(t, server)
}

func TestDialRemoteLeavesNamesToTheServerByDefault(t *testing.T) {
	server, connect := fixtureClient(t)
	_, err := dialThrough(t, config.TunnelConfig{Host: "mac.example"}, connect(), "localhost:4000")
	var closed *ForwardConnectionClosedError
	if !errors.As(err, &closed) {
		t.Fatalf("err = %v, want the server to get the name and close", err)
	}
	if hosts := server.ForwardHosts(); len(hosts) != 1 || hosts[0] != "localhost" {
		t.Fatalf("forward hosts = %v, want [localhost]", hosts)
	}
}

func TestDialRemoteKeepsARefusedForwardRefused(t *testing.T) {
	_, connect := fixtureClient(t)
	// The fixture refuses VNC on its own loopback.
	_, err := dialThrough(t, config.TunnelConfig{Host: "mac.example"}, connect(), "127.0.0.1:5900")
	if !IsRemoteDialRefused(err) {
		t.Fatalf("err = %v, want a refused forward", err)
	}
}

func TestDialRemoteReportsALocalLookupFailure(t *testing.T) {
	_, connect := fixtureClient(t)
	_, err := dialThrough(t, config.TunnelConfig{Host: "mac.example", ResolveForwardsLocally: true}, connect(), "no-such-host.invalid:3389")
	if err == nil || !strings.Contains(err.Error(), "resolving no-such-host.invalid on this computer") {
		t.Fatalf("err = %v, want a local lookup failure", err)
	}
}

func assertForwardedToLoopbackIP(t *testing.T, server *e2efixture.Server) {
	t.Helper()
	hosts := server.ForwardHosts()
	if len(hosts) == 0 {
		t.Fatal("no forward reached the server")
	}
	for _, host := range hosts {
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			t.Fatalf("forward hosts = %v, want only loopback IP addresses", hosts)
		}
	}
}
