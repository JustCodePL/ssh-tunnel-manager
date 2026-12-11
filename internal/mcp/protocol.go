// Package mcp is the app's Model Context Protocol server. The app serves MCP
// sessions on a local socket (a Unix socket on macOS and Linux, a named pipe on
// Windows); the `mcp` command of the same binary is a thin bridge between an
// MCP client's stdio and that socket. Only tools are offered.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"unicode"
)

// Protocol versions the server speaks, newest first.
var supportedVersions = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

// maxMessageSize bounds one JSON-RPC message. A written file is at most 1 MB
// of text, which JSON escaping can grow several times.
const maxMessageSize = 16 << 20

// JSON-RPC error codes.
const (
	codeParseError     = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternalError  = -32603
)

// Tool describes one tool in tools/list.
type Tool struct {
	Name        string           `json:"name"`
	Title       string           `json:"title,omitempty"`
	Description string           `json:"description"`
	InputSchema map[string]any   `json:"inputSchema"`
	Annotations *ToolAnnotations `json:"annotations,omitempty"`
}

// ToolAnnotations are hints about a tool's behaviour.
type ToolAnnotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    bool   `json:"readOnlyHint"`
	DestructiveHint bool   `json:"destructiveHint"`
	IdempotentHint  bool   `json:"idempotentHint"`
	OpenWorldHint   bool   `json:"openWorldHint"`
}

// Content is one item of a tool result.
type Content struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// ToolResult is the answer to tools/call.
type ToolResult struct {
	Content           []Content `json:"content"`
	StructuredContent any       `json:"structuredContent,omitempty"`
	IsError           bool      `json:"isError,omitempty"`
}

// TextResult returns a result with one text item.
func TextResult(text string, isError bool) ToolResult {
	return ToolResult{Content: []Content{{Type: "text", Text: text}}, IsError: isError}
}

// ClientInfo names the MCP client, as it said in initialize.
type ClientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

// Handler answers the requests of the sessions a Server serves.
type Handler interface {
	// Opened is called once a session has been initialized.
	Opened(s *Session)
	// Instructions are given to the client in the initialize result.
	Instructions(s *Session) string
	// ListTools returns the tools the session may see now.
	ListTools(s *Session) []Tool
	// CallTool runs a tool. ctx ends when the client cancels the request or
	// the session closes.
	CallTool(ctx context.Context, s *Session, name string, args json.RawMessage) ToolResult
	// Closed is called once when the session ends, if Opened was called.
	Closed(s *Session)
}

// ServerInfo names this server in the initialize result.
type ServerInfo struct {
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Version string `json:"version"`
}

// Session is one MCP client connection.
type Session struct {
	ID     string
	Client ClientInfo

	conn    io.ReadWriteCloser
	writeMu sync.Mutex
	ctx     context.Context
	cancel  context.CancelFunc

	mu          sync.Mutex
	initialized bool
	inFlight    map[string]context.CancelFunc
	// inputDone closes when the client has sent its last message.
	inputDone chan struct{}
}

// Context ends when the session closes.
func (s *Session) Context() context.Context { return s.ctx }

// InputDone closes when the client sends nothing more: it closed its end, or
// the connection ended. Calls still running finish, but nobody waits for
// them any more, so a call should not start waiting for the user then.
func (s *Session) InputDone() <-chan struct{} {
	if s.inputDone == nil {
		return nil
	}
	return s.inputDone
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type notification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

func (s *Session) write(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err = s.conn.Write(append(data, '\n'))
	return err
}

// NotifyToolsChanged tells the client to ask for the tool list again.
func (s *Session) NotifyToolsChanged() {
	s.mu.Lock()
	ready := s.initialized
	s.mu.Unlock()
	if ready {
		_ = s.write(notification{JSONRPC: "2.0", Method: "notifications/tools/list_changed"})
	}
}

// Close ends the session.
func (s *Session) Close() { _ = s.conn.Close() }

// Serve runs one session on conn until it closes. It returns after every
// request of the session has finished and Closed was called.
func Serve(conn io.ReadWriteCloser, id string, info ServerInfo, h Handler) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Session{ID: id, conn: conn, ctx: ctx, cancel: cancel, inFlight: make(map[string]context.CancelFunc), inputDone: make(chan struct{})}
	var calls sync.WaitGroup
	// A client that closed its end after sending its requests still gets
	// their answers; any other end of the connection cancels them.
	finishCalls := false
	defer func() {
		if !finishCalls {
			cancel()
		}
		calls.Wait()
		cancel()
		_ = conn.Close()
		s.mu.Lock()
		opened := s.initialized
		s.mu.Unlock()
		if opened {
			h.Closed(s)
		}
	}()

	reader := bufio.NewReaderSize(conn, 64<<10)
	for {
		line, err := readLine(reader)
		if err != nil {
			close(s.inputDone)
			finishCalls = errors.Is(err, io.EOF)
			if !finishCalls && ctx.Err() == nil {
				slog.Debug("mcp: reading a message failed", "session", id, "error", err)
			}
			return
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var req request
		if err := json.Unmarshal(line, &req); err != nil || req.Method == "" && req.ID == nil {
			code, msg := codeParseError, "parse error"
			if err == nil || bytes.HasPrefix(line, []byte("[")) {
				code, msg = codeInvalidRequest, "invalid request: batches are not supported"
			}
			_ = s.write(response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: code, Message: msg}})
			continue
		}
		if req.Method == "" {
			// A response to a request of ours; the server sends none.
			continue
		}
		s.dispatch(&req, info, h, &calls)
	}
}

// readLine reads one newline-delimited message, refusing one that is too large.
func readLine(r *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > maxMessageSize {
			return nil, fmt.Errorf("a message is larger than %d bytes", maxMessageSize)
		}
		if err == nil {
			return line, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) && len(bytes.TrimSpace(line)) > 0 {
			return line, nil
		}
		return nil, err
	}
}

func (s *Session) reply(id json.RawMessage, result any) {
	if id == nil {
		return
	}
	_ = s.write(response{JSONRPC: "2.0", ID: id, Result: result})
}

func (s *Session) fail(id json.RawMessage, code int, msg string) {
	if id == nil {
		return
	}
	_ = s.write(response{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: msg}})
}

func (s *Session) dispatch(req *request, info ServerInfo, h Handler, calls *sync.WaitGroup) {
	s.mu.Lock()
	initialized := s.initialized
	s.mu.Unlock()

	switch req.Method {
	case "initialize":
		if initialized {
			// The client and its name are fixed for the session: consent
			// and the log name the client the user saw.
			s.fail(req.ID, codeInvalidRequest, "the session is already initialized")
			return
		}
		var params struct {
			ProtocolVersion string     `json:"protocolVersion"`
			ClientInfo      ClientInfo `json:"clientInfo"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			s.fail(req.ID, codeInvalidParams, "invalid initialize parameters")
			return
		}
		version := supportedVersions[0]
		for _, v := range supportedVersions {
			if v == params.ProtocolVersion {
				version = v
			}
		}
		s.mu.Lock()
		first := !s.initialized
		if !first {
			s.mu.Unlock()
			s.fail(req.ID, codeInvalidRequest, "the session is already initialized")
			return
		}
		s.Client = ClientInfo{Name: cleanClientText(params.ClientInfo.Name, 64), Version: cleanClientText(params.ClientInfo.Version, 32)}
		if s.Client.Name == "" {
			s.Client.Name = "unknown client"
		}
		s.initialized = true
		s.mu.Unlock()
		h.Opened(s)
		s.reply(req.ID, map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": true}},
			"serverInfo":      info,
			"instructions":    h.Instructions(s),
		})
	case "ping":
		s.reply(req.ID, map[string]any{})
	case "notifications/initialized", "notifications/roots/list_changed":
	case "notifications/cancelled":
		var params struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		if json.Unmarshal(req.Params, &params) == nil {
			s.mu.Lock()
			cancel := s.inFlight[string(params.RequestID)]
			s.mu.Unlock()
			if cancel != nil {
				cancel()
			}
		}
	case "tools/list":
		if !initialized {
			s.fail(req.ID, codeInvalidRequest, "the session is not initialized")
			return
		}
		tools := h.ListTools(s)
		if tools == nil {
			tools = []Tool{}
		}
		s.reply(req.ID, map[string]any{"tools": tools})
	case "tools/call":
		if !initialized {
			s.fail(req.ID, codeInvalidRequest, "the session is not initialized")
			return
		}
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || params.Name == "" {
			s.fail(req.ID, codeInvalidParams, "invalid tools/call parameters")
			return
		}
		if len(params.Arguments) == 0 || string(params.Arguments) == "null" {
			params.Arguments = json.RawMessage("{}")
		}
		ctx, cancel := context.WithCancel(s.ctx)
		key := string(req.ID)
		s.mu.Lock()
		if _, busy := s.inFlight[key]; busy {
			s.mu.Unlock()
			cancel()
			s.fail(req.ID, codeInvalidRequest, "a call with this id is still running")
			return
		}
		s.inFlight[key] = cancel
		s.mu.Unlock()
		calls.Add(1)
		go func() {
			defer calls.Done()
			result := h.CallTool(ctx, s, params.Name, params.Arguments)
			cancel()
			// Free the id before answering: the client may reuse it at once.
			s.mu.Lock()
			delete(s.inFlight, key)
			s.mu.Unlock()
			if result.Content == nil {
				result.Content = []Content{}
			}
			s.reply(req.ID, result)
		}()
	case "resources/list":
		s.reply(req.ID, map[string]any{"resources": []any{}})
	case "resources/templates/list":
		s.reply(req.ID, map[string]any{"resourceTemplates": []any{}})
	case "prompts/list":
		s.reply(req.ID, map[string]any{"prompts": []any{}})
	default:
		s.fail(req.ID, codeMethodNotFound, "method not found: "+req.Method)
	}
}

// cleanClientText keeps a client's name fit for the consent window and the
// logs: no control or direction characters, no line breaks, at most max
// characters.
func cleanClientText(v string, max int) string {
	var b strings.Builder
	n := 0
	for _, r := range v {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) || r == '\u2028' || r == '\u2029' {
			continue
		}
		if n == max {
			break
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}
