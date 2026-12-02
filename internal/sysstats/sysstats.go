// Package sysstats parses remote-host resource data (CPU, memory, disk,
// docker, host capabilities) gathered by running standard commands over SSH.
// All functions here are pure string parsers so they can be unit-tested
// without a live connection.
package sysstats

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"
)

// CPUSample is a single reading of cumulative CPU time from /proc/stat.
// Idle and Total are jiffies; CPU usage is derived from the delta between two
// samples.
type CPUSample struct {
	Idle  uint64 `json:"idle"`
	Total uint64 `json:"total"`
}

// Valid reports whether the sample holds usable data.
func (s CPUSample) Valid() bool { return s.Total > 0 }

// ServerStats is the at-a-glance resource snapshot shown in the inline widget.
type ServerStats struct {
	CPUPercent float64 `json:"cpuPercent"`
	MemTotal   uint64  `json:"memTotal"` // bytes
	MemUsed    uint64  `json:"memUsed"`  // bytes
	// HasCPU is false when a previous CPU sample was unavailable, so the
	// frontend can show "--" instead of a misleading 0%.
	HasCPU bool `json:"hasCPU"`
}

// DiskMount is one filesystem row from df.
type DiskMount struct {
	Filesystem string  `json:"filesystem"`
	Total      uint64  `json:"total"` // bytes
	Used       uint64  `json:"used"`  // bytes
	Avail      uint64  `json:"avail"` // bytes
	UsePercent float64 `json:"usePercent"`
	MountPoint string  `json:"mountPoint"`
}

// DockerContainer is one row from `docker ps`, optionally enriched with live
// usage from `docker stats` (running containers only; empty otherwise).
type DockerContainer struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Image  string `json:"image"`
	Status string `json:"status"`
	State  string `json:"state"`
	Ports  string `json:"ports"`

	CPUPercent string `json:"cpuPercent"`
	MemPercent string `json:"memPercent"`
	MemUsage   string `json:"memUsage"`
}

// Capabilities reports which optional tools are available on the remote host.
type Capabilities struct {
	Docker bool   `json:"docker"`
	Htop   bool   `json:"htop"`
	RDP    bool   `json:"rdp"` // an RDP server answers on the host's loopback
	VNC    bool   `json:"vnc"` // a VNC server answers on the host's loopback
	OS     string `json:"os"`  // uname -s, e.g. "Linux", "Darwin"
}

// ParseCPUSample extracts the aggregate CPU sample from /proc/stat. It reads
// the first line beginning with "cpu " (the all-cores aggregate). The returned
// sample is zero-valued (and !Valid) if no such line is found.
func ParseCPUSample(procStat string) CPUSample {
	for _, line := range strings.Split(procStat, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 || fields[0] != "cpu" {
			continue
		}
		var total, idle uint64
		for i, f := range fields[1:] {
			v, err := strconv.ParseUint(f, 10, 64)
			if err != nil {
				continue
			}
			total += v
			// Field index 3 is idle, 4 is iowait (both counted as "not busy").
			if i == 3 || i == 4 {
				idle += v
			}
		}
		return CPUSample{Idle: idle, Total: total}
	}
	return CPUSample{}
}

// CPUPercent computes busy CPU percentage from two samples. It is independent
// of the sampling interval. Returns 0 if the samples don't form a positive
// delta (e.g. first poll, or counters reset).
func CPUPercent(prev, cur CPUSample) float64 {
	if !prev.Valid() || !cur.Valid() {
		return 0
	}
	totalDelta := float64(cur.Total) - float64(prev.Total)
	idleDelta := float64(cur.Idle) - float64(prev.Idle)
	if totalDelta <= 0 {
		return 0
	}
	pct := (totalDelta - idleDelta) / totalDelta * 100
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
}

// ParseMeminfo extracts MemTotal and MemAvailable (in kB) from /proc/meminfo.
func ParseMeminfo(s string) (totalKB, availKB uint64) {
	for _, line := range strings.Split(s, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		v, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			totalKB = v
		case "MemAvailable:":
			availKB = v
		}
	}
	return totalKB, availKB
}

// ParseDarwinStats builds a snapshot from the output of the macOS stats
// command: `sysctl -n hw.memsize`, `vm_stat` and the "CPU usage" lines of
// `top -l 2`, separated by "---" lines. Memory counts free, inactive and
// speculative pages as available, as Linux's MemAvailable does. CPU usage
// comes from the last "CPU usage" line: top's first sample covers only its own
// start-up, so the command takes two.
func ParseDarwinStats(s string) ServerStats {
	// The sections are counted from the end: shell start-up output before
	// the command may hold a "---" of its own.
	parts := strings.Split(s, "---")
	for len(parts) < 3 {
		parts = append([]string{""}, parts...)
	}
	parts = parts[len(parts)-3:]
	var stats ServerStats
	total, _ := strconv.ParseUint(LastLine(parts[0]), 10, 64)
	// Without vm_stat's figures the memory is unknown, not all used.
	if avail, ok := darwinAvailableMemory(parts[1]); ok && total > 0 {
		stats.MemTotal = total
		if total > avail {
			stats.MemUsed = total - avail
		}
	}
	stats.CPUPercent, stats.HasCPU = darwinCPUPercent(parts[2])
	return stats
}

// LastLine returns the last non-empty line of s, trimmed. Commands run over
// SSH print after anything the server's shell start-up files print.
func LastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// darwinAvailableMemory returns the free, inactive and speculative memory in
// vm_stat output, in bytes, and whether the output held the page size and
// page counts.
func darwinAvailableMemory(vmStat string) (uint64, bool) {
	var pageSize, pages uint64
	found := false
	for _, line := range strings.Split(vmStat, "\n") {
		if _, after, ok := strings.Cut(line, "page size of "); ok {
			if f := strings.Fields(after); len(f) > 0 {
				pageSize, _ = strconv.ParseUint(f[0], 10, 64)
			}
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(key) {
		case "Pages free", "Pages inactive", "Pages speculative":
			n, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(value), "."), 10, 64)
			if err == nil {
				pages += n
				found = true
			}
		}
	}
	return pages * pageSize, found && pageSize > 0
}

// darwinCPUPercent reads the busy percentage from the last line like
// "CPU usage: 12.50% user, 12.50% sys, 75.00% idle".
func darwinCPUPercent(top string) (float64, bool) {
	lines := strings.Split(strings.TrimSpace(top), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		_, usage, ok := strings.Cut(lines[i], "CPU usage:")
		if !ok {
			continue
		}
		for _, part := range strings.Split(usage, ",") {
			value, ok := strings.CutSuffix(strings.TrimSpace(part), "% idle")
			if !ok {
				continue
			}
			idle, err := strconv.ParseFloat(value, 64)
			if err != nil {
				return 0, false
			}
			return min(max(100-idle, 0), 100), true
		}
		return 0, false
	}
	return 0, false
}

// ParseDf parses the output of `df -P -B1` (POSIX format, sizes in bytes).
// The header line and pseudo filesystems (tmpfs, devtmpfs, overlay, etc.) are
// skipped so the list reflects real storage.
func ParseDf(s string) []DiskMount {
	return ParseDfBlocks(s, 1)
}

// ParseDfBlocks parses POSIX `df -P` output whose sizes are in blocks of
// blockSize bytes: 1 for GNU `df -P -B1`, 1024 for `df -P -k`, which BSD df
// on macOS also accepts. A line is read from its capacity column ("NN%")
// backwards, so a filesystem name with spaces (macOS's "map auto_home") and a
// mount point with spaces both parse. Lines up to the header, lines that do
// not parse, pseudo filesystems and macOS's system helper volumes are skipped.
func ParseDfBlocks(s string, blockSize uint64) []DiskMount {
	var mounts []DiskMount
	for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[0] == "Filesystem" {
			// The header: what a shell start-up file printed before it is
			// not df's output, even when it looks like a mount line.
			mounts = nil
			continue
		}
		m, ok := parseDfLine(fields, blockSize)
		if !ok || isPseudoFS(m.Filesystem) || isMacHelperVolume(m.MountPoint) {
			continue
		}
		mounts = append(mounts, m)
	}
	return mounts
}

// parseDfLine reads one `df -P` line: filesystem (possibly several fields),
// total, used, available, capacity, mount point (possibly several fields).
func parseDfLine(fields []string, blockSize uint64) (DiskMount, bool) {
	for i := 4; i < len(fields)-1; i++ {
		// GNU df prints "-" as the capacity of a filesystem with no blocks.
		if !strings.HasSuffix(fields[i], "%") && fields[i] != "-" {
			continue
		}
		var sizes [3]uint64
		ok := true
		for j := range sizes {
			v, err := strconv.ParseUint(fields[i-3+j], 10, 64)
			if err != nil {
				ok = false
				break
			}
			sizes[j] = v * blockSize
		}
		if !ok {
			continue
		}
		total, used, avail := sizes[0], sizes[1], sizes[2]
		// Recompute the percentage from the sizes for accuracy when possible.
		pct := parsePercent(fields[i])
		if total > 0 {
			pct = float64(used) / float64(total) * 100
		}
		return DiskMount{
			Filesystem: strings.Join(fields[:i-3], " "),
			Total:      total,
			Used:       used,
			Avail:      avail,
			UsePercent: pct,
			MountPoint: strings.Join(fields[i+1:], " "),
		}, true
	}
	return DiskMount{}, false
}

// isMacHelperVolume reports whether a mount point is one of the APFS volumes
// macOS mounts for itself (VM swap, Preboot, Update...). They share the
// container of "/" and "/System/Volumes/Data", which stay listed, so showing
// them would repeat the same free space without telling the user anything.
func isMacHelperVolume(mountPoint string) bool {
	rest, ok := strings.CutPrefix(mountPoint, "/System/Volumes/")
	return ok && rest != "Data" && !strings.Contains(rest, "/")
}

func isPseudoFS(fs string) bool {
	switch fs {
	case "tmpfs", "devtmpfs", "overlay", "shm", "udev", "none", "cgroup", "cgroup2", "squashfs", "devfs":
		return true
	}
	// macOS automounter maps ("map auto_home", "map -hosts").
	if strings.HasPrefix(fs, "map ") {
		return true
	}
	// Kernel/virtual filesystems exposed by df on some systems.
	if strings.HasPrefix(fs, "/dev/loop") {
		return true
	}
	return false
}

func parsePercent(s string) float64 {
	s = strings.TrimSuffix(strings.TrimSpace(s), "%")
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return v
}

// dockerPSLine mirrors the JSON emitted by `docker ps --format '{{json .}}'`.
type dockerPSLine struct {
	ID     string `json:"ID"`
	Names  string `json:"Names"`
	Image  string `json:"Image"`
	Status string `json:"Status"`
	State  string `json:"State"`
	Ports  string `json:"Ports"`
}

// ParseDockerPs parses the newline-delimited JSON output of
// `docker ps -a --format '{{json .}}'`. Lines that don't parse are skipped.
func ParseDockerPs(s string) []DockerContainer {
	var out []DockerContainer
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var d dockerPSLine
		if err := json.Unmarshal([]byte(line), &d); err != nil {
			continue
		}
		out = append(out, DockerContainer{
			ID:     d.ID,
			Name:   d.Names,
			Image:  d.Image,
			Status: d.Status,
			State:  d.State,
			Ports:  d.Ports,
		})
	}
	return out
}

// DockerPortMapping is one published-port binding from `docker inspect`.
type DockerPortMapping struct {
	ContainerPort string `json:"containerPort"` // e.g. "80/tcp"
	HostIP        string `json:"hostIp"`
	HostPort      string `json:"hostPort"`
}

// DockerMount is one bind/volume mount from `docker inspect`.
type DockerMount struct {
	Type        string `json:"type"`
	Source      string `json:"source"`
	Destination string `json:"destination"`
	Mode        string `json:"mode"`
}

// DockerContainerDetails is the expanded view of a single container, combining
// `docker inspect` metadata with optional live `docker stats` usage.
type DockerContainerDetails struct {
	ID           string              `json:"id"`
	Name         string              `json:"name"`
	Image        string              `json:"image"`
	State        string              `json:"state"`
	Status       string              `json:"status"`
	Created      string              `json:"created"`
	Command      string              `json:"command"`
	RestartCount int                 `json:"restartCount"`
	Ports        []DockerPortMapping `json:"ports"`
	Mounts       []DockerMount       `json:"mounts"`
	Networks     []string            `json:"networks"`
	Env          []string            `json:"env"`

	// Usage fields are populated from `docker stats` (running containers only).
	HasStats   bool   `json:"hasStats"`
	CPUPercent string `json:"cpuPercent"`
	MemUsage   string `json:"memUsage"`
	MemPercent string `json:"memPercent"`
	NetIO      string `json:"netIO"`
	BlockIO    string `json:"blockIO"`
	PIDs       string `json:"pids"`
}

// dockerInspectLine mirrors the subset of `docker inspect --format '{{json .}}'`
// output that we surface in the detail view.
type dockerInspectLine struct {
	ID           string   `json:"Id"`
	Name         string   `json:"Name"`
	Created      string   `json:"Created"`
	RestartCount int      `json:"RestartCount"`
	Path         string   `json:"Path"`
	Args         []string `json:"Args"`
	State        struct {
		Status string `json:"Status"`
		Health *struct {
			Status string `json:"Status"`
		} `json:"Health"`
	} `json:"State"`
	Config struct {
		Image string   `json:"Image"`
		Env   []string `json:"Env"`
		Cmd   []string `json:"Cmd"`
	} `json:"Config"`
	NetworkSettings struct {
		Ports map[string][]struct {
			HostIP   string `json:"HostIp"`
			HostPort string `json:"HostPort"`
		} `json:"Ports"`
		Networks map[string]json.RawMessage `json:"Networks"`
	} `json:"NetworkSettings"`
	Mounts []struct {
		Type        string `json:"Type"`
		Source      string `json:"Source"`
		Destination string `json:"Destination"`
		Mode        string `json:"Mode"`
	} `json:"Mounts"`
}

// dockerStatsLine mirrors `docker stats --no-stream --format '{{json .}}'`.
type dockerStatsLine struct {
	Name     string `json:"Name"`
	CPUPerc  string `json:"CPUPerc"`
	MemUsage string `json:"MemUsage"`
	MemPerc  string `json:"MemPerc"`
	NetIO    string `json:"NetIO"`
	BlockIO  string `json:"BlockIO"`
	PIDs     string `json:"PIDs"`
}

// MergeDockerStats parses the multi-line output of
// `docker stats --no-stream --format '{{json .}}'` and fills CPU/mem usage into
// the matching containers (matched by name). Containers without a stats line
// (e.g. stopped) are left unchanged.
func MergeDockerStats(containers []DockerContainer, statsOutput string) {
	byName := make(map[string]dockerStatsLine)
	for _, line := range strings.Split(statsOutput, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var st dockerStatsLine
		if err := json.Unmarshal([]byte(line), &st); err != nil {
			continue
		}
		if st.Name != "" {
			byName[st.Name] = st
		}
	}
	for i := range containers {
		if st, ok := byName[containers[i].Name]; ok {
			containers[i].CPUPercent = st.CPUPerc
			containers[i].MemPercent = st.MemPerc
			containers[i].MemUsage = st.MemUsage
		}
	}
}

// ParseDockerInspect parses a single-object `docker inspect --format '{{json .}}'`
// payload into details. Port mappings, mounts, networks and the launch command
// are extracted; usage fields are left zero (populated separately from stats).
// Returns ok=false if the payload doesn't parse.
func ParseDockerInspect(s string) (DockerContainerDetails, bool) {
	var d dockerInspectLine
	if err := json.Unmarshal([]byte(strings.TrimSpace(s)), &d); err != nil {
		return DockerContainerDetails{}, false
	}

	det := DockerContainerDetails{
		ID:           d.ID,
		Name:         strings.TrimPrefix(d.Name, "/"),
		Image:        d.Config.Image,
		State:        d.State.Status,
		Created:      d.Created,
		RestartCount: d.RestartCount,
		Command:      strings.TrimSpace(d.Path + " " + strings.Join(d.Args, " ")),
	}

	for cport, bindings := range d.NetworkSettings.Ports {
		if len(bindings) == 0 {
			// Exposed but unpublished port.
			det.Ports = append(det.Ports, DockerPortMapping{ContainerPort: cport})
			continue
		}
		for _, b := range bindings {
			det.Ports = append(det.Ports, DockerPortMapping{
				ContainerPort: cport,
				HostIP:        b.HostIP,
				HostPort:      b.HostPort,
			})
		}
	}
	sort.Slice(det.Ports, func(i, j int) bool {
		return det.Ports[i].ContainerPort < det.Ports[j].ContainerPort
	})

	for _, m := range d.Mounts {
		det.Mounts = append(det.Mounts, DockerMount{
			Type:        m.Type,
			Source:      m.Source,
			Destination: m.Destination,
			Mode:        m.Mode,
		})
	}

	for name := range d.NetworkSettings.Networks {
		det.Networks = append(det.Networks, name)
	}
	sort.Strings(det.Networks)

	det.Env = d.Config.Env

	return det, true
}

// ParseDockerStats parses the first valid line of
// `docker stats --no-stream --format '{{json .}}'` and merges the usage figures
// into det, setting HasStats. A non-running container with all-zero output is
// still merged; callers decide whether to request stats at all.
func ParseDockerStats(s string, det *DockerContainerDetails) {
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var st dockerStatsLine
		if err := json.Unmarshal([]byte(line), &st); err != nil {
			continue
		}
		det.HasStats = true
		det.CPUPercent = st.CPUPerc
		det.MemUsage = st.MemUsage
		det.MemPercent = st.MemPerc
		det.NetIO = st.NetIO
		det.BlockIO = st.BlockIO
		det.PIDs = st.PIDs
		return
	}
}

// CPUCore is one CPU's busy percentage. Name is "cpu" for the aggregate or
// "cpu0", "cpu1", ... for individual cores.
type CPUCore struct {
	Name    string  `json:"name"`
	Percent float64 `json:"percent"`
}

// ProcessInfo is one row from `ps`, used by the graphical monitor.
type ProcessInfo struct {
	PID     int     `json:"pid"`
	User    string  `json:"user"`
	CPU     float64 `json:"cpu"`
	Mem     float64 `json:"mem"`
	Command string  `json:"command"`
}

// ProcessStats is the htop-like snapshot: per-core CPU, memory/swap, load,
// uptime and the top processes. Memory/swap fields are in bytes.
type ProcessStats struct {
	Cores         []CPUCore     `json:"cores"`
	MemTotal      uint64        `json:"memTotal"`
	MemUsed       uint64        `json:"memUsed"`
	SwapTotal     uint64        `json:"swapTotal"`
	SwapUsed      uint64        `json:"swapUsed"`
	Load1         float64       `json:"load1"`
	Load5         float64       `json:"load5"`
	Load15        float64       `json:"load15"`
	UptimeSeconds float64       `json:"uptimeSeconds"`
	Processes     []ProcessInfo `json:"processes"`
	// UnsupportedOS names the server's system when the monitor cannot read
	// it (it needs Linux's /proc); every other field is then empty.
	UnsupportedOS string `json:"unsupportedOS,omitempty"`
}

// ParseAllCPUSamples parses every "cpu"/"cpuN" line of /proc/stat into samples
// keyed by name.
func ParseAllCPUSamples(procStat string) map[string]CPUSample {
	out := map[string]CPUSample{}
	for _, line := range strings.Split(procStat, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 || !strings.HasPrefix(fields[0], "cpu") {
			continue
		}
		var total, idle uint64
		for i, f := range fields[1:] {
			v, err := strconv.ParseUint(f, 10, 64)
			if err != nil {
				continue
			}
			total += v
			if i == 3 || i == 4 {
				idle += v
			}
		}
		out[fields[0]] = CPUSample{Idle: idle, Total: total}
	}
	return out
}

// ParseMeminfoFull extracts MemTotal, MemAvailable, SwapTotal and SwapFree
// (all in kB) from /proc/meminfo.
func ParseMeminfoFull(s string) (memTotalKB, memAvailKB, swapTotalKB, swapFreeKB uint64) {
	for _, line := range strings.Split(s, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		v, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			memTotalKB = v
		case "MemAvailable:":
			memAvailKB = v
		case "SwapTotal:":
			swapTotalKB = v
		case "SwapFree:":
			swapFreeKB = v
		}
	}
	return memTotalKB, memAvailKB, swapTotalKB, swapFreeKB
}

// ParseLoadAvg reads the three load averages from /proc/loadavg.
func ParseLoadAvg(s string) (l1, l5, l15 float64) {
	f := strings.Fields(s)
	if len(f) < 3 {
		return 0, 0, 0
	}
	l1, _ = strconv.ParseFloat(f[0], 64)
	l5, _ = strconv.ParseFloat(f[1], 64)
	l15, _ = strconv.ParseFloat(f[2], 64)
	return l1, l5, l15
}

// ParseUptime reads the uptime (seconds) from /proc/uptime.
func ParseUptime(s string) float64 {
	f := strings.Fields(s)
	if len(f) < 1 {
		return 0
	}
	v, _ := strconv.ParseFloat(f[0], 64)
	return v
}

// ParsePs parses `ps -eo pid,user,pcpu,pmem,comm` output (header + rows).
func ParsePs(s string) []ProcessInfo {
	var out []ProcessInfo
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i, line := range lines {
		if i == 0 || strings.TrimSpace(line) == "" {
			continue // header / blanks
		}
		f := strings.Fields(line)
		if len(f) < 5 {
			continue
		}
		pid, err := strconv.Atoi(f[0])
		if err != nil {
			continue
		}
		cpu, _ := strconv.ParseFloat(f[2], 64)
		mem, _ := strconv.ParseFloat(f[3], 64)
		out = append(out, ProcessInfo{
			PID:     pid,
			User:    f[1],
			CPU:     cpu,
			Mem:     mem,
			Command: strings.Join(f[4:], " "),
		})
	}
	return out
}

// coreIndex returns the numeric suffix of a "cpuN" name (e.g. "cpu3" -> 3) for
// stable ordering. The aggregate "cpu" sorts first via -1.
func coreIndex(name string) int {
	n := strings.TrimPrefix(name, "cpu")
	if n == "" {
		return -1
	}
	v, err := strconv.Atoi(n)
	if err != nil {
		return 1 << 30
	}
	return v
}

// BuildProcessStats assembles a ProcessStats from the raw command segments:
// two /proc/stat reads (for per-core CPU deltas), /proc/meminfo, /proc/loadavg,
// /proc/uptime and ps output.
func BuildProcessStats(stat1, stat2, meminfo, loadavg, uptime, ps string) ProcessStats {
	s1 := ParseAllCPUSamples(stat1)
	s2 := ParseAllCPUSamples(stat2)

	var cores []CPUCore
	if a2, ok := s2["cpu"]; ok {
		cores = append(cores, CPUCore{Name: "cpu", Percent: CPUPercent(s1["cpu"], a2)})
	}
	var names []string
	for name := range s2 {
		if name != "cpu" {
			names = append(names, name)
		}
	}
	sort.Slice(names, func(i, j int) bool { return coreIndex(names[i]) < coreIndex(names[j]) })
	for _, name := range names {
		cores = append(cores, CPUCore{Name: name, Percent: CPUPercent(s1[name], s2[name])})
	}

	memT, memA, swT, swF := ParseMeminfoFull(meminfo)
	l1, l5, l15 := ParseLoadAvg(loadavg)

	procs := ParsePs(ps)
	if procs == nil {
		procs = []ProcessInfo{}
	}
	return ProcessStats{
		Cores:         cores,
		MemTotal:      memT * 1024,
		MemUsed:       (memT - memA) * 1024,
		SwapTotal:     swT * 1024,
		SwapUsed:      (swT - swF) * 1024,
		Load1:         l1,
		Load5:         l5,
		Load15:        l15,
		UptimeSeconds: ParseUptime(uptime),
		Processes:     procs,
	}
}

// ParseCapabilities reads the output of the detection command, which echoes
// "docker" and/or "htop" when present and the `uname -s` value on its own line.
func ParseCapabilities(s string) Capabilities {
	var c Capabilities
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		switch line {
		case "":
			continue
		case "docker":
			c.Docker = true
		case "htop":
			c.Htop = true
		default:
			// Last non-marker line is the uname output.
			c.OS = line
		}
	}
	return c
}
