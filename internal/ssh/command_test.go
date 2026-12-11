package ssh

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRunCommandSessionSeparatesStreamsAndExitCode(t *testing.T) {
	_, connect := fixtureClient(t)
	client := connect()
	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	streamed := map[string]string{}
	result, err := RunCommandSession(context.Background(), session, "fixture-stderr broken pipe", time.Minute, func(stream string, data []byte) {
		mu.Lock()
		streamed[stream] += string(data)
		mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.ExitCode == nil || *result.ExitCode != 3 {
		t.Errorf("exit code = %v, want 3", result.ExitCode)
	}
	if result.Stdout != "out\n" || result.Stderr != "broken pipe\n" {
		t.Errorf("stdout %q stderr %q", result.Stdout, result.Stderr)
	}
	mu.Lock()
	defer mu.Unlock()
	if streamed["stdout"] != "out\n" || streamed["stderr"] != "broken pipe\n" {
		t.Errorf("streamed %q", streamed)
	}
}

func TestRunCommandSessionHintsAtSudoWithoutATerminal(t *testing.T) {
	_, connect := fixtureClient(t)
	session, err := connect().NewSession()
	if err != nil {
		t.Fatal(err)
	}
	result, err := RunCommandSession(context.Background(), session, "sudo systemctl restart nginx", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.Hint, "sudo -n") {
		t.Errorf("hint = %q", result.Hint)
	}
}

func TestRunCommandSessionStopsAndTimesOut(t *testing.T) {
	_, connect := fixtureClient(t)
	client := connect()

	ctx, cancel := context.WithCancel(context.Background())
	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		cancel()
	}()
	result, err := RunCommandSession(ctx, session, "sleep 30", time.Minute, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Stopped || result.ExitCode != nil || result.Signal != "TERM" {
		t.Errorf("stopped result = %+v", result)
	}
	if result.DurationMs > 10_000 {
		t.Errorf("stopping took %d ms", result.DurationMs)
	}

	session, err = client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	result, err = RunCommandSession(context.Background(), session, "sleep 30", 2*time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !result.TimedOut || result.Stdout != "sleeping\n" || result.Hint == "" {
		t.Errorf("timed out result = %+v", result)
	}
}

func TestRunCommandSessionKeepsTheHeadAndTailOfLargeOutput(t *testing.T) {
	_, connect := fixtureClient(t)
	session, err := connect().NewSession()
	if err != nil {
		t.Fatal(err)
	}
	const size = 1 << 20
	result, err := RunCommandSession(context.Background(), session, "fixture-big 1048576", time.Minute, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.StdoutBytes != size || result.StdoutOmitted != size-CommandOutputLimit {
		t.Errorf("bytes %d omitted %d", result.StdoutBytes, result.StdoutOmitted)
	}
	if !strings.HasPrefix(result.Stdout, "0123456789abcdef") || !strings.HasSuffix(result.Stdout, "0123456789abcdef") ||
		!strings.Contains(result.Stdout, "bytes omitted") {
		t.Errorf("stdout does not keep both ends: %q … %q", result.Stdout[:40], result.Stdout[len(result.Stdout)-40:])
	}
}

func TestHeadTailKeepsEverythingUnderTheLimit(t *testing.T) {
	h := newHeadTail(8)
	h.Write([]byte("abc"))
	h.Write([]byte("defgh"))
	text, total, omitted := h.result()
	if text != "abcdefgh" || total != 8 || omitted != 0 {
		t.Errorf("got %q %d %d", text, total, omitted)
	}
	h.Write([]byte("ijklmn"))
	text, total, omitted = h.result()
	if total != 14 || omitted != 6 || !strings.HasPrefix(text, "abcd") || !strings.HasSuffix(text, "klmn") {
		t.Errorf("got %q %d %d", text, total, omitted)
	}
}

func TestClampCommandTimeout(t *testing.T) {
	if ClampCommandTimeout(0) != DefaultCommandTimeout || ClampCommandTimeout(time.Hour) != MaxCommandTimeout ||
		ClampCommandTimeout(5*time.Second) != 5*time.Second {
		t.Error("timeouts are not clamped")
	}
}
