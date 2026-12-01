package main

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"ssh-tunnel-manager/internal/ssh"
	"ssh-tunnel-manager/internal/sysstats"
)

const (
	linuxStatsCommand = "cat /proc/stat; echo ---; cat /proc/meminfo"
	// The status is that of the last command, so a top without a CPU line
	// does not throw away the memory; an empty result counts as a failure.
	darwinStatsCommand = "sysctl -n hw.memsize; echo ---; vm_stat; echo ---; " +
		"env LC_ALL=C top -l 2 -n 0 -s 1 | grep '^CPU usage'; true"
	processStatsCommand = `cat /proc/stat; echo @@@; sleep 0.6; cat /proc/stat; echo @@@; ` +
		`cat /proc/meminfo; echo @@@; cat /proc/loadavg; echo @@@; cat /proc/uptime; echo @@@; ` +
		`LANG=C ps -eo pid,user:32,pcpu,pmem,comm --sort=-pcpu 2>/dev/null | head -n 41`
)

// errNoStats is a stats command that ran but printed nothing usable.
var errNoStats = errors.New("the stats command printed no stats")

// hostStatsState is what the stats know about one connection to a tunnel's
// server. A status change replaces it, so each connection detects the OS
// again and a failure is logged once per connection, not on every poll.
type hostStatsState struct {
	osKnown bool
	os      string // `uname -s`; "" when uname failed
	// problemLogged is set once a stats problem has been logged.
	problemLogged bool
	lastCPU       sysstats.CPUSample
}

// forgetHostStats drops what the stats knew about a tunnel's connection.
func (a *App) forgetHostStats(tunnelID string) {
	a.statsMu.Lock()
	defer a.statsMu.Unlock()
	delete(a.hostStats, tunnelID)
}

// hostStatsFor returns the state of a tunnel's current connection.
func (a *App) hostStatsFor(tunnelID string) *hostStatsState {
	a.statsMu.Lock()
	defer a.statsMu.Unlock()
	if a.hostStats == nil {
		a.hostStats = make(map[string]*hostStatsState)
	}
	st := a.hostStats[tunnelID]
	if st == nil {
		st = &hostStatsState{}
		a.hostStats[tunnelID] = st
	}
	return st
}

// remoteOS returns the server's `uname -s`, run once per connection. A server
// where uname fails gets "", which no stats command supports. An error means
// the command could not run (no connection, timeout) and is not remembered.
func (a *App) remoteOS(tunnelID string, st *hostStatsState) (string, error) {
	a.statsMu.Lock()
	known, osName := st.osKnown, st.os
	a.statsMu.Unlock()
	if known {
		return osName, nil
	}
	out, err := a.runRemote(tunnelID, "uname -s")
	if err != nil && !ssh.IsCommandFailure(err) {
		return "", err
	}
	if err == nil {
		// Shell start-up files may print before uname: its line is the last.
		osName = sysstats.LastLine(out)
	}
	a.statsMu.Lock()
	st.osKnown, st.os = true, osName
	a.statsMu.Unlock()
	return osName, nil
}

// osLabel names a server OS for messages.
func osLabel(osName string) string {
	switch osName {
	case "":
		return "an unknown system"
	case "Darwin":
		return "macOS"
	}
	return osName
}

// hasProc reports whether a server OS has Linux's /proc: Linux itself, and
// Cygwin and MSYS2 on Windows, which are served as before on a best-effort
// basis (their /proc and ps differ in details).
func hasProc(osName string) bool {
	if osName == "Linux" {
		return true
	}
	for _, prefix := range []string{"CYGWIN_NT", "MSYS_NT", "MINGW"} {
		if strings.HasPrefix(osName, prefix) {
			return true
		}
	}
	return false
}

// GetServerStats returns a CPU/RAM snapshot for a connected tunnel's remote
// host. Linux servers are read from /proc, where CPU percentage is derived
// from the delta against the previous poll, so the first call after
// connecting reports HasCPU=false. macOS servers are read with sysctl, vm_stat
// and top. Any other server gets an empty snapshot (no stats) without a
// command being run. A stats command that fails also gives an empty snapshot
// and is tried again on the next poll; it is logged once per connection, so
// a server that never answers does not fill the log.
func (a *App) GetServerStats(tunnelID string) (sysstats.ServerStats, error) {
	st := a.hostStatsFor(tunnelID)
	osName, err := a.remoteOS(tunnelID, st)
	if err != nil {
		return sysstats.ServerStats{}, err
	}

	var stats sysstats.ServerStats
	switch {
	case hasProc(osName):
		stats, err = a.linuxServerStats(tunnelID, st)
	case osName == "Darwin":
		var out string
		out, err = a.runRemote(tunnelID, darwinStatsCommand)
		stats = sysstats.ParseDarwinStats(out)
		if err == nil && stats.MemTotal == 0 && !stats.HasCPU {
			err = errNoStats
		}
	default:
		if a.firstStatsProblem(st) {
			slog.Info("CPU and RAM stats are not available for this server", "tunnel", tunnelID, "os", osLabel(osName))
		}
		return sysstats.ServerStats{}, nil
	}
	if err != nil {
		if !ssh.IsCommandFailure(err) && !errors.Is(err, errNoStats) {
			return sysstats.ServerStats{}, err
		}
		if a.firstStatsProblem(st) {
			slog.Warn("CPU and RAM stats could not be read from the server; further failures on this connection are not logged",
				"tunnel", tunnelID, "os", osName, "error", err)
		}
		return sysstats.ServerStats{}, nil
	}
	return stats, nil
}

// firstStatsProblem reports whether this is the connection's first stats
// problem, which is the only one logged.
func (a *App) firstStatsProblem(st *hostStatsState) bool {
	a.statsMu.Lock()
	defer a.statsMu.Unlock()
	first := !st.problemLogged
	st.problemLogged = true
	return first
}

// linuxServerStats reads /proc/stat and /proc/meminfo.
func (a *App) linuxServerStats(tunnelID string, st *hostStatsState) (sysstats.ServerStats, error) {
	out, err := a.runRemote(tunnelID, linuxStatsCommand)
	if err != nil {
		return sysstats.ServerStats{}, err
	}

	// Split at the last separator: shell start-up output before the command
	// may hold a "---" of its own, /proc/meminfo never does.
	statPart, memPart := out, ""
	if i := strings.LastIndex(out, "---"); i >= 0 {
		statPart, memPart = out[:i], out[i+len("---"):]
	}
	cur := sysstats.ParseCPUSample(statPart)
	totalKB, availKB := sysstats.ParseMeminfo(memPart)

	a.statsMu.Lock()
	prev := st.lastCPU
	st.lastCPU = cur
	a.statsMu.Unlock()

	stats := sysstats.ServerStats{
		MemTotal: totalKB * 1024,
		MemUsed:  (totalKB - availKB) * 1024,
	}
	if prev.Valid() && cur.Valid() {
		stats.CPUPercent = sysstats.CPUPercent(prev, cur)
		stats.HasCPU = true
	}
	return stats, nil
}

// GetProcessStats returns an htop-like snapshot (per-core CPU, memory/swap,
// load, uptime, top processes) for a connected tunnel's host. CPU percentages
// come from two /proc/stat reads taken 0.6s apart within the same command, so
// the values are accurate on the first call. The monitor needs /proc: for any
// other server it returns only UnsupportedOS, without running the command.
func (a *App) GetProcessStats(tunnelID string) (sysstats.ProcessStats, error) {
	osName, err := a.remoteOS(tunnelID, a.hostStatsFor(tunnelID))
	if err != nil {
		return sysstats.ProcessStats{}, err
	}
	if !hasProc(osName) {
		return sysstats.ProcessStats{
			Cores:         []sysstats.CPUCore{},
			Processes:     []sysstats.ProcessInfo{},
			UnsupportedOS: osLabel(osName),
		}, nil
	}
	out, err := a.runRemote(tunnelID, processStatsCommand)
	if err != nil {
		return sysstats.ProcessStats{}, err
	}
	parts := strings.Split(out, "@@@")
	if len(parts) < 6 {
		return sysstats.ProcessStats{}, fmt.Errorf("unexpected monitor output (got %d sections)", len(parts))
	}
	return sysstats.BuildProcessStats(parts[0], parts[1], parts[2], parts[3], parts[4], parts[5]), nil
}
