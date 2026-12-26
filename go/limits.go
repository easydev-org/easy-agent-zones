package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Soft per-zone resource limits without cgroups.
//
// In a non-privileged pod /sys/fs/cgroup is mounted read-only, so memory.max /
// cpu.max cannot be used. Instead the holder process:
//   - watches the summed RSS of every process whose uid belongs to a zone and,
//     when it exceeds the zone's memory limit, kills the single largest-RSS
//     process (SIGKILL) like the kernel OOM killer, waits 500ms and re-checks;
//     if still over the limit it kills the next largest, leaving the rest of
//     the zone (shell, runsv, other services) alive;
//   - throttles CPU by SIGSTOP/SIGCONT sampling when a zone exceeds its CPU
//     quota (cores);
//   - sets RLIMIT_NPROC on zone processes (via __zone-exec) so new forks/threads
//     fail with EAGAIN once the zone's process/thread count hits the limit;
//     existing processes are never killed by this limit.
//
// These are best-effort: a burst between two samples can briefly exceed the
// memory limit, and RSS double-counts shared pages. They never affect other
// zones because every zone has its own uid.

const (
	memSampleInterval = 100 * time.Millisecond
	cpuSampleInterval = 100 * time.Millisecond
	pageSize          = 4096
)

type procInfo struct {
	uid   int
	rss   int64
	ticks uint64 // utime+stime in clock ticks
}

// clkTck returns USER_HZ (clock ticks per second) from the auxiliary vector.
func clkTck() uint64 {
	b, err := os.ReadFile("/proc/self/auxv")
	if err == nil {
		for i := 0; i+15 < len(b); i += 16 {
			key := binary.LittleEndian.Uint64(b[i : i+8])
			val := binary.LittleEndian.Uint64(b[i+8 : i+16])
			if key == 17 && val > 0 { // AT_CLKTCK
				return val
			}
		}
	}
	return 100
}

func parseStat(pid int) (ticks uint64, ok bool) {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, false
	}
	// Format: pid (comm) state ppid ... ; comm may contain spaces/parens.
	s := string(b)
	i := strings.LastIndex(s, ")")
	if i < 0 || i+2 >= len(s) {
		return 0, false
	}
	fields := strings.Fields(s[i+2:])
	// fields[0] = state (field 3); utime = field 14 -> fields[11], stime = 15 -> fields[12]
	if len(fields) < 13 {
		return 0, false
	}
	ut, _ := strconv.ParseUint(fields[11], 10, 64)
	st, _ := strconv.ParseUint(fields[12], 10, 64)
	return ut + st, true
}

func procRSS(pid int) int64 {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "statm"))
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(b))
	if len(fields) < 2 {
		return 0
	}
	pages, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return 0
	}
	return pages * pageSize
}

func snapshotProcs() map[int]*procInfo {
	out := map[int]*procInfo{}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return out
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 {
			continue
		}
		uid := procUID(pid)
		if uid <= 0 {
			continue // only zone uids (1..N) are tracked
		}
		pi := out[uid]
		if pi == nil {
			pi = &procInfo{uid: uid}
			out[uid] = pi
		}
		pi.rss += procRSS(pid)
		if t, ok := parseStat(pid); ok {
			pi.ticks += t
		}
	}
	return out
}

// zonePids returns the pids belonging to the given zone uid (as seen by holder).
func zonePids(uid int) []int {
	var pids []int
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 {
			continue
		}
		if procUID(pid) == uid {
			pids = append(pids, pid)
		}
	}
	return pids
}

type procRSSInfo struct {
	pid  int
	rss  int64
	comm string
	cmd  string
}

// zoneProcList returns all processes of a zone uid with their RSS, sorted by
// RSS descending.
func zoneProcList(uid int) []procRSSInfo {
	var out []procRSSInfo
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 || procUID(pid) != uid {
			continue
		}
		rss := procRSS(pid)
		comm := ""
		if b, err := os.ReadFile(filepath.Join("/proc", e.Name(), "comm")); err == nil {
			comm = strings.TrimSpace(string(b))
		}
		cmd := ""
		if b, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline")); err == nil {
			cmd = strings.TrimSpace(strings.ReplaceAll(string(b), "\x00", " "))
		}
		if cmd == "" {
			cmd = "[" + comm + "]"
		}
		if len(cmd) > 120 {
			cmd = cmd[:120] + "..."
		}
		out = append(out, procRSSInfo{pid: pid, rss: rss, comm: comm, cmd: cmd})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].rss != out[j].rss {
			return out[i].rss > out[j].rss
		}
		return out[i].pid < out[j].pid
	})
	return out
}

type oomState struct {
	last    time.Time
	backoff time.Duration
}

type limitManager struct {
	d        *Daemon
	mu       sync.Mutex
	oom      map[string]*oomState
	cpuBusy  map[string]bool
	lastKill map[string]time.Time
}

func newLimitManager(d *Daemon) *limitManager {
	return &limitManager{d: d, oom: map[string]*oomState{}, cpuBusy: map[string]bool{}, lastKill: map[string]time.Time{}}
}

func (m *limitManager) start() {
	go m.memoryLoop()
	go m.cpuLoop()
}

// memoryLoop samples RSS every 100ms. When a zone exceeds its memory limit it
// behaves like the kernel OOM killer: pick the process with the largest RSS in
// that zone and SIGKILL only that process, wait a short cool-down and re-check;
// if the zone is still above the limit, kill the next largest, and so on.
// Other processes in the zone (shell, runsv, runsvdir, other services) stay.
func (m *limitManager) memoryLoop() {
	t := time.NewTicker(memSampleInterval)
	defer t.Stop()
	for range t.C {
		for _, z := range m.d.zones.List() {
			if z.MemoryMax <= 0 {
				continue
			}
			m.mu.Lock()
			lk := m.lastKill[z.Name]
			m.mu.Unlock()
			if time.Since(lk) < 500*time.Millisecond {
				continue
			}
			procs := zoneProcList(z.UID())
			var total int64
			for _, p := range procs {
				total += p.rss
			}
			if total <= z.MemoryMax || len(procs) == 0 {
				continue
			}
			m.killLargestOOM(z, procs, total)
		}
	}
}

// killLargestOOM kills the single largest-RSS process of the zone and records
// the event. It does not kill the whole zone and leaves runsvdir/runsv alone.
func (m *limitManager) killLargestOOM(z *Zone, procs []procRSSInfo, total int64) {
	victim := procs[0]
	now := time.Now()
	m.mu.Lock()
	m.lastKill[z.Name] = now
	m.mu.Unlock()

	msg := fmt.Sprintf("%s OOM: zone %s (id=%d uid=%d) rss=%s > limit=%s; killing largest process %d:%s (rss=%s)",
		now.Format(time.RFC3339), z.Name, z.ID, z.UID(), fmtBytes(total), fmtBytes(z.MemoryMax),
		victim.pid, victim.cmd, fmtBytes(victim.rss))
	logf("%s", msg)
	m.appendEvent(z, msg)
	writeLastOOM(z, oomRecord{
		Time: now.Format(time.RFC3339), Zone: z.Name, ID: z.ID, UID: z.UID(),
		RSSBytes: total, Limit: z.MemoryMax, Kind: "service", Exit: 137,
		VictimPID: victim.pid, VictimRSS: victim.rss,
		Victims: []string{fmt.Sprintf("%d:%s (rss=%s)", victim.pid, victim.cmd, fmtBytes(victim.rss))},
	})
	_ = syscall.Kill(victim.pid, syscall.SIGKILL)
}

// zoneProcs returns "pid:cmdline" descriptions for every process of a zone uid.
func zoneProcs(uid int) []string {
	var out []string
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 || procUID(pid) != uid {
			continue
		}
		b, _ := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		cmd := strings.TrimSpace(strings.ReplaceAll(string(b), "\x00", " "))
		if cmd == "" {
			if c, err := os.ReadFile(filepath.Join("/proc", e.Name(), "comm")); err == nil {
				cmd = "[" + strings.TrimSpace(string(c)) + "]"
			}
		}
		if len(cmd) > 80 {
			cmd = cmd[:80] + "..."
		}
		out = append(out, fmt.Sprintf("%d:%s", pid, cmd))
	}
	sort.Strings(out)
	return out
}

func formatVictims(v []string) string {
	if len(v) == 0 {
		return "-"
	}
	s := strings.Join(v, ", ")
	if len(s) > 500 {
		s = s[:500] + "..."
	}
	return s
}

type oomRecord struct {
	Time      string   `json:"time"`
	Zone      string   `json:"zone"`
	ID        int      `json:"id"`
	UID       int      `json:"uid"`
	RSSBytes  int64    `json:"rss_bytes"`
	Limit     int64    `json:"limit_bytes"`
	Kind      string   `json:"kind"` // "exec" or "service"
	Exit      int      `json:"exit_code,omitempty"`
	VictimPID int      `json:"victim_pid,omitempty"`
	VictimRSS int64    `json:"victim_rss_bytes,omitempty"`
	Victims   []string `json:"victims,omitempty"`
}

func writeLastOOM(z *Zone, rec oomRecord) {
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(z.Dir(), "last_oom.json"), b, 0o644)
	_ = os.Chown(filepath.Join(z.Dir(), "last_oom.json"), z.UID(), z.UID())
}

func (m *limitManager) appendEvent(z *Zone, msg string) {
	p := filepath.Join(z.LogsDir(), "oom.log")
	if f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
		_, _ = f.WriteString(msg + "\n")
		_ = f.Close()
	}
}

// cpuLoop enforces per-zone CPU quotas by pausing the zone's processes
// (SIGSTOP) when their average usage exceeds the quota and resuming (SIGCONT)
// shortly after.
func (m *limitManager) cpuLoop() {
	clk := clkTck()
	prev := map[string]uint64{}
	t := time.NewTicker(cpuSampleInterval)
	defer t.Stop()
	for range t.C {
		snap := snapshotProcs()
		interval := cpuSampleInterval.Seconds()
		for _, z := range m.d.zones.List() {
			if z.CPUMax <= 0 {
				continue
			}
			pi := snap[z.UID()]
			var cur uint64
			if pi != nil {
				cur = pi.ticks
			}
			used := 0.0
			if p, ok := prev[z.Name]; ok && cur >= p {
				used = float64(cur-p) / float64(clk)
			}
			prev[z.Name] = cur
			allowed := z.CPUMax * interval
			if used <= allowed || used <= 0 {
				continue
			}
			// Pause for (used-allowed)/quota seconds to bring the average down.
			pause := time.Duration((used - allowed) / z.CPUMax * float64(time.Second))
			if pause > 2*time.Second {
				pause = 2 * time.Second
			}
			if pause < 5*time.Millisecond {
				continue
			}
			m.mu.Lock()
			if m.cpuBusy[z.Name] {
				m.mu.Unlock()
				continue
			}
			m.cpuBusy[z.Name] = true
			m.mu.Unlock()
			go func(z *Zone, pause time.Duration) {
				defer func() {
					m.mu.Lock()
					delete(m.cpuBusy, z.Name)
					m.mu.Unlock()
				}()
				pids := zonePids(z.UID())
				for _, pid := range pids {
					_ = syscall.Kill(pid, syscall.SIGSTOP)
				}
				time.Sleep(pause)
				for _, pid := range pids {
					if procUID(pid) == z.UID() {
						_ = syscall.Kill(pid, syscall.SIGCONT)
					}
				}
			}(z, pause)
		}
	}
}

func fmtBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1fGiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1fMiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1fKiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%dB", n)
}

// parseBytes parses sizes like "16g", "16GiB", "512m", "1024" (bytes).
// "0", "none", "unlimited" mean no limit.
func parseBytes(s string) (int64, error) {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" || s == "0" || s == "none" || s == "unlimited" {
		return 0, nil
	}
	mult := int64(1)
	for _, suf := range []struct {
		s string
		m int64
	}{
		{"gib", 1 << 30}, {"gb", 1 << 30}, {"g", 1 << 30},
		{"mib", 1 << 20}, {"mb", 1 << 20}, {"m", 1 << 20},
		{"kib", 1 << 10}, {"kb", 1 << 10}, {"k", 1 << 10},
		{"b", 1},
	} {
		if strings.HasSuffix(s, suf.s) {
			s = strings.TrimSuffix(s, suf.s)
			mult = suf.m
			break
		}
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	return int64(f * float64(mult)), nil
}

func defaultMemoryMax() int64 {
	v, err := parseBytes(os.Getenv("ZONE_MEMORY_MAX"))
	if err != nil {
		return 0
	}
	return v
}

func defaultCPUMax() float64 {
	v, _ := strconv.ParseFloat(strings.TrimSpace(os.Getenv("ZONE_CPU_MAX")), 64)
	return v
}

func defaultPidsMax() int64 {
	v, _ := strconv.ParseInt(strings.TrimSpace(os.Getenv("ZONE_PIDS_MAX")), 10, 64)
	return v
}
