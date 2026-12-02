package main

import (
	"bytes"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"ssh-tunnel-manager/internal/config"
	"ssh-tunnel-manager/internal/e2efixture"
	"ssh-tunnel-manager/internal/ssh"
)

// statsHost is an App connected to the fake SSH server.
type statsHost struct {
	app       *App
	server    *e2efixture.Server
	mu        sync.Mutex
	connected int
	log       *syncBuffer
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// connectStatsHost starts the fake server reporting osName and connects an
// App to it as tunnel "demo". The default logger writes to h.log meanwhile,
// so tests using it must not run in parallel.
func connectStatsHost(t *testing.T, osName string, failing ...string) *statsHost {
	t.Helper()
	setup, err := e2efixture.PrepareHome(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	server, err := e2efixture.New(setup.FilesDir, setup.Signer.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	server.SetOS(osName)
	for _, f := range failing {
		server.FailCommands(f)
	}

	h := &statsHost{server: server, log: &syncBuffer{}}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(h.log, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	h.app = &App{logBuf: make(map[string][]config.LogEntry)}
	h.app.manager = ssh.NewManager(func(event ssh.StatusEvent) {
		h.app.forgetHostStats(event.TunnelID)
		if event.Status == config.StatusConnected {
			h.mu.Lock()
			h.connected++
			h.mu.Unlock()
		}
	}, nil)
	h.app.manager.WithAgentDialer(nil) // never the user's own agent
	h.app.manager.WithHostKeyCheck(func(string, string, gossh.PublicKey) error { return nil })
	cfg := config.TunnelConfig{ID: "demo", Name: "demo", Host: "127.0.0.1", Port: server.Port, User: "demo", KeyPath: setup.KeyPath}
	if err := h.app.manager.Connect(cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.app.manager.DisconnectAll)
	h.waitForConnections(t, 1)
	return h
}

func (h *statsHost) waitForConnections(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		h.mu.Lock()
		done := h.connected >= n
		h.mu.Unlock()
		if done {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("connection %d not made in time", n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// warnings counts the warnings logged about tunnel "demo".
func (h *statsHost) warnings() int {
	n := 0
	for _, line := range strings.Split(h.log.String(), "\n") {
		if strings.Contains(line, "level=WARN") && strings.Contains(line, "tunnel=demo") {
			n++
		}
	}
	return n
}

// ran counts the commands run so far that contain fragment.
func (h *statsHost) ran(fragment string) int {
	n := 0
	for _, c := range h.server.Commands() {
		if strings.Contains(c, fragment) {
			n++
		}
	}
	return n
}

func TestServerStatsOnLinuxReadProc(t *testing.T) {
	h := connectStatsHost(t, "Linux")
	first, err := h.app.GetServerStats("demo")
	if err != nil {
		t.Fatal(err)
	}
	if first.HasCPU || first.MemTotal != 8000000*1024 || first.MemUsed != 3000000*1024 {
		t.Fatalf("first poll = %+v", first)
	}
	second, err := h.app.GetServerStats("demo")
	if err != nil || !second.HasCPU {
		t.Fatalf("second poll = %+v, %v; want CPU from the delta", second, err)
	}
	if h.ran("uname -s") != 1 || h.ran("/proc/stat") != 2 {
		t.Fatalf("commands = %q", h.server.Commands())
	}
	processes, err := h.app.GetProcessStats("demo")
	if err != nil || processes.UnsupportedOS != "" || len(processes.Processes) != 4 {
		t.Fatalf("process stats = %+v, %v", processes, err)
	}
}

func TestServerStatsOnMacOSUseItsOwnCommands(t *testing.T) {
	h := connectStatsHost(t, "Darwin")
	for range 2 {
		s, err := h.app.GetServerStats("demo")
		if err != nil {
			t.Fatal(err)
		}
		const total = 17179869184
		if s.MemTotal != total || s.MemUsed != total-(50000+200000+12144)*16384 {
			t.Fatalf("memory = %+v", s)
		}
		if !s.HasCPU || s.CPUPercent != 25 {
			t.Fatalf("CPU = %+v", s)
		}
	}
	processes, err := h.app.GetProcessStats("demo")
	if err != nil || processes.UnsupportedOS != "macOS" {
		t.Fatalf("process stats = %+v, %v", processes, err)
	}
	if h.ran("/proc/") != 0 || h.ran("uname -s") != 1 || h.ran("vm_stat") != 2 {
		t.Fatalf("commands = %q", h.server.Commands())
	}
	if h.warnings() != 0 {
		t.Fatalf("log = %s", h.log)
	}
}

func TestServerStatsOnAnotherOSAreOffWithoutErrors(t *testing.T) {
	for _, tc := range []struct{ os, label string }{{"FreeBSD", "FreeBSD"}, {"", "an unknown system"}} {
		t.Run(tc.label, func(t *testing.T) {
			h := connectStatsHost(t, tc.os)
			for range 3 {
				s, err := h.app.GetServerStats("demo")
				if err != nil || s.HasCPU || s.MemTotal != 0 {
					t.Fatalf("stats = %+v, %v; want none and no error", s, err)
				}
			}
			processes, err := h.app.GetProcessStats("demo")
			if err != nil || processes.UnsupportedOS != tc.label {
				t.Fatalf("process stats = %+v, %v", processes, err)
			}
			// uname runs once; when it fails, /proc is probed once.
			want := []string{"uname -s"}
			if tc.os == "" {
				want = append(want, procProbeCommand)
			}
			if got := h.server.Commands(); !slices.Equal(got, want) {
				t.Fatalf("commands = %q; want %q", got, want)
			}
			if n := strings.Count(h.log.String(), "stats are not available for this server\" tunnel=demo"); n != 1 {
				t.Fatalf("logged %d times:\n%s", n, h.log)
			}
		})
	}
}

func TestFailingStatsCommandIsLoggedOncePerConnection(t *testing.T) {
	h := connectStatsHost(t, "Linux", "/proc/stat")
	for range 3 {
		s, err := h.app.GetServerStats("demo")
		if err != nil || s.MemTotal != 0 {
			t.Fatalf("stats = %+v, %v; want none and no error", s, err)
		}
	}
	// Each poll tries again, so a passing hiccup does not hide the stats.
	if h.ran("/proc/stat") != 3 {
		t.Fatalf("commands = %q; want the stats command on every poll", h.server.Commands())
	}
	if n := h.warnings(); n != 1 {
		t.Fatalf("logged %d warnings:\n%s", n, h.log)
	}

	// A new connection tries again.
	h.server.DropConnections()
	h.waitForConnections(t, 2)
	if _, err := h.app.GetServerStats("demo"); err != nil {
		t.Fatal(err)
	}
	if h.ran("uname -s") != 2 || h.ran("/proc/stat") != 4 {
		t.Fatalf("commands = %q", h.server.Commands())
	}
	if n := h.warnings(); n != 2 {
		t.Fatalf("a new connection should log its failure once: %d warnings\n%s", n, h.log)
	}
}

func TestServerStatsIgnoreWhatTheShellPrintsFirst(t *testing.T) {
	for _, osName := range []string{"Linux", "Darwin"} {
		t.Run(osName, func(t *testing.T) {
			h := connectStatsHost(t, osName)
			h.server.SetBanner("Welcome!\n---\nbash: warning: setlocale: LC_ALL: cannot change locale (pl_PL.UTF-8)\n")
			for range 2 { // the second Linux poll has CPU
				s, err := h.app.GetServerStats("demo")
				if err != nil || s.MemTotal == 0 {
					t.Fatalf("stats = %+v, %v", s, err)
				}
			}
			s, err := h.app.GetServerStats("demo")
			if err != nil || !s.HasCPU {
				t.Fatalf("stats = %+v, %v; want CPU", s, err)
			}
		})
	}
}

func TestStatsCommandsFollowTheServerOS(t *testing.T) {
	for osName, want := range map[string]bool{"Linux": true, "CYGWIN_NT-10.0-19045": true, "MSYS_NT-10.0": true, "MINGW64_NT-10.0": true, "Darwin": false, "FreeBSD": false, "": false} {
		if hasProc(osName) != want {
			t.Errorf("hasProc(%q) = %v", osName, !want)
		}
	}
	if osLabel("Darwin") != "macOS" || osLabel("") != "an unknown system" || osLabel("FreeBSD") != "FreeBSD" {
		t.Error("osLabel")
	}
}

func TestLinuxServerWithoutUnameKeepsItsStats(t *testing.T) {
	h := connectStatsHost(t, "Linux", "uname -s")
	for range 2 {
		if _, err := h.app.GetServerStats("demo"); err != nil {
			t.Fatal(err)
		}
	}
	s, err := h.app.GetServerStats("demo")
	if err != nil || !s.HasCPU || s.MemTotal != 8000000*1024 {
		t.Fatalf("stats = %+v, %v; want /proc stats as before uname was checked", s, err)
	}
	processes, err := h.app.GetProcessStats("demo")
	if err != nil || processes.UnsupportedOS != "" || len(processes.Processes) != 4 {
		t.Fatalf("process stats = %+v, %v", processes, err)
	}
	mounts, err := h.app.GetDiskUsage("demo")
	if err != nil || len(mounts) != 2 || mounts[0].Total != 100000000000 {
		t.Fatalf("disk = %+v, %v", mounts, err)
	}
	if !h.app.monitorWorks("demo") {
		t.Error("the htop button should stay on a server with /proc")
	}
	if h.ran("uname -s") != 1 || h.ran(procProbeCommand) != 1 || h.ran("df -P -k") != 0 {
		t.Fatalf("commands = %q", h.server.Commands())
	}
	if h.warnings() != 0 {
		t.Fatalf("log = %s", h.log)
	}
}

func TestDiskOnMacOSUsesPosixDf(t *testing.T) {
	h := connectStatsHost(t, "Darwin")
	mounts, err := h.app.GetDiskUsage("demo")
	if err != nil {
		t.Fatal(err)
	}
	var points []string
	for _, m := range mounts {
		points = append(points, m.MountPoint)
	}
	if want := []string{"/", "/System/Volumes/Data", "/Volumes/Backup Disk"}; !slices.Equal(points, want) {
		t.Fatalf("mount points = %q, want %q", points, want)
	}
	if root := mounts[0]; root.Total != 971350180*1024 || root.Used != 9632112*1024 || root.Avail != 586130036*1024 {
		t.Fatalf("root = %+v; want 1024-byte blocks as bytes", root)
	}
	if h.ran("df -P -B1") != 0 || h.ran("df -P -k") != 1 {
		t.Fatalf("commands = %q", h.server.Commands())
	}
	if h.app.monitorWorks("demo") {
		t.Error("the htop button opens the /proc monitor, so it must stay hidden on macOS")
	}
}

func TestDiskOnLinuxFallsBackToPosixDf(t *testing.T) {
	h := connectStatsHost(t, "Linux", "-B1") // BusyBox df without -B
	mounts, err := h.app.GetDiskUsage("demo")
	if err != nil || len(mounts) != 2 {
		t.Fatalf("disk = %+v, %v", mounts, err)
	}
	if h.ran("df -P -B1") != 1 || h.ran("df -P -k") != 1 {
		t.Fatalf("commands = %q", h.server.Commands())
	}
	// The form that worked is remembered for the connection.
	if _, err := h.app.GetDiskUsage("demo"); err != nil {
		t.Fatal(err)
	}
	if h.ran("df -P -B1") != 1 || h.ran("df -P -k") != 2 {
		t.Fatalf("commands = %q", h.server.Commands())
	}
}

func TestDiskWithoutAKnownDfSaysSo(t *testing.T) {
	for _, osName := range []string{"FreeBSD", ""} {
		t.Run(osName, func(t *testing.T) {
			h := connectStatsHost(t, osName)
			_, err := h.app.GetDiskUsage("demo")
			if !errors.Is(err, errDfUnsupported) || !strings.Contains(err.Error(), osLabel(osName)) {
				t.Fatalf("error = %v; want the unsupported-df message", err)
			}
		})
	}
}

func TestDeletedTunnelForgetsItsHostStats(t *testing.T) {
	app := newTestApp(t, demoTunnel("web", ""))
	id := app.GetTunnels()[0].ID
	app.hostStatsFor(id)
	if err := app.DeleteTunnel(id); err != nil {
		t.Fatal(err)
	}
	app.statsMu.Lock()
	defer app.statsMu.Unlock()
	if _, ok := app.hostStats[id]; ok {
		t.Fatal("the host stats state outlived its tunnel")
	}
}
