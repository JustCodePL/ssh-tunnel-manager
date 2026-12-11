package ssh

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// Limits of a command run in the Command window or through MCP.
const (
	// DefaultCommandTimeout is how long a command may run unless asked otherwise.
	DefaultCommandTimeout = 60 * time.Second
	// MaxCommandTimeout is the longest a command may run.
	MaxCommandTimeout = 10 * time.Minute
	// CommandOutputLimit is how much of each stream, stdout and stderr, is
	// kept: its beginning and its end, half each, with what is between them
	// counted but dropped.
	CommandOutputLimit = 128 << 10
	// stopGrace is how long a stopped command has to end before its session is
	// closed under it.
	stopGrace = 2 * time.Second
)

// CommandResult is what a finished command left behind.
type CommandResult struct {
	// ExitCode is nil when the command ended without one: stopped, timed out,
	// killed by a signal, or the connection dropped.
	ExitCode *int   `json:"exitCode"`
	Signal   string `json:"signal,omitempty"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	// StdoutBytes and StderrBytes count everything the command wrote.
	StdoutBytes int64 `json:"stdoutBytes"`
	StderrBytes int64 `json:"stderrBytes"`
	// StdoutOmitted and StderrOmitted count the bytes dropped from the middle.
	StdoutOmitted int64 `json:"stdoutOmitted,omitempty"`
	StderrOmitted int64 `json:"stderrOmitted,omitempty"`
	TimedOut      bool  `json:"timedOut,omitempty"`
	Stopped       bool  `json:"stopped,omitempty"`
	DurationMs    int64 `json:"durationMs"`
	// Hint explains a likely reason the command failed, such as waiting for a
	// password it can never get without a terminal.
	Hint string `json:"hint,omitempty"`
}

// OutputFunc receives the command's output as it arrives. stream is "stdout"
// or "stderr". It must not keep data after it returns.
type OutputFunc func(stream string, data []byte)

// CommandTimeoutFromSeconds converts a requested timeout in seconds, clamped
// before it is multiplied so a huge value cannot overflow.
func CommandTimeoutFromSeconds(seconds int) time.Duration {
	if seconds <= 0 {
		return DefaultCommandTimeout
	}
	if seconds > int(MaxCommandTimeout/time.Second) {
		return MaxCommandTimeout
	}
	return time.Duration(seconds) * time.Second
}

// ClampCommandTimeout returns the timeout a command gets for a requested one:
// the default for zero or less, at most MaxCommandTimeout.
func ClampCommandTimeout(requested time.Duration) time.Duration {
	if requested <= 0 {
		return DefaultCommandTimeout
	}
	if requested > MaxCommandTimeout {
		return MaxCommandTimeout
	}
	return requested
}

// RunCommandSession runs command in session, which it closes, without a
// terminal and with an empty standard input, so a command that asks for input
// gets end of file instead of waiting. It returns when the command ends, the
// timeout passes, or ctx is cancelled (Stopped). An error means the command
// could not be started.
func RunCommandSession(ctx context.Context, session *ssh.Session, command string, timeout time.Duration, onOutput OutputFunc) (CommandResult, error) {
	defer session.Close()
	timeout = ClampCommandTimeout(timeout)
	stdout := newHeadTail(CommandOutputLimit)
	stderr := newHeadTail(CommandOutputLimit)
	session.Stdout = &streamWriter{name: "stdout", buf: stdout, onOutput: onOutput}
	session.Stderr = &streamWriter{name: "stderr", buf: stderr, onOutput: onOutput}

	start := time.Now()
	if err := session.Start(command); err != nil {
		return CommandResult{}, fmt.Errorf("starting the command: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- session.Wait() }()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var result CommandResult
	var waitErr error
	select {
	case waitErr = <-done:
	case <-timer.C:
		result.TimedOut = true
		waitErr = stopSession(session, done)
	case <-ctx.Done():
		result.Stopped = true
		waitErr = stopSession(session, done)
	}
	result.DurationMs = time.Since(start).Milliseconds()

	var exitErr *ssh.ExitError
	switch {
	case waitErr == nil:
		code := 0
		result.ExitCode = &code
	case errors.As(waitErr, &exitErr):
		if exitErr.Signal() != "" {
			result.Signal = exitErr.Signal()
		} else {
			code := exitErr.ExitStatus()
			result.ExitCode = &code
		}
	}
	result.Stdout, result.StdoutBytes, result.StdoutOmitted = stdout.result()
	result.Stderr, result.StderrBytes, result.StderrOmitted = stderr.result()
	result.Hint = commandHint(result)
	return result, nil
}

// stopSession asks the command to end, then closes the session if it does
// not. OpenSSH delivers the signal only when it supports it; closing the
// channel ends the command's output either way.
func stopSession(session *ssh.Session, done <-chan error) error {
	_ = session.Signal(ssh.SIGTERM)
	select {
	case err := <-done:
		return err
	case <-time.After(stopGrace):
	}
	_ = session.Close()
	select {
	case err := <-done:
		return err
	case <-time.After(stopGrace):
		return errors.New("the session did not close")
	}
}

// inputPrompts are what a command prints when it waits for input it cannot get.
var inputPrompts = []string{
	"a terminal is required",
	"no tty present",
	"a password is required",
	"[sudo] password for",
	"password:",
	"must be run from a terminal",
	"not a tty",
	"inappropriate ioctl for device",
}

// commandHint explains a failure that is probably about input: the command runs
// without a terminal, so prompts for a password can never be answered. Only
// stderr is read, where such prompts and complaints go.
func commandHint(r CommandResult) string {
	if r.ExitCode != nil && *r.ExitCode == 0 {
		return ""
	}
	text := strings.ToLower(r.Stderr)
	for _, prompt := range inputPrompts {
		if strings.Contains(text, prompt) {
			return "The command seems to need input, such as a password, but it runs without a terminal. " +
				"Use sudo -n (or passwordless sudo for this command), or let the user run it in the app's Terminal."
		}
	}
	if r.TimedOut {
		return "The command did not finish in time. If it waits for input, it will never get any: it runs without a terminal. " +
			"Use non-interactive options (sudo -n, -y), or a longer timeout for a slow command."
	}
	return ""
}

// streamWriter collects one stream and passes it on as it arrives.
type streamWriter struct {
	name     string
	buf      *headTail
	onOutput OutputFunc
}

func (w *streamWriter) Write(p []byte) (int, error) {
	w.buf.Write(p)
	if w.onOutput != nil {
		w.onOutput(w.name, p)
	}
	return len(p), nil
}

// headTail keeps the first and the last half of limit bytes written to it.
type headTail struct {
	mu    sync.Mutex
	limit int
	head  []byte
	tail  []byte // a ring of at most limit/2 bytes, oldest at tailStart
	start int
	total int64
}

func newHeadTail(limit int) *headTail {
	return &headTail{limit: limit}
}

func (h *headTail) Write(p []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.total += int64(len(p))
	headCap := h.limit / 2
	if room := headCap - len(h.head); room > 0 {
		n := min(room, len(p))
		h.head = append(h.head, p[:n]...)
		p = p[n:]
	}
	tailCap := h.limit - headCap
	for len(p) > 0 {
		if len(h.tail) < tailCap {
			n := min(tailCap-len(h.tail), len(p))
			h.tail = append(h.tail, p[:n]...)
			p = p[n:]
			continue
		}
		// The ring is full: overwrite the oldest bytes.
		n := copy(h.tail[h.start:], p)
		h.start = (h.start + n) % tailCap
		p = p[n:]
	}
}

// result returns the kept text, the bytes written and the bytes dropped.
func (h *headTail) result() (string, int64, int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	tail := append(append([]byte{}, h.tail[h.start:]...), h.tail[:h.start]...)
	omitted := h.total - int64(len(h.head)) - int64(len(tail))
	text := string(h.head)
	if omitted > 0 {
		text += fmt.Sprintf("\n… %d bytes omitted …\n", omitted)
	}
	text += string(tail)
	return strings.ToValidUTF8(text, "�"), h.total, omitted
}
