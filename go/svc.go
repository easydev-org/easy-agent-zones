package main

import (
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ---------- per-zone services ----------

func listZoneServices(z *Zone) []string {
	sd := z.SvcDir()
	entries, err := os.ReadDir(sd)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if !nameRe.MatchString(name) || !e.IsDir() {
			continue
		}
		if fi, err := os.Stat(filepath.Join(sd, name, "run")); err == nil && !fi.IsDir() {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func (d *Daemon) ensureZoneServices(z *Zone) {
	names := listZoneServices(z)
	if len(names) == 0 {
		return
	}
	d.mu.Lock()
	if _, ok := d.children[z.Name]; ok {
		d.mu.Unlock()
		return
	}
	d.mu.Unlock()

	cmd, err := d.zoneCmd(z, z.Dir(), []string{"runsvdir", "-P", z.SvcDir()})
	if err != nil {
		logf("WARN: zone %s: runsvdir cmd: %v", z.Name, err)
		return
	}
	logPath := filepath.Join(z.LogsDir(), "runsvdir.log")
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err == nil {
		cmd.Stdout = lf
		cmd.Stderr = lf
		defer lf.Close()
	}
	if err := cmd.Start(); err != nil {
		logf("WARN: zone %s: runsvdir start: %v", z.Name, err)
		return
	}
	d.mu.Lock()
	d.children[z.Name] = cmd
	d.mu.Unlock()
	logf("zone %s: runsvdir started pid=%d services=%v", z.Name, cmd.Process.Pid, names)
	go func() {
		_ = cmd.Wait()
		d.mu.Lock()
		if d.children[z.Name] == cmd {
			delete(d.children, z.Name)
		}
		d.mu.Unlock()
	}()
}

// ---------- service operations ----------

func shellQuote(args []string) string {
	parts := make([]string, len(args))
	for i, a := range args {
		parts[i] = "'" + strings.ReplaceAll(a, "'", "'\"'\"'") + "'"
	}
	return strings.Join(parts, " ")
}

func (d *Daemon) svcList(z *Zone) apiResponse {
	names := listZoneServices(z)
	if len(names) == 0 {
		return apiResponse{OK: true, Services: []map[string]any{}}
	}
	sd := z.SvcDir()
	argv := append([]string{"sv", "status"}, func() []string {
		var p []string
		for _, x := range names {
			p = append(p, filepath.Join(sd, x))
		}
		return p
	}()...)
	var out, errb strings.Builder
	_, _ = d.execInZone(z, "", argv, 15*time.Second, &out, &errb)
	statusLines := []string{}
	for _, l := range strings.Split(out.String(), "\n") {
		if strings.TrimSpace(l) != "" {
			statusLines = append(statusLines, l)
		}
	}
	var res []map[string]any
	for _, name := range names {
		path := filepath.Join(sd, name)
		line := ""
		for _, l := range statusLines {
			if strings.Contains(l, path) {
				line = l
				break
			}
		}
		_, downErr := os.Stat(filepath.Join(path, "down"))
		res = append(res, map[string]any{"name": name, "down": downErr == nil, "status": line})
	}
	return apiResponse{OK: true, Services: res}
}

func (d *Daemon) svcAdd(z *Zone, name string, cmd []string) apiResponse {
	if !nameRe.MatchString(name) {
		return apiResponse{OK: false, Error: "invalid service name"}
	}
	if len(cmd) == 0 {
		return apiResponse{OK: false, Error: "empty command"}
	}
	if err := createZoneDir(z); err != nil {
		return apiResponse{OK: false, Error: err.Error()}
	}
	uid := z.UID()
	dir := filepath.Join(z.SvcDir(), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return apiResponse{OK: false, Error: err.Error()}
	}
	_ = os.Chmod(dir, 0o755)
	_ = os.Chown(dir, uid, uid)
	content := "#!/bin/sh\ncd \"$HOME\"\nexec " + shellQuote(cmd) + " >> $HOME/logs/" + name + ".log 2>&1\n"
	runPath := filepath.Join(dir, "run")
	if err := os.WriteFile(runPath, []byte(content), 0o755); err != nil {
		return apiResponse{OK: false, Error: err.Error()}
	}
	_ = os.Chmod(runPath, 0o755)
	_ = os.Chown(runPath, uid, uid)
	d.ensureZoneServices(z)
	runsvdir := 0
	d.mu.Lock()
	if c, ok := d.children[z.Name]; ok && c.Process != nil {
		runsvdir = c.Process.Pid
	}
	d.mu.Unlock()
	return apiResponse{OK: true, Service: name, Runsvdir: runsvdir, Path: dir}
}

func (d *Daemon) svcDel(z *Zone, name string) apiResponse {
	if !nameRe.MatchString(name) {
		return apiResponse{OK: false, Error: "invalid service name"}
	}
	dir := filepath.Join(z.SvcDir(), name)
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return apiResponse{OK: false, Error: "not found"}
	}
	_, _ = d.execInZone(z, "", []string{"sv", "-w", "3", "down", dir}, 10*time.Second, io.Discard, io.Discard)
	if err := os.RemoveAll(dir); err != nil {
		return apiResponse{OK: false, Error: err.Error()}
	}
	return apiResponse{OK: true}
}

func (d *Daemon) svcCtl(z *Zone, name, action string) apiResponse {
	if !nameRe.MatchString(name) {
		return apiResponse{OK: false, Error: "invalid service name"}
	}
	dir := filepath.Join(z.SvcDir(), name)
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return apiResponse{OK: false, Error: "not found"}
	}
	down := filepath.Join(dir, "down")
	switch action {
	case "enable", "disable":
		if action == "disable" {
			_ = os.WriteFile(down, nil, 0o644)
			_ = os.Chown(down, z.UID(), z.UID())
			_, _ = d.execInZone(z, "", []string{"sv", "-w", "3", "down", dir}, 10*time.Second, io.Discard, io.Discard)
		} else {
			_ = os.Remove(down)
			_, _ = d.execInZone(z, "", []string{"sv", "up", dir}, 10*time.Second, io.Discard, io.Discard)
		}
		return apiResponse{OK: true, Action: action}
	case "start", "stop", "restart", "status", "up", "down", "once", "term", "hup":
		var out, errb strings.Builder
		rc, _ := d.execInZone(z, "", []string{"sv", "-w", "5", action, dir}, 15*time.Second, &out, &errb)
		return apiResponse{OK: rc == 0, RC: rc, Stdout: out.String(), Stderr: errb.String()}
	default:
		return apiResponse{OK: false, Error: "unsupported action"}
	}
}

func (d *Daemon) svcLogs(z *Zone, name string, lines int) apiResponse {
	if !nameRe.MatchString(name) {
		return apiResponse{OK: false, Error: "invalid service name"}
	}
	p := filepath.Join(z.LogsDir(), name+".log")
	data, err := os.ReadFile(p)
	if err != nil {
		return apiResponse{OK: false, Error: "no log file " + p}
	}
	all := strings.Split(string(data), "\n")
	if lines <= 0 {
		lines = 100
	}
	if len(all) > 0 && all[len(all)-1] == "" {
		all = all[:len(all)-1]
	}
	if len(all) > lines {
		all = all[len(all)-lines:]
	}
	return apiResponse{OK: true, Lines: all}
}
