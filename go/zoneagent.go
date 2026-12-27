package main

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ---------- per-zone agent lifecycle (opt-in) ----------
//
// A zone only runs a zone agent when the deployment asks for it, because the
// agent exists solely to serve a zonecode server. Configure with:
//
//   ZONE_AGENT=1            every zone gets an agent
//   ZONE_AGENT=zone001,web  only these zones get an agent
//   (unset / empty)         no agents; zones stay plain sandboxes
//
// Each agent listens on unix socket <ZONE_ROOT>/agents/<zone>.sock (0600). The
// daemon creates and binds the socket, then passes the listener fd into the
// zone's __zone-exec so the agent never writes outside its home (Landlock).
// The socket path is stable across restarts; zonecode connects to it as a
// normal worker-wire endpoint.

func agentSocketDir() string {
	return envOr("ZONE_AGENT_DIR", filepath.Join(zonesRoot, "agents"))
}

func agentSocketPath(zone string) string {
	return filepath.Join(agentSocketDir(), zone+".sock")
}

func agentEnabledFor(zone string) bool {
	v := strings.TrimSpace(os.Getenv("ZONE_AGENT"))
	if v == "" {
		return false
	}
	if v == "1" || v == "true" || v == "all" || v == "*" {
		return true
	}
	for _, name := range strings.Split(v, ",") {
		if strings.TrimSpace(name) == zone {
			return true
		}
	}
	return false
}

// ensureZoneAgent starts the zone's agent if it is enabled and not running.
func (d *Daemon) ensureZoneAgent(z *Zone) {
	if !agentEnabledFor(z.Name) {
		return
	}
	d.mu.Lock()
	if _, ok := d.agents[z.Name]; ok {
		d.mu.Unlock()
		return
	}
	d.mu.Unlock()

	if err := os.MkdirAll(agentSocketDir(), 0o700); err != nil {
		logf("WARN: zone %s: agent dir: %v", z.Name, err)
		return
	}
	sock := agentSocketPath(z.Name)
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		logf("WARN: zone %s: agent listen %s: %v", z.Name, sock, err)
		return
	}
	_ = os.Chmod(sock, 0o600)
	// File() returns a dup of the listening fd; closing the listener must not
	// unlink the socket path the agent keeps serving on.
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	lnFile, err := ln.(*net.UnixListener).File()
	_ = ln.Close()
	if err != nil {
		logf("WARN: zone %s: agent listener fd: %v", z.Name, err)
		return
	}

	cmd, err := d.zoneAgentCmd(z, lnFile)
	if err != nil {
		_ = lnFile.Close()
		logf("WARN: zone %s: agent cmd: %v", z.Name, err)
		_ = os.Remove(sock)
		return
	}
	logPath := filepath.Join(z.LogsDir(), "agent.log")
	lf, lerr := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if lerr == nil {
		cmd.Stdout = lf
		cmd.Stderr = lf
		defer lf.Close()
	}
	err = cmd.Start()
	// Close our copy of the listener only after Start dup'ed it into the child.
	_ = lnFile.Close()
	if err != nil {
		logf("WARN: zone %s: agent start: %v", z.Name, err)
		_ = os.Remove(sock)
		return
	}
	d.mu.Lock()
	d.agents[z.Name] = cmd
	d.mu.Unlock()
	logf("zone %s: agent started pid=%d socket=%s", z.Name, cmd.Process.Pid, sock)
	go func() {
		_ = cmd.Wait()
		d.mu.Lock()
		if d.agents[z.Name] == cmd {
			delete(d.agents, z.Name)
		}
		d.mu.Unlock()
	}()
}

// stopZoneAgent stops a zone's agent (if running) and removes its socket.
func (d *Daemon) stopZoneAgent(name string) {
	d.mu.Lock()
	cmd, ok := d.agents[name]
	if ok {
		delete(d.agents, name)
	}
	d.mu.Unlock()
	if ok && cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	_ = os.Remove(agentSocketPath(name))
}

// stopAllAgents is called on daemon shutdown.
func (d *Daemon) stopAllAgents() {
	d.mu.Lock()
	names := make([]string, 0, len(d.agents))
	for name := range d.agents {
		names = append(names, name)
	}
	d.mu.Unlock()
	for _, name := range names {
		d.stopZoneAgent(name)
	}
}

var _ = fmt.Sprintf
var _ = time.Now
