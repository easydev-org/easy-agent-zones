package main

import (
	"context"
	"fmt"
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

// zoneCmd builds the re-exec command that enters the zone (netns, uid,
// Landlock, cgroup) and runs argv. extraEnv is appended after the zone's own
// environment so callers (the socket API) can pass a small whitelist without
// inheriting the daemon's environment.
func (d *Daemon) zoneCmd(z *Zone, cwd string, argv []string, extraEnv ...string) (*exec.Cmd, error) {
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
	cmd.Env = append(zoneEnv(z), extraEnv...)
	cmd.ExtraFiles = []*os.File{f}
	return cmd, nil
}

// zonePath returns the absolute path of p inside the zone and verifies that it
// (lexically) stays below the zone home. Symlinks are confined by Landlock.
func zonePath(z *Zone, p string) (string, error) {
	home := filepath.Clean(z.Dir())
	if p == "" {
		return home, nil
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(home, p)
	}
	p = filepath.Clean(p)
	if p != home && !strings.HasPrefix(p, home+"/") {
		return "", fmt.Errorf("path %q is outside zone %q (%s)", p, z.Name, home)
	}
	return p, nil
}

// zoneEnvOverrides turns a map of caller-supplied env vars into KEY=VALUE
// entries. Only a whitelist is accepted; HOME/PATH/TMPDIR/NIX_REMOTE and the
// ZONE_* variables always come from zoneEnv and cannot be overridden.
func zoneEnvOverrides(z *Zone, env map[string]string) []string {
	allowed := map[string]bool{
		"LANG": true, "LC_ALL": true, "LC_CTYPE": true, "TZ": true,
		"ZONECODE_CLIENT": true, "ZONECODE_TERMINAL": true,
		"TERM": true, "COLORTERM": true, "NO_COLOR": true,
		"HTTP_PROXY": true, "HTTPS_PROXY": true, "NO_PROXY": true,
		"http_proxy": true, "https_proxy": true, "no_proxy": true,
		"GIT_AUTHOR_NAME": true, "GIT_AUTHOR_EMAIL": true,
		"GIT_COMMITTER_NAME": true, "GIT_COMMITTER_EMAIL": true,
	}
	var out []string
	for k, v := range env {
		if allowed[k] && !strings.ContainsAny(v, "\x00\n") {
			out = append(out, k+"="+v)
		}
	}
	return out
}

// zoneCwd validates a caller-supplied cwd (defaulting to the zone home).
func zoneCwd(z *Zone, cwd string) (string, error) {
	if cwd == "" {
		return z.Dir(), nil
	}
	p, err := zonePath(z, cwd)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(p)
	if err != nil {
		return "", fmt.Errorf("cwd %s: %w", p, err)
	}
	if !st.IsDir() {
		return "", fmt.Errorf("cwd %s is not a directory", p)
	}
	return p, nil
}

// spawnOutputScript mirrors zonecode's execSpawnToFile wrapper: the zone's own
// sh creates the output directory and redirects merged output into it, then
// execs the command. Only a failure before the redirection reaches our pipe.
const spawnOutputScript = `
out=$1
shift
(umask 077 && command -p mkdir -p -- "$(command -p dirname -- "$out")") || exit 1
mask=$(umask); umask 077; set -C
exec >"$out" 2>&1
set +C; umask "$mask"
exec "$@"
`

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
