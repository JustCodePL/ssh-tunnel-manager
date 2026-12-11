package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// Messages the bridge answers with when it cannot reach the app.
const (
	DisabledMessage = "MCP is disabled in SSH Tunnel Manager. The user can turn it on in the app: Settings → MCP. " +
		"After that, restart this MCP server (in Claude Code: /mcp, then reconnect)."
	NotStartedMessage = "SSH Tunnel Manager did not start. Ask the user to open the app, then restart this MCP server."
)

// StatusToolName is the one tool always listed: it says why the others are
// missing, or which ones the user allowed.
const StatusToolName = "status"

// BridgeOptions configures RunBridge.
type BridgeOptions struct {
	// SocketPath is where the running app listens.
	SocketPath string
	// Disabled reports that MCP is off in the app's saved settings. It is
	// asked only when the app is not running.
	Disabled func() bool
	// StartApp starts the app in the background, with no window.
	StartApp func() error
	// StartTimeout is how long to wait for a started app to listen.
	StartTimeout time.Duration
	// Version is the app's version, shown when the bridge answers itself.
	Version string
}

// RunBridge connects an MCP client on in and out to the running app, starting
// the app when it does not run. When the app cannot be reached, it answers the
// client itself with the reason. It returns when the client or the app ends
// the session.
func RunBridge(ctx context.Context, in io.Reader, out io.Writer, opts BridgeOptions) error {
	conn, err := Dial(opts.SocketPath, time.Second)
	if err != nil {
		if opts.Disabled != nil && opts.Disabled() {
			return serveFallbackUntil(ctx, in, out, opts.Version, DisabledMessage)
		}
		conn, err = startAndDial(ctx, opts)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return serveFallbackUntil(ctx, in, out, opts.Version, NotStartedMessage+" ("+err.Error()+")")
		}
	}
	return pipe(ctx, conn, in, out)
}

// serveFallbackUntil answers the client itself until its input ends or ctx
// is cancelled. A read from stdin cannot be interrupted, so on cancel it
// returns and leaves the read to end with the process.
func serveFallbackUntil(ctx context.Context, in io.Reader, out io.Writer, version, message string) error {
	done := make(chan error, 1)
	go func() { done <- serveFallback(in, out, version, message) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func startAndDial(ctx context.Context, opts BridgeOptions) (net.Conn, error) {
	if opts.StartApp == nil {
		return nil, errors.New("the app is not running")
	}
	if err := opts.StartApp(); err != nil {
		return nil, fmt.Errorf("starting the app: %w", err)
	}
	timeout := opts.StartTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for {
		conn, err := Dial(opts.SocketPath, time.Second)
		if err == nil {
			return conn, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("it did not answer within %s", timeout)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// pipe copies the client's messages to the app and the app's answers back.
// When the client closes its input, the app still answers what it was sent.
// Cancelling ctx (the bridge was told to stop) closes the connection, which
// ends the session in the app.
func pipe(ctx context.Context, conn net.Conn, in io.Reader, out io.Writer) error {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(out, conn)
		done <- err
	}()
	go func() {
		if _, err := io.Copy(conn, in); err == nil {
			closeWrite(conn)
		} else {
			_ = conn.Close()
		}
	}()
	return <-done
}

// serveFallback answers a client while the app cannot be reached: it lists
// only the status tool, which returns the reason.
func serveFallback(in io.Reader, out io.Writer, version, message string) error {
	conn := &stdioConn{in: in, out: out}
	Serve(conn, "bridge", ServerInfo{Name: "ssh-tunnel-manager", Title: "SSH Tunnel Manager", Version: version}, fallbackHandler{message: message})
	return nil
}

type fallbackHandler struct{ message string }

func (fallbackHandler) Opened(*Session) {}
func (fallbackHandler) Closed(*Session) {}
func (f fallbackHandler) Instructions(*Session) string {
	return f.message
}
func (fallbackHandler) ListTools(*Session) []Tool { return []Tool{StatusTool()} }
func (f fallbackHandler) CallTool(_ context.Context, _ *Session, name string, _ json.RawMessage) ToolResult {
	if name == StatusToolName {
		return ToolResult{
			Content:           []Content{{Type: "text", Text: f.message}},
			StructuredContent: map[string]any{"enabled": false, "message": f.message},
		}
	}
	return TextResult(f.message, true)
}

// StatusTool describes the status tool.
func StatusTool() Tool {
	return Tool{
		Name:  StatusToolName,
		Title: "SSH Tunnel Manager status",
		Description: "Tells whether SSH Tunnel Manager allows MCP access and at what level, which tool groups the user turned on, " +
			"and why tools are missing. Call it when a tool you expect is not listed or a call is refused.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		Annotations: &ToolAnnotations{Title: "Status", ReadOnlyHint: true, IdempotentHint: true},
	}
}

// stdioConn makes the bridge's stdio a connection Serve can use.
type stdioConn struct {
	in     io.Reader
	out    io.Writer
	mu     sync.Mutex
	closed bool
}

func (c *stdioConn) Read(p []byte) (int, error) { return c.in.Read(p) }
func (c *stdioConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, io.ErrClosedPipe
	}
	return c.out.Write(p)
}
func (c *stdioConn) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	return nil
}
