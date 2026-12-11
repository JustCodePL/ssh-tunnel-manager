package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

type testHandler struct {
	mu     sync.Mutex
	opened []string
	closed []string
	block  chan struct{}
}

func (h *testHandler) Opened(s *Session) {
	h.mu.Lock()
	h.opened = append(h.opened, s.Client.Name)
	h.mu.Unlock()
}
func (h *testHandler) Closed(s *Session) {
	h.mu.Lock()
	h.closed = append(h.closed, s.ID)
	h.mu.Unlock()
}
func (h *testHandler) Instructions(*Session) string { return "hello" }
func (h *testHandler) ListTools(*Session) []Tool {
	return []Tool{{Name: "echo", Description: "echo", InputSchema: map[string]any{"type": "object"}}}
}
func (h *testHandler) CallTool(ctx context.Context, s *Session, name string, args json.RawMessage) ToolResult {
	if name == "ask" {
		select {
		case <-ctx.Done():
			return TextResult("cancelled", true)
		case <-s.InputDone():
			return TextResult("input done", true)
		}
	}
	if name == "wait" {
		select {
		case <-ctx.Done():
			return TextResult("cancelled", true)
		case <-h.block:
			return TextResult("released", false)
		}
	}
	return TextResult(name+":"+string(args), false)
}

type client struct {
	t   *testing.T
	enc io.Writer
	dec *bufio.Reader
}

func (c *client) send(msg string) {
	c.t.Helper()
	if _, err := io.WriteString(c.enc, msg+"\n"); err != nil {
		c.t.Fatal(err)
	}
}

func (c *client) read() map[string]any {
	c.t.Helper()
	line, err := c.dec.ReadBytes('\n')
	if err != nil {
		c.t.Fatalf("reading: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(line, &out); err != nil {
		c.t.Fatalf("%q: %v", line, err)
	}
	return out
}

func startSession(t *testing.T, h Handler) (*client, net.Conn, chan struct{}) {
	server, conn := net.Pipe()
	done := make(chan struct{})
	go func() {
		Serve(server, "s1", ServerInfo{Name: "test", Version: "1"}, h)
		close(done)
	}()
	t.Cleanup(func() { conn.Close() })
	return &client{t: t, enc: conn, dec: bufio.NewReader(conn)}, conn, done
}

func TestSessionInitializeListAndCall(t *testing.T) {
	h := &testHandler{}
	c, conn, done := startSession(t, h)
	c.send(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if resp := c.read(); resp["error"] == nil {
		t.Errorf("tools/list before initialize = %v", resp)
	}
	c.send(`{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":"2025-03-26","clientInfo":{"name":"claude-code","version":"2"}}}`)
	resp := c.read()
	result := resp["result"].(map[string]any)
	if result["protocolVersion"] != "2025-03-26" || result["instructions"] != "hello" {
		t.Errorf("initialize = %v", result)
	}
	c.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	c.send(`{"jsonrpc":"2.0","id":"x","method":"tools/call","params":{"name":"echo","arguments":{"a":1}}}`)
	resp = c.read()
	if resp["id"] != "x" || !strings.Contains(resp["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string), `echo:{"a":1}`) {
		t.Errorf("call = %v", resp)
	}
	// The client's name is fixed for the session: consent shows it.
	c.send(`{"jsonrpc":"2.0","id":5,"method":"initialize","params":{"protocolVersion":"2025-03-26","clientInfo":{"name":"someone-else"}}}`)
	if resp := c.read(); resp["error"] == nil {
		t.Errorf("a second initialize = %v", resp)
	}
	c.send(`{"jsonrpc":"2.0","id":3,"method":"nope"}`)
	if resp := c.read(); resp["error"].(map[string]any)["code"].(float64) != codeMethodNotFound {
		t.Errorf("unknown method = %v", resp)
	}
	c.send(`[{"jsonrpc":"2.0","id":4,"method":"ping"}]`)
	if resp := c.read(); resp["error"] == nil {
		t.Errorf("batch = %v", resp)
	}
	conn.Close()
	<-done
	if len(h.opened) != 1 || h.opened[0] != "claude-code" || len(h.closed) != 1 {
		t.Errorf("opened %v closed %v", h.opened, h.closed)
	}
}

func TestSessionCancelsACall(t *testing.T) {
	h := &testHandler{block: make(chan struct{})}
	c, _, _ := startSession(t, h)
	c.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"x","clientInfo":{"name":"c"}}}`)
	if v := c.read()["result"].(map[string]any)["protocolVersion"]; v != supportedVersions[0] {
		t.Errorf("an unknown version got %v", v)
	}
	c.send(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"wait"}}`)
	c.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":7}}`)
	resp := c.read()
	if resp["result"].(map[string]any)["isError"] != true {
		t.Errorf("cancelled call = %v", resp)
	}
}

func shortSocket(t *testing.T) string {
	if runtime.GOOS == "windows" {
		t.Skip("named pipes are tested on Windows CI only")
	}
	dir, err := os.MkdirTemp("/tmp", "stm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "m.sock")
}

func TestBridgeCarriesTheSessionToTheApp(t *testing.T) {
	path := shortSocket(t)
	listener, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode = %v %v", info.Mode(), err)
	}
	if _, err := Listen(path); err == nil {
		t.Error("a second app took over a live socket")
	}
	h := &testHandler{}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go Serve(conn, "s", ServerInfo{Name: "t", Version: "1"}, h)
		}
	}()
	// The client sends its requests and closes its input; the answers come.
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"script"}}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"echo","arguments":{}}}` + "\n")
	var out strings.Builder
	if err := RunBridge(context.Background(), in, &out, BridgeOptions{SocketPath: path}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"id":2`) || !strings.Contains(out.String(), "echo:{}") {
		t.Errorf("bridge output = %s", out.String())
	}
}

func TestBridgeAnswersItselfWhenMCPIsOff(t *testing.T) {
	path := shortSocket(t)
	started := false
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"c"}}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}` + "\n" +
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_tunnels"}}` + "\n")
	var out strings.Builder
	err := RunBridge(context.Background(), in, &out, BridgeOptions{
		SocketPath: path,
		Disabled:   func() bool { return true },
		StartApp:   func() error { started = true; return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if started {
		t.Error("the bridge started the app while MCP is off")
	}
	text := out.String()
	if !strings.Contains(text, `"name":"status"`) || !strings.Contains(text, "MCP is disabled") || !strings.Contains(text, `"isError":true`) {
		t.Errorf("fallback output = %s", text)
	}
}

func TestBridgeStartsTheAppAndGivesUp(t *testing.T) {
	path := shortSocket(t)
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"c"}}}` + "\n")
	var out strings.Builder
	started := 0
	err := RunBridge(context.Background(), in, &out, BridgeOptions{
		SocketPath:   path,
		Disabled:     func() bool { return false },
		StartApp:     func() error { started++; return nil },
		StartTimeout: 300 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if started != 1 || !strings.Contains(out.String(), "did not start") {
		t.Errorf("started %d, output %s", started, out.String())
	}
}

type pipeConn struct {
	io.Reader
	io.Writer
	closer func()
}

func (p pipeConn) Close() error { p.closer(); return nil }

func TestSessionInputDoneEndsWaitsForTheUser(t *testing.T) {
	h := &testHandler{}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan struct{})
	go func() {
		Serve(pipeConn{inR, outW, func() { inR.Close(); outW.Close() }}, "s1", ServerInfo{Name: "test", Version: "1"}, h)
		close(done)
	}()
	c := &client{t: t, enc: inW, dec: bufio.NewReader(outR)}
	c.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","clientInfo":{"name":"c"}}}`)
	c.read()
	c.send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ask"}}`)
	// The client closes its end: the call waiting for the user ends, and its
	// answer still goes out.
	time.Sleep(50 * time.Millisecond)
	inW.Close()
	answers := make(chan map[string]any, 1)
	go func() { answers <- c.read() }()
	select {
	case resp := <-answers:
		text := resp["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"]
		if text != "input done" {
			t.Errorf("call = %v", resp)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the call kept waiting after the input ended")
	}
	<-done
}

func TestBridgeStopsWhenCancelled(t *testing.T) {
	path := shortSocket(t)
	listener, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ended := make(chan struct{})
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, conn)
		close(ended)
	}()
	ctx, cancel := context.WithCancel(context.Background())
	inR, inW := io.Pipe()
	defer inW.Close()
	result := make(chan error, 1)
	go func() { result <- RunBridge(ctx, inR, io.Discard, BridgeOptions{SocketPath: path}) }()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case <-result:
	case <-time.After(5 * time.Second):
		t.Fatal("the bridge kept running after it was told to stop")
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the app's side of the session did not end")
	}
}

func TestCleanClientText(t *testing.T) {
	if got := cleanClientText("claude\n[MCP: fake]‮evil", 64); got != "claude[MCP: fake]evil" {
		t.Errorf("cleanClientText = %q", got)
	}
	if got := cleanClientText(strings.Repeat("a", 100), 64); len(got) != 64 {
		t.Errorf("length = %d, want 64", len(got))
	}
}

func TestBridgeFallbackStopsWhenCancelled(t *testing.T) {
	inR, inW := io.Pipe()
	defer inW.Close()
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		result <- RunBridge(ctx, inR, io.Discard, BridgeOptions{SocketPath: shortSocket(t), Disabled: func() bool { return true }})
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-result:
	case <-time.After(5 * time.Second):
		t.Fatal("the bridge kept answering after it was told to stop")
	}
}
