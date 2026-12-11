package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	gossh "golang.org/x/crypto/ssh"

	"ssh-tunnel-manager/internal/ssh"
)

// The Command window runs one command at a time on a tunnel's connection,
// without a terminal, with the limits the MCP command tool has: both use
// runTunnelCommand.

const (
	sessionCommand     = "command"
	eventCommandOutput = "command:output"
	eventCommandDone   = "command:done"
	// commandFlushInterval batches output events, so a chatty command does
	// not send one event per line.
	commandFlushInterval = 50 * time.Millisecond
	// maxPendingOutput bounds the output held between two events; a command
	// that writes faster loses the oldest of it, as the window would.
	maxPendingOutput = 256 << 10
	// maxCommandLength bounds the command line itself.
	maxCommandLength = 16 << 10
)

// commandRuns tracks the commands running in Command windows.
type commandRuns struct {
	mu     sync.Mutex
	nextID int
	cancel map[string]context.CancelFunc
}

// CommandOutput is a piece of a running command's output.
type CommandOutput struct {
	RunID  string `json:"runId"`
	Stream string `json:"stream"`
	Data   string `json:"data"`
}

// CommandDone reports a finished command.
type CommandDone struct {
	RunID  string            `json:"runId"`
	Result ssh.CommandResult `json:"result"`
	Error  string            `json:"error,omitempty"`
}

func validateCommand(command string) error {
	if strings.TrimSpace(command) == "" {
		return fmt.Errorf("enter a command")
	}
	if len(command) > maxCommandLength {
		return fmt.Errorf("the command is longer than %d bytes", maxCommandLength)
	}
	return nil
}

// runTunnelCommand runs a command on a connected tunnel's own connection.
func (a *App) runTunnelCommand(ctx context.Context, tunnelID, command string, timeout time.Duration, onOutput ssh.OutputFunc) (ssh.CommandResult, error) {
	if err := validateCommand(command); err != nil {
		return ssh.CommandResult{}, err
	}
	session, err := a.openCommandSession(ctx, tunnelID)
	if err != nil {
		return ssh.CommandResult{}, err
	}
	return ssh.RunCommandSession(ctx, session, command, timeout, onOutput)
}

// sessionOpenTimeout bounds opening a session on a connection that may have
// stopped answering.
const sessionOpenTimeout = 15 * time.Second

func (a *App) openCommandSession(ctx context.Context, tunnelID string) (*gossh.Session, error) {
	ctx, cancel := context.WithTimeout(ctx, sessionOpenTimeout)
	defer cancel()
	return a.manager.NewSession(ctx, tunnelID)
}

func (a *App) baseContext() context.Context {
	if a.ctx != nil {
		return a.ctx
	}
	return context.Background()
}

// StartCommand runs a command in a Command window and returns its run ID. Its
// output arrives as command:output events and its end as command:done.
// timeoutSeconds of 0 means the default; the most is ten minutes.
func (a *App) StartCommand(tunnelID, command string, timeoutSeconds int) (string, error) {
	if _, ok := a.store.GetTunnel(tunnelID); !ok {
		return "", &tunnelNotFoundError{tunnelID}
	}
	if err := validateCommand(command); err != nil {
		return "", err
	}
	session, err := a.openCommandSession(a.baseContext(), tunnelID)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithCancel(a.baseContext())
	a.commands.mu.Lock()
	a.commands.nextID++
	runID := fmt.Sprintf("cmd-%d", a.commands.nextID)
	a.commands.cancel[runID] = cancel
	a.commands.mu.Unlock()

	output := newOutputBatcher(func(stream, data string) {
		a.emitToSession(runID, eventCommandOutput, CommandOutput{RunID: runID, Stream: stream, Data: data})
	})
	go func() {
		defer cancel()
		result, err := ssh.RunCommandSession(ctx, session, command, ssh.CommandTimeoutFromSeconds(timeoutSeconds), output.add)
		output.close()
		done := CommandDone{RunID: runID, Result: result}
		if err != nil {
			done.Error = err.Error()
		}
		a.commands.mu.Lock()
		delete(a.commands.cancel, runID)
		a.commands.mu.Unlock()
		a.emitToSession(runID, eventCommandDone, done)
	}()
	return runID, nil
}

// StopCommand stops a running command. It reports whether one was running.
func (a *App) StopCommand(runID string) bool {
	a.commands.mu.Lock()
	cancel, ok := a.commands.cancel[runID]
	a.commands.mu.Unlock()
	if ok {
		cancel()
	}
	return ok
}

// outputBatcher joins output that arrives close together into one event per
// stream change, sent at most every commandFlushInterval. A character split
// between two reads waits for its other bytes, so events carry valid text.
type outputBatcher struct {
	sendMu  sync.Mutex // keeps events in the order the output came
	mu      sync.Mutex
	send    func(stream, data string)
	pending []pendingOutput
	size    int
	skipped int
	carry   map[string][]byte
	timer   *time.Timer
	closed  bool
}

type pendingOutput struct {
	stream string
	data   []byte
}

func newOutputBatcher(send func(stream, data string)) *outputBatcher {
	return &outputBatcher{send: send, carry: make(map[string][]byte)}
}

func (b *outputBatcher) add(stream string, data []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	if n := len(b.pending); n > 0 && b.pending[n-1].stream == stream {
		b.pending[n-1].data = append(b.pending[n-1].data, data...)
	} else {
		b.pending = append(b.pending, pendingOutput{stream: stream, data: append([]byte{}, data...)})
	}
	b.size += len(data)
	for b.size > maxPendingOutput && len(b.pending) > 0 {
		over := b.size - maxPendingOutput
		first := &b.pending[0]
		if len(first.data) <= over {
			b.size -= len(first.data)
			b.skipped += len(first.data)
			b.pending = b.pending[1:]
			continue
		}
		cut := over
		for cut < len(first.data) && !utf8.RuneStart(first.data[cut]) {
			cut++
		}
		first.data = first.data[cut:]
		b.size -= cut
		b.skipped += cut
	}
	if b.timer == nil {
		b.timer = time.AfterFunc(commandFlushInterval, func() { b.flush(false) })
	}
}

func (b *outputBatcher) flush(final bool) {
	b.sendMu.Lock()
	defer b.sendMu.Unlock()
	b.mu.Lock()
	pending := b.pending
	skipped := b.skipped
	b.pending, b.size, b.skipped = nil, 0, 0
	b.timer = nil
	var out []pendingOutput
	if skipped > 0 {
		out = append(out, pendingOutput{stream: "stdout", data: []byte(fmt.Sprintf("\n… %d bytes of output skipped …\n", skipped))})
	}
	for _, p := range pending {
		data := append(b.carry[p.stream], p.data...)
		cut := len(data)
		if !final {
			cut = completeUTF8(data)
		}
		b.carry[p.stream] = append([]byte{}, data[cut:]...)
		if cut > 0 {
			out = append(out, pendingOutput{stream: p.stream, data: data[:cut]})
		}
	}
	if final {
		for stream, rest := range b.carry {
			if len(rest) > 0 {
				out = append(out, pendingOutput{stream: stream, data: rest})
			}
			delete(b.carry, stream)
		}
	}
	b.mu.Unlock()
	for _, o := range out {
		b.send(o.stream, strings.ToValidUTF8(string(o.data), "\uFFFD"))
	}
}

// close sends what is left; later output is dropped.
func (b *outputBatcher) close() {
	b.mu.Lock()
	b.closed = true
	if b.timer != nil {
		b.timer.Stop()
	}
	b.mu.Unlock()
	b.flush(true)
}

// completeUTF8 returns the length of data without a character cut off at its
// end.
func completeUTF8(data []byte) int {
	for i := len(data) - 1; i >= 0 && i >= len(data)-utf8.UTFMax; i-- {
		if utf8.RuneStart(data[i]) {
			if utf8.FullRune(data[i:]) {
				return len(data)
			}
			return i
		}
	}
	return len(data)
}
