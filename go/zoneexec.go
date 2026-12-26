package main

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ---------- spawn zone process through ourselves ----------

func (d *Daemon) zoneCmd(z *Zone, cwd string, argv []string) (*exec.Cmd, error) {
	if err := d.ensureZoneNet(z); err != nil {
		return nil, err
	}
	f, err := d.ensureZoneNetns(z)
	if err != nil {
		return nil, err
	}
	args := []string{"__zone-exec", "--zone", z.Dir(), "--cwd", cwd,
		"--uid", strconv.Itoa(z.UID()), "--gid", strconv.Itoa(z.UID()),
		"--netfd", "3"}
	if cgEnabled {
		args = append(args, "--cgroup", z.Name)
	}
	args = append(args, "--")
	args = append(args, argv...)
	cmd := exec.Command(d.exe, args...)
	cmd.Env = zoneEnv(z)
	cmd.ExtraFiles = []*os.File{f}
	return cmd, nil
}

func (d *Daemon) execInZone(z *Zone, cwd string, argv []string, timeout time.Duration, stdout, stderr io.Writer) (int, error) {
	if cwd == "" {
		cwd = z.Dir()
	}
	ctx := context.Background()
	var cancel context.CancelFunc
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	cmd, err := d.zoneCmd(z, cwd, argv)
	if err != nil {
		return 1, err
	}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return 1, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
					return 128 + int(ws.Signal()), nil
				}
				return ee.ExitCode(), nil
			}
			return 1, err
		}
		return 0, nil
	case <-ctx.Done():
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
		return 124, nil
	}
}

// procUID returns the real uid of pid (outer uid as seen from the holder).
func procUID(pid int) int {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "status"))
	if err != nil {
		return -1
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "Uid:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				u, _ := strconv.Atoi(fields[1])
				return u
			}
		}
	}
	return -1
}

func killByUID(uid int) {
	self := os.Getpid()
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self || pid == 1 {
			continue
		}
		if procUID(pid) == uid {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

// killZoneProcesses kills every process whose outer uid is in the zone range.
func killZoneProcesses(max int) {
	if max <= 0 {
		max = uidMapCount
	}
	self := os.Getpid()
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self || pid == 1 {
			continue
		}
		uid := procUID(pid)
		if uid >= uidMapBase && uid < uidMapBase+max {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}
