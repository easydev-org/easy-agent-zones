package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Real per-zone resource limits using cgroup v2.
//
// The pod runs with CAP_SYS_ADMIN and seccomp/appArmor Unconfined (see
// deploy/sandbox-dev.yaml). At startup the supervisor (parent, in the pod's
// user namespace) remounts /sys/fs/cgroup read-write, moves all processes out
// of the root cgroup into /sys/fs/cgroup/init (cgroup v2 forbids controllers
// on a cgroup that has processes), enables memory/cpu/pids on the subtree and
// creates /sys/fs/cgroup/zones.
//
// Every zone gets /sys/fs/cgroup/zones/<name> with:
//   memory.max  bytes (or "max")
//   cpu.max     "<quota> 100000" (cores*100000) or "max 100000"
//   pids.max    tasks (processes+threads) or "max"
//
// Zone processes join their cgroup in __zone-exec before dropping privileges,
// so runsvdir, runsv and all services/execs of the zone inherit it. Limits are
// enforced by the kernel (OOM kill, CPU bandwidth throttling, fork EAGAIN) and
// can be changed at runtime by writing the same files — no restart needed.

const cgroupRoot = "/sys/fs/cgroup"

// cgRealReady is set by the supervisor after cgroupSetup() succeeds.
var cgRealReady bool

func cgPath(parts ...string) string {
	return filepath.Join(append([]string{cgroupRoot}, parts...)...)
}

// cgroupSetup prepares the cgroup v2 hierarchy. It is called by the supervisor
// (parent) process before starting the holder. Returns true on success.
func cgroupSetup() bool {
	// Verify cgroup2 is mounted at /sys/fs/cgroup.
	magic, err := cgroupFSType()
	if err != nil || magic != unix.CGROUP2_SUPER_MAGIC {
		logf("cgroup: %s is not cgroup2 (%v), real limits disabled", cgroupRoot, err)
		return false
	}
	// Some runtimes already mount /sys/fs/cgroup rw (e.g. when SYS_ADMIN is
	// present); others mount it ro. Probe by creating /init, remounting once
	// if needed.
	if err := os.MkdirAll(cgPath("init"), 0o755); err != nil {
		if err2 := remountCgroupRW(); err2 != nil {
			logf("cgroup: mkdir init failed (%v) and remount rw failed (%v), real limits disabled", err, err2)
			return false
		}
		if err := os.MkdirAll(cgPath("init"), 0o755); err != nil {
			logf("cgroup: mkdir init after remount: %v", err)
			return false
		}
	}
	// Move all processes in the root cgroup to /init so controllers can be
	// enabled on the root.
	if err := migrateRootProcs(); err != nil {
		logf("cgroup: migrate root procs: %v", err)
		return false
	}
	if left := readFileTrim(cgPath("cgroup.procs")); left != "" {
		logf("cgroup: root still has procs [%s], retrying", left)
		_ = migrateRootProcs()
	}
	if err := writeFile(cgPath("cgroup.subtree_control"), "+memory +cpu +pids"); err != nil {
		logf("cgroup: enable root controllers: %v", err)
		return false
	}
	if err := os.MkdirAll(cgPath("zones"), 0o755); err != nil {
		logf("cgroup: mkdir zones: %v", err)
		return false
	}
	if err := writeFile(cgPath("zones", "cgroup.subtree_control"), "+memory +cpu +pids"); err != nil {
		logf("cgroup: enable zones controllers: %v", err)
		return false
	}
	logf("cgroup: v2 ready: root subtree=%q zones subtree=%q",
		readFileTrim(cgPath("cgroup.subtree_control")), readFileTrim(cgPath("zones", "cgroup.subtree_control")))
	return true
}

func cgroupFSType() (int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(cgroupRoot, &st); err != nil {
		return 0, err
	}
	return int64(st.Type), nil
}

func remountCgroupRW() error {
	// Try the usual remount forms.
	for _, src := range []string{"cgroup2", "none", ""} {
		if err := unix.Mount(src, cgroupRoot, "cgroup2", unix.MS_REMOUNT, ""); err == nil {
			return nil
		}
	}
	return fmt.Errorf("remount failed")
}

func migrateRootProcs() error {
	b, err := os.ReadFile(cgPath("cgroup.procs"))
	if err != nil {
		return err
	}
	self := os.Getpid()
	for _, f := range strings.Fields(string(b)) {
		pid, err := strconv.Atoi(f)
		if err != nil {
			continue
		}
		// Moving PID 1 (runsvdir) is allowed. Skip the current process last?
		// Move it too; writing our own pid puts us in /init which is fine
		// (cgroup membership is per-thread, so move all threads via procs
		// writes by moving each pid; for multi-threaded Go we also need to
		// move each tid through cgroup.threads? cgroup.procs moves the whole
		// thread group, so one write is enough).
		if err := writeFile(cgPath("init", "cgroup.procs"), strconv.Itoa(pid)); err != nil {
			logf("cgroup: move pid %d to init: %v", pid, err)
		}
	}
	_ = self
	// Move any threads of this process that might still be in the root.
	if f, err := os.OpenFile(cgPath("cgroup.threads"), os.O_WRONLY, 0); err == nil {
		_, _ = f.WriteString(strconv.Itoa(self))
		_ = f.Close()
	}
	return nil
}

func writeFile(path, val string) error {
	return os.WriteFile(path, []byte(val+"\n"), 0o644)
}

func readFileTrim(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// ---------- per-zone cgroup operations ----------

func cgroupZoneDir(name string) string {
	return cgPath("zones", name)
}

// cgroupEnsureZone creates the zone's cgroup (if needed) and applies limits.
func cgroupEnsureZone(name string, mem int64, cpu float64, pids int64) error {
	dir := cgroupZoneDir(name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return cgroupApplyLimits(name, mem, cpu, pids)
}

// cgroupApplyLimits writes memory.max / cpu.max / pids.max (dynamic: takes
// effect immediately for all processes in the zone cgroup).
func cgroupApplyLimits(name string, mem int64, cpu float64, pids int64) error {
	dir := cgroupZoneDir(name)
	if _, err := os.Stat(dir); err != nil {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	memVal := "max"
	if mem > 0 {
		memVal = strconv.FormatInt(mem, 10)
	}
	cpuVal := "max 100000"
	if cpu > 0 {
		quota := int64(cpu * 100000)
		if quota < 1000 {
			quota = 1000 // kernel minimum quota is 1ms
		}
		cpuVal = fmt.Sprintf("%d 100000", quota)
	}
	pidsVal := "max"
	if pids > 0 {
		pidsVal = strconv.FormatInt(pids, 10)
	}
	var firstErr error
	for file, val := range map[string]string{
		"memory.max": memVal,
		"cpu.max":    cpuVal,
		"pids.max":   pidsVal,
	} {
		if err := writeFile(filepath.Join(dir, file), val); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("%s: %w", file, err)
		}
	}
	return firstErr
}

// cgroupAddPid moves a process (and its threads) into the zone cgroup.
func cgroupAddPid(name string, pid int) error {
	return writeFile(filepath.Join(cgroupZoneDir(name), "cgroup.procs"), strconv.Itoa(pid))
}

// cgroupKillAll kills every process in the zone cgroup (used by zone delete).
func cgroupKillAll(name string) {
	_ = writeFile(filepath.Join(cgroupZoneDir(name), "cgroup.kill"), "1")
}

func cgroupRemoveZone(name string) {
	dir := cgroupZoneDir(name)
	if _, err := os.Stat(dir); err != nil {
		return
	}
	_ = writeFile(filepath.Join(dir, "cgroup.kill"), "1")
	time.Sleep(50 * time.Millisecond)
	_ = os.Remove(dir)
}

// cgroupStats holds live kernel accounting for a zone.
type cgroupStats struct {
	MemoryCurrent int64 `json:"memory_current"`
	MemoryPeak    int64 `json:"memory_peak"`
	CPUUsageUsec  int64 `json:"cpu_usage_usec"`
	PidsCurrent   int64 `json:"pids_current"`
	OOMKills      int64 `json:"oom_kills"`
}

func cgroupReadStats(name string) *cgroupStats {
	dir := cgroupZoneDir(name)
	if _, err := os.Stat(dir); err != nil {
		return nil
	}
	st := &cgroupStats{}
	st.MemoryCurrent, _ = strconv.ParseInt(readFileTrim(filepath.Join(dir, "memory.current")), 10, 64)
	st.MemoryPeak, _ = strconv.ParseInt(readFileTrim(filepath.Join(dir, "memory.peak")), 10, 64)
	st.PidsCurrent, _ = strconv.ParseInt(readFileTrim(filepath.Join(dir, "pids.current")), 10, 64)
	for _, line := range strings.Split(readFileTrim(filepath.Join(dir, "cpu.stat")), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[0] == "usage_usec" {
			st.CPUUsageUsec, _ = strconv.ParseInt(f[1], 10, 64)
		}
	}
	for _, line := range strings.Split(readFileTrim(filepath.Join(dir, "memory.events")), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[0] == "oom_kill" {
			st.OOMKills, _ = strconv.ParseInt(f[1], 10, 64)
		}
	}
	return st
}

// ---------- OOM observer ----------
//
// The kernel does the killing (memory.max). This observer only records events
// for post-mortem visibility: when a zone's memory.events oom_kill counter
// increases, it appends a line to <zone>/logs/oom.log and writes last_oom.json
// with the kernel-provided counters.

func (m *cgroupObserver) run() {
	type seen struct {
		oom  int64
		peak int64
	}
	prev := map[string]seen{}
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for range t.C {
		for _, z := range m.d.zones.List() {
			st := cgroupReadStats(z.Name)
			if st == nil {
				continue
			}
			p := prev[z.Name]
			if p.oom == 0 && st.OOMKills > 0 {
				// first observation: only baseline if zone was just created
				// (oom_kill starts at 0, so any >0 is a new event)
			}
			if st.OOMKills > p.oom {
				now := time.Now().Format(time.RFC3339)
				msg := fmt.Sprintf("%s OOM: cgroup zone %s (id=%d) limit=%s oom_kill_count=%d memory_peak=%s memory_current=%s",
					now, z.Name, z.ID, fmtBytes(z.MemoryMax), st.OOMKills, fmtBytes(st.MemoryPeak), fmtBytes(st.MemoryCurrent))
				logf("%s", msg)
				if f, err := os.OpenFile(filepath.Join(z.LogsDir(), "oom.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
					_, _ = f.WriteString(msg + "\n")
					_ = f.Close()
				}
				writeLastOOM(z, oomRecord{
					Time: now, Zone: z.Name, ID: z.ID, UID: z.UID(),
					RSSBytes: st.MemoryPeak, Limit: z.MemoryMax,
					Kind: "cgroup", Exit: 137, VictimRSS: st.MemoryPeak,
					OOMKills: st.OOMKills,
				})
			}
			prev[z.Name] = seen{oom: st.OOMKills, peak: st.MemoryPeak}
		}
	}
}

type cgroupObserver struct {
	d *Daemon
}

// procHideSetup remounts /proc with hidepid=2 so processes in a zone uid
// (uid 1..N in the holder userns, outer 20001+...) can only see their own
// processes; root (uid 0, the operator) still sees everything. Also hides
// other uid processes from /proc/<pid>. Needs CAP_SYS_ADMIN (same as cgroup).
func procHideSetup() bool {
	err := unix.Mount("proc", "/proc", "proc", unix.MS_REMOUNT|unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "hidepid=2")
	if err != nil {
		logf("proc hidepid=2: remount failed: %v", err)
		return false
	}
	logf("proc hidepid=2: enabled (zone uids only see their own processes)")
	return true
}
