package sysstats

import (
	"strings"
	"testing"
)

func TestParseCPUSample(t *testing.T) {
	const procStat = `cpu  100 0 50 800 50 0 0 0 0 0
cpu0 50 0 25 400 25 0 0 0 0 0
intr 12345
`
	s := ParseCPUSample(procStat)
	if !s.Valid() {
		t.Fatalf("expected valid sample, got %+v", s)
	}
	// total = 100+0+50+800+50 = 1000; idle = 800 (idle) + 50 (iowait) = 850
	if s.Total != 1000 {
		t.Errorf("Total = %d, want 1000", s.Total)
	}
	if s.Idle != 850 {
		t.Errorf("Idle = %d, want 850", s.Idle)
	}
}

func TestParseCPUSampleMissing(t *testing.T) {
	s := ParseCPUSample("intr 1\nctxt 2\n")
	if s.Valid() {
		t.Errorf("expected invalid sample, got %+v", s)
	}
}

func TestCPUPercent(t *testing.T) {
	prev := CPUSample{Idle: 850, Total: 1000}
	cur := CPUSample{Idle: 900, Total: 1100} // total delta 100, idle delta 50 -> 50% busy
	got := CPUPercent(prev, cur)
	if got != 50 {
		t.Errorf("CPUPercent = %v, want 50", got)
	}
}

func TestCPUPercentFirstSample(t *testing.T) {
	if got := CPUPercent(CPUSample{}, CPUSample{Idle: 1, Total: 2}); got != 0 {
		t.Errorf("CPUPercent with invalid prev = %v, want 0", got)
	}
}

func TestCPUPercentClamp(t *testing.T) {
	// Counter reset: cur < prev -> negative delta -> 0.
	if got := CPUPercent(CPUSample{Idle: 900, Total: 2000}, CPUSample{Idle: 950, Total: 1000}); got != 0 {
		t.Errorf("CPUPercent on reset = %v, want 0", got)
	}
}

func TestParseMeminfo(t *testing.T) {
	const meminfo = `MemTotal:        8000000 kB
MemFree:          500000 kB
MemAvailable:    4000000 kB
Buffers:          100000 kB
`
	total, avail := ParseMeminfo(meminfo)
	if total != 8000000 {
		t.Errorf("total = %d, want 8000000", total)
	}
	if avail != 4000000 {
		t.Errorf("avail = %d, want 4000000", avail)
	}
}

func TestParseDf(t *testing.T) {
	const df = `Filesystem     1B-blocks       Used  Available Capacity Mounted on
/dev/sda1    100000000000 62000000000 38000000000      62% /
tmpfs          4000000000           0  4000000000       0% /dev/shm
/dev/sdb1    500000000000 10000000000 490000000000       2% /mnt/data drive
`
	mounts := ParseDf(df)
	if len(mounts) != 2 {
		t.Fatalf("got %d mounts, want 2 (tmpfs filtered): %+v", len(mounts), mounts)
	}
	root := mounts[0]
	if root.MountPoint != "/" {
		t.Errorf("mount0 = %q, want /", root.MountPoint)
	}
	if root.Total != 100000000000 || root.Used != 62000000000 {
		t.Errorf("root sizes wrong: %+v", root)
	}
	if root.UsePercent < 61.9 || root.UsePercent > 62.1 {
		t.Errorf("root use%% = %v, want ~62", root.UsePercent)
	}
	if mounts[1].MountPoint != "/mnt/data drive" {
		t.Errorf("mount1 with space = %q, want '/mnt/data drive'", mounts[1].MountPoint)
	}
}

func TestParseDfBlocksReadsBSDDf(t *testing.T) {
	// macOS `df -P -k`, with a shell banner before it.
	const df = `Last login: Tue Dec  1 10:00:00 2026
Filesystem     1024-blocks     Used Available Capacity  Mounted on
/dev/disk1s1s1   488245288  9126292 430753720     3%    /
devfs                  191      191         0   100%    /dev
/dev/disk1s2     488245288  2056780 430753720     1%    /System/Volumes/Preboot
/dev/disk1s5     488245288     1044 430753720     1%    /System/Volumes/VM
/dev/disk1s4     488245288 45006464 430753720    10%    /System/Volumes/Data
map auto_home            0        0         0   100%    /System/Volumes/Data/home
//guest@nas/share 976762584 488381292 488381292 50% /Volumes/My Share
/dev/disk1s7     488245288       20 430753720     1%    /System/Volumes/Data/private/tmp/x
`
	mounts := ParseDfBlocks(df, 1024)
	var points []string
	for _, m := range mounts {
		points = append(points, m.MountPoint)
	}
	want := []string{"/", "/System/Volumes/Data", "/Volumes/My Share", "/System/Volumes/Data/private/tmp/x"}
	if strings.Join(points, "|") != strings.Join(want, "|") {
		t.Fatalf("mount points = %q, want %q", points, want)
	}
	root := mounts[0]
	if root.Filesystem != "/dev/disk1s1s1" || root.Total != 488245288*1024 || root.Used != 9126292*1024 || root.Avail != 430753720*1024 {
		t.Errorf("root = %+v", root)
	}
	if share := mounts[2]; share.Filesystem != "//guest@nas/share" || share.UsePercent < 49.9 || share.UsePercent > 50.1 {
		t.Errorf("share = %+v", share)
	}
}

func TestParseDfBlocksKeepsNamesWithSpaces(t *testing.T) {
	mounts := ParseDfBlocks("Filesystem 1024-blocks Used Available Capacity Mounted on\nmy disk 100 25 75 25% /mnt/a b\n", 1024)
	if len(mounts) != 1 || mounts[0].Filesystem != "my disk" || mounts[0].MountPoint != "/mnt/a b" || mounts[0].Total != 102400 {
		t.Fatalf("mounts = %+v", mounts)
	}
	banner := "Quota: 120 80 40 66% of home\nFilesystem 1024-blocks Used Available Capacity Mounted on\n/dev/sda1 100 25 75 25% /\n"
	if got := ParseDfBlocks(banner, 1024); len(got) != 1 || got[0].MountPoint != "/" {
		t.Fatalf("a banner line before the header parsed as a mount: %+v", got)
	}
	if got := ParseDfBlocks("df: illegal option -- B\nusage: df [-b | -H | -h | -k] [-ailn]\n", 1024); len(got) != 0 {
		t.Fatalf("an error message parsed as mounts: %+v", got)
	}
}

func TestParseDockerPs(t *testing.T) {
	const out = `{"ID":"abc123","Names":"web","Image":"nginx:latest","Status":"Up 2 hours","State":"running","Ports":"0.0.0.0:80->80/tcp"}
{"ID":"def456","Names":"db","Image":"postgres:16","Status":"Exited (0) 5 minutes ago","State":"exited","Ports":""}
garbage line
`
	cs := ParseDockerPs(out)
	if len(cs) != 2 {
		t.Fatalf("got %d containers, want 2: %+v", len(cs), cs)
	}
	if cs[0].Name != "web" || cs[0].Image != "nginx:latest" || cs[0].State != "running" {
		t.Errorf("container0 wrong: %+v", cs[0])
	}
	if cs[1].Name != "db" || cs[1].State != "exited" {
		t.Errorf("container1 wrong: %+v", cs[1])
	}
}

func TestParseDockerInspect(t *testing.T) {
	const out = `{
	  "Id": "abc123def456",
	  "Created": "2026-06-01T10:00:00Z",
	  "Name": "/web",
	  "RestartCount": 3,
	  "Path": "nginx",
	  "Args": ["-g", "daemon off;"],
	  "State": {"Status": "running"},
	  "Config": {"Image": "nginx:latest", "Env": ["FOO=bar", "BAZ=qux"]},
	  "NetworkSettings": {
	    "Ports": {
	      "80/tcp": [{"HostIp": "0.0.0.0", "HostPort": "8080"}],
	      "443/tcp": null
	    },
	    "Networks": {"bridge": {}, "app_net": {}}
	  },
	  "Mounts": [
	    {"Type": "bind", "Source": "/srv/data", "Destination": "/data", "Mode": "rw"}
	  ]
	}`

	det, ok := ParseDockerInspect(out)
	if !ok {
		t.Fatalf("ParseDockerInspect returned ok=false")
	}
	if det.Name != "web" {
		t.Errorf("Name = %q, want web (leading slash stripped)", det.Name)
	}
	if det.Image != "nginx:latest" || det.State != "running" || det.RestartCount != 3 {
		t.Errorf("basic fields wrong: %+v", det)
	}
	if det.Command != "nginx -g daemon off;" {
		t.Errorf("Command = %q", det.Command)
	}
	if len(det.Ports) != 2 {
		t.Fatalf("got %d ports, want 2: %+v", len(det.Ports), det.Ports)
	}
	// Sorted by container port: "443/tcp" < "80/tcp" lexically.
	if det.Ports[0].ContainerPort != "443/tcp" || det.Ports[0].HostPort != "" {
		t.Errorf("port0 (exposed, unpublished) wrong: %+v", det.Ports[0])
	}
	if det.Ports[1].ContainerPort != "80/tcp" || det.Ports[1].HostPort != "8080" {
		t.Errorf("port1 wrong: %+v", det.Ports[1])
	}
	if len(det.Mounts) != 1 || det.Mounts[0].Destination != "/data" {
		t.Errorf("mounts wrong: %+v", det.Mounts)
	}
	if len(det.Networks) != 2 || det.Networks[0] != "app_net" || det.Networks[1] != "bridge" {
		t.Errorf("networks wrong (want sorted): %+v", det.Networks)
	}
	if len(det.Env) != 2 {
		t.Errorf("env wrong: %+v", det.Env)
	}
	if det.HasStats {
		t.Errorf("HasStats should be false before ParseDockerStats")
	}
}

func TestParseDockerStats(t *testing.T) {
	const out = `{"BlockIO":"1.2MB / 0B","CPUPerc":"0.50%","MemPerc":"1.50%","MemUsage":"15MiB / 2GiB","NetIO":"1kB / 2kB","PIDs":"5"}`
	det := DockerContainerDetails{State: "running"}
	ParseDockerStats(out, &det)
	if !det.HasStats {
		t.Fatalf("HasStats = false, want true")
	}
	if det.CPUPercent != "0.50%" || det.MemPercent != "1.50%" || det.PIDs != "5" {
		t.Errorf("stats wrong: %+v", det)
	}

	// No valid line -> HasStats stays false.
	var det2 DockerContainerDetails
	ParseDockerStats("\n  \n", &det2)
	if det2.HasStats {
		t.Errorf("HasStats should remain false for empty input")
	}
}

func TestMergeDockerStats(t *testing.T) {
	containers := []DockerContainer{
		{Name: "web", State: "running"},
		{Name: "db", State: "exited"},
	}
	const stats = `{"Name":"web","CPUPerc":"12.50%","MemPerc":"3.40%","MemUsage":"68MiB / 2GiB"}
garbage
`
	MergeDockerStats(containers, stats)
	if containers[0].CPUPercent != "12.50%" || containers[0].MemPercent != "3.40%" || containers[0].MemUsage != "68MiB / 2GiB" {
		t.Errorf("web usage not merged: %+v", containers[0])
	}
	if containers[1].CPUPercent != "" {
		t.Errorf("stopped container should have no usage: %+v", containers[1])
	}
}

func TestBuildProcessStats(t *testing.T) {
	const stat1 = `cpu  100 0 50 800 50 0 0 0 0 0
cpu0 50 0 25 400 25 0 0 0 0 0
cpu1 50 0 25 400 25 0 0 0 0 0
`
	const stat2 = `cpu  200 0 100 850 50 0 0 0 0 0
cpu0 120 0 55 410 25 0 0 0 0 0
cpu1 80 0 45 440 25 0 0 0 0 0
`
	const meminfo = `MemTotal:        8000000 kB
MemAvailable:    4000000 kB
SwapTotal:       2000000 kB
SwapFree:        1500000 kB
`
	const loadavg = `0.50 0.75 1.00 1/234 5678`
	const uptime = `123456.78 654321.00`
	const ps = `    PID USER                                 %CPU %MEM COMMAND
   1234 root                                 12.5  3.4 nginx
   5678 www-data                              2.0  1.1 php-fpm
`

	st := BuildProcessStats(stat1, stat2, meminfo, loadavg, uptime, ps)

	if len(st.Cores) != 3 {
		t.Fatalf("got %d cores, want 3 (cpu + cpu0 + cpu1): %+v", len(st.Cores), st.Cores)
	}
	if st.Cores[0].Name != "cpu" {
		t.Errorf("first core = %q, want aggregate 'cpu'", st.Cores[0].Name)
	}
	if st.Cores[1].Name != "cpu0" || st.Cores[2].Name != "cpu1" {
		t.Errorf("core ordering wrong: %+v", st.Cores)
	}
	// aggregate: total delta = (1200-1000)=200, idle delta = (900-850)=50 -> 75%
	if st.Cores[0].Percent != 75 {
		t.Errorf("aggregate cpu%% = %v, want 75", st.Cores[0].Percent)
	}
	if st.MemTotal != 8000000*1024 || st.MemUsed != 4000000*1024 {
		t.Errorf("mem wrong: total=%d used=%d", st.MemTotal, st.MemUsed)
	}
	if st.SwapTotal != 2000000*1024 || st.SwapUsed != 500000*1024 {
		t.Errorf("swap wrong: total=%d used=%d", st.SwapTotal, st.SwapUsed)
	}
	if st.Load1 != 0.5 || st.Load5 != 0.75 || st.Load15 != 1.0 {
		t.Errorf("load wrong: %v %v %v", st.Load1, st.Load5, st.Load15)
	}
	if st.UptimeSeconds < 123456 || st.UptimeSeconds > 123457 {
		t.Errorf("uptime = %v, want ~123456.78", st.UptimeSeconds)
	}
	if len(st.Processes) != 2 {
		t.Fatalf("got %d processes, want 2: %+v", len(st.Processes), st.Processes)
	}
	p0 := st.Processes[0]
	if p0.PID != 1234 || p0.User != "root" || p0.CPU != 12.5 || p0.Mem != 3.4 || p0.Command != "nginx" {
		t.Errorf("process0 wrong: %+v", p0)
	}
}

func TestParseCapabilities(t *testing.T) {
	c := ParseCapabilities("docker\nhtop\nLinux\n")
	if !c.Docker || !c.Htop || c.OS != "Linux" {
		t.Errorf("caps = %+v, want all set with OS=Linux", c)
	}

	c2 := ParseCapabilities("Linux\n")
	if c2.Docker || c2.Htop || c2.OS != "Linux" {
		t.Errorf("caps2 = %+v, want only OS=Linux", c2)
	}
}

func TestParseDarwinStats(t *testing.T) {
	// Output of the macOS stats command on an Intel Mac (4 KiB pages).
	const out = `8589934592
---
Mach Virtual Memory Statistics: (page size of 4096 bytes)
Pages free:                               27926.
Pages active:                            723214.
Pages inactive:                          718554.
Pages speculative:                         4452.
Pages throttled:                              0.
Pages wired down:                        451121.
Pages purgeable:                          13473.
"Translation faults":                 259009192.
Pages stored in compressor:              441703.
Pages occupied by compressor:            171514.
---
CPU usage: 8.33% user, 20.83% sys, 70.83% idle 
CPU usage: 1.23% user, 4.92% sys, 93.83% idle 
`
	s := ParseDarwinStats(out)
	if s.MemTotal != 8589934592 {
		t.Errorf("MemTotal = %d", s.MemTotal)
	}
	if want := uint64(8589934592 - (27926+718554+4452)*4096); s.MemUsed != want {
		t.Errorf("MemUsed = %d, want %d", s.MemUsed, want)
	}
	// The last sample counts: the first covers only top's start-up.
	if !s.HasCPU || s.CPUPercent < 6.16 || s.CPUPercent > 6.18 {
		t.Errorf("CPU = %v %v, want 6.17", s.CPUPercent, s.HasCPU)
	}
}

func TestParseDarwinStatsWithoutCPU(t *testing.T) {
	s := ParseDarwinStats("17179869184\n---\nMach Virtual Memory Statistics: (page size of 16384 bytes)\nPages free: 1000.\n---\n")
	if s.HasCPU || s.MemTotal != 17179869184 || s.MemUsed != 17179869184-1000*16384 {
		t.Errorf("stats = %+v", s)
	}
	if s := ParseDarwinStats("garbage"); s.HasCPU || s.MemTotal != 0 || s.MemUsed != 0 {
		t.Errorf("garbage gave %+v", s)
	}
}

func TestParseDarwinStatsSkipsStartUpOutputAndMissingMemory(t *testing.T) {
	s := ParseDarwinStats("motd\n---\n8589934592\n---\nMach Virtual Memory Statistics: (page size of 4096 bytes)\nPages free: 1000.\n---\nCPU usage: 1.00% user, 1.00% sys, 98.00% idle\n")
	if s.MemTotal != 8589934592 || s.MemUsed != 8589934592-1000*4096 || !s.HasCPU {
		t.Errorf("with start-up output: %+v", s)
	}
	// vm_stat printed nothing: memory unknown, not 100% used.
	s = ParseDarwinStats("8589934592\n---\n---\nCPU usage: 1.00% user, 1.00% sys, 98.00% idle\n")
	if s.MemTotal != 0 || s.MemUsed != 0 || !s.HasCPU {
		t.Errorf("without vm_stat: %+v", s)
	}
}
