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
//   - watches the summed RSS of every process whose uid belongs to a zone and
//     SIGKILLs the whole zone (all processes of that uid) when it exceeds the
//     zone's memory limit ("OOM" equivalent, soft: sampled every 200ms);
//   - throttles CPU by SIGSTOP/SIGCONT sampling when a zone exceeds its CPU
//     quota (cores);
//   - sets RLIMIT_NPROC on zone processes (via __zone-exec / prlimit) so fork
//     fails with EAGAIN once the zone's process/thread count hits the limit.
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

type oomState struct {
	last    time.Time
	backoff time.Duration
}

type limitManager struct {
	d       *Daemon
	mu      sync.Mutex
	oom     map[string]*oomState
	cpuBusy map[string]bool
}

func newLimitManager(d *Daemon) *limitManager {
	return &limitManager{d: d, oom: map[string]*oomState{}, cpuBusy: map[string]bool{}}
}

func (m *limitManager) start() {
	go m.memoryLoop()
	go m.cpuLoop()
}

// memoryLoop samples RSS every 100ms and kills any zone above its limit.
func (m *limitManager) memoryLoop() {
	t := time.NewTicker(memSampleInterval)
	defer t.Stop()
	for range t.C {
		snap := snapshotProcs()
		for _, z := range m.d.zones.List() {
			if z.MemoryMax <= 0 {
				continue
			}
			pi := snap[z.UID()]
			if pi == nil || pi.rss <= z.MemoryMax {
				continue
			}
			m.killZoneOOM(z, pi.rss)
		}
	}
}

// killZoneOOM logs the event and SIGKILLs every process of the zone uid. It
// then restarts the zone's runsvdir (if it has services) after a backoff so a
// service that immediately exceeds the limit again does not spin.
func (m *limitManager) killZoneOOM(z *Zone, rss int64) {
	m.mu.Lock()
	st := m.oom[z.Name]
	if st == nil {
		st = &oomState{}
		m.oom[z.Name] = st
	}
	now := time.Now()
	if now.Sub(st.last) > 2*time.Minute {
		st.backoff = 0
	}
	st.last = now
	backoff := st.backoff
	if backoff == 0 {
		backoff = 2 * time.Second
	} else {
		backoff *= 2
		if backoff > 30*time.Second {
			backoff = 30 * time.Second
		}
	}
	st.backoff = backoff
	m.mu.Unlock()

	msg := fmt.Sprintf("%s OOM: zone %s (id=%d uid=%d) rss=%s > limit=%s, killing all zone processes; runsvdir restart in %s",
		now.Format(time.RFC3339), z.Name, z.ID, z.UID(), fmtBytes(rss), fmtBytes(z.MemoryMax), backoff)
	victims := zoneProcs(z.UID())
	logf("%s", msg)
	m.appendEvent(z, fmt.Sprintf("%s victims=%s", msg, formatVictims(victims)))
	writeLastOOM(z, oomRecord{
		Time: now.Format(time.RFC3339), Zone: z.Name, ID: z.ID, UID: z.UID(),
		RSSBytes: rss, Limit: z.MemoryMax, Kind: "service", Victims: victims,
	})
	killByUID(z.UID())
	m.d.mu.Lock()
	if cmd, ok := m.d.children[z.Name]; ok {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		delete(m.d.children, z.Name)
	}
	m.d.mu.Unlock()

	if len(listZoneServices(z)) > 0 {
		time.AfterFunc(backoff, func() {
			m.d.ensureZoneServices(z)
		})
	}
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
	Time     string   `json:"time"`
	Zone     string   `json:"zone"`
	ID       int      `json:"id"`
	UID      int      `json:"uid"`
	RSSBytes int64    `json:"rss_bytes"`
	Limit    int64    `json:"limit_bytes"`
	Kind     string   `json:"kind"` // "exec" or "service"
	Exit     int      `json:"exit_code,omitempty"`
	Victims  []string `json:"victims,omitempty"`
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
