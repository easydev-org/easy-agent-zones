package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

// ---------- socket API ----------

type apiRequest = apiRequestExt

type apiResponse struct {
	OK       bool             `json:"ok"`
	Error    string           `json:"error,omitempty"`
	PID      int              `json:"pid,omitempty"`
	Zones    int              `json:"zones,omitempty"`
	Keepers  int              `json:"keepers,omitempty"`
	Count    int              `json:"count,omitempty"`
	RC       int              `json:"rc,omitempty"`
	Stdout   string           `json:"stdout,omitempty"`
	Stderr   string           `json:"stderr,omitempty"`
	Services []map[string]any `json:"services,omitempty"`
	Service  string           `json:"service,omitempty"`
	Runsvdir int              `json:"runsvdir,omitempty"`
	Path     string           `json:"path,omitempty"`
	Lines    []string         `json:"lines,omitempty"`
	Action   string           `json:"action,omitempty"`
	Names    []string         `json:"names,omitempty"`
	ID       int              `json:"id,omitempty"`
	IP       string           `json:"ip,omitempty"`
	Limits   []zoneLimits     `json:"limits,omitempty"`
	Zone     string           `json:"zone,omitempty"`
	LastOOM  *oomRecord       `json:"last_oom,omitempty"`

	// fs helper / spawn / zone_info responses
	ErrCode   string    `json:"err_code,omitempty"`
	Actual    string    `json:"actual,omitempty"`
	Info      *fsInfo   `json:"info,omitempty"`
	Data      []byte    `json:"data,omitempty"`
	Entries   []fsEntry `json:"entries,omitempty"`
	SpawnID   string    `json:"spawn_id,omitempty"`
	Code      *int      `json:"code,omitempty"`
	SignalOut string    `json:"signal_out,omitempty"`
	OutputErr string    `json:"output_error,omitempty"`
	Exited    bool      `json:"exited,omitempty"`
	Found     bool      `json:"found,omitempty"`
	Home      string    `json:"home,omitempty"`
	MemoryMax int64     `json:"memory_max,omitempty"`
	CPUMax    float64   `json:"cpu_max,omitempty"`
	PidsMax   int64     `json:"pids_max,omitempty"`
}

type zoneLimits struct {
	Name      string       `json:"name"`
	ID        int          `json:"id"`
	IP        string       `json:"ip"`
	MemoryMax int64        `json:"memory_max"`
	CPUMax    float64      `json:"cpu_max"`
	PidsMax   int64        `json:"pids_max"`
	LastOOM   *oomRecord   `json:"last_oom,omitempty"`
	Stats     *cgroupStats `json:"stats,omitempty"`
}

func (d *Daemon) zoneStats(z *Zone) *cgroupStats {
	if !cgEnabled {
		return nil
	}
	return cgStats(z.Name)
}

func (d *Daemon) lastOOM(z *Zone) *oomRecord {
	b, err := os.ReadFile(filepath.Join(z.Dir(), "last_oom.json"))
	if err != nil {
		return nil
	}
	var r oomRecord
	if json.Unmarshal(b, &r) != nil {
		return nil
	}
	return &r
}

func (d *Daemon) serveSocket() error {
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return err
	}
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return fmt.Errorf("listen %s: %w", sockPath, err)
	}
	// Only root (the operator / zonectl) may talk to the control socket;
	// zone processes run as uid 1..N and must not control other zones.
	_ = os.Chmod(sockPath, 0o600)
	logf("listening on %s", sockPath)
	for {
		c, err := ln.Accept()
		if err != nil {
			continue
		}
		go d.handleClient(c)
	}
}

func readInitialJSON(c net.Conn) (*apiRequest, *bufio.Reader, error) {
	br := bufio.NewReaderSize(c, 64*1024)
	line, err := br.ReadBytes('\n')
	if err != nil {
		return nil, nil, err
	}
	if len(line) > 1<<20 {
		return nil, nil, fmt.Errorf("request too large")
	}
	var req apiRequest
	if err := json.Unmarshal(line, &req); err != nil {
		return nil, nil, err
	}
	return &req, br, nil
}

func writeJSON(c net.Conn, v any) {
	b, _ := json.Marshal(v)
	b = append(b, '\n')
	_, _ = c.Write(b)
}

func (d *Daemon) requireZone(c net.Conn, name string) *Zone {
	z := d.zones.Get(name)
	if z == nil {
		writeJSON(c, apiResponse{OK: false, Error: fmt.Sprintf("zone %q not found (create with: zone-daemon add %s)", name, name)})
		return nil
	}
	return z
}

// peerUID returns the uid of the peer of a Unix socket connection.
func peerUID(c net.Conn) (int, bool) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return -1, false
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return -1, false
	}
	uid := -1
	got := false
	_ = raw.Control(func(fd uintptr) {
		cred, err := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		if err == nil {
			uid = int(cred.Uid)
			got = true
		}
	})
	return uid, got
}

func (d *Daemon) handleClient(c net.Conn) {
	defer c.Close()
	if uid, ok := peerUID(c); ok && uid != 0 {
		// Reject non-root clients (zone processes).
		writeJSON(c, apiResponse{OK: false, Error: "permission denied: control socket is root-only"})
		return
	}
	req, br, err := readInitialJSON(c)
	if err != nil {
		return
	}
	switch req.Op {
	case "ping":
		writeJSON(c, apiResponse{OK: true, PID: os.Getpid()})
	case "status":
		var names []string
		for _, z := range d.zones.List() {
			names = append(names, z.Name+":"+z.IP())
		}
		n := d.zones.Count()
		writeJSON(c, apiResponse{OK: true, Zones: n, Keepers: n, Names: names})
	case "list":
		var names []string
		var lims []zoneLimits
		for _, z := range d.zones.List() {
			names = append(names, fmt.Sprintf("%s\t%d\t%s", z.Name, z.ID, z.IP()))
			lims = append(lims, zoneLimits{Name: z.Name, ID: z.ID, IP: z.IP(),
				MemoryMax: z.MemoryMax, CPUMax: z.CPUMax, PidsMax: z.PidsMax, LastOOM: d.lastOOM(z), Stats: d.zoneStats(z)})
		}
		writeJSON(c, apiResponse{OK: true, Names: names, Limits: lims})
	case "oomlog":
		z := d.requireZone(c, req.Zone)
		if z == nil {
			return
		}
		p := filepath.Join(z.LogsDir(), "oom.log")
		data, _ := os.ReadFile(p)
		var lines []string
		for _, l := range strings.Split(string(data), "\n") {
			if strings.TrimSpace(l) != "" {
				lines = append(lines, l)
			}
		}
		if req.Lines > 0 && len(lines) > req.Lines {
			lines = lines[len(lines)-req.Lines:]
		}
		writeJSON(c, apiResponse{OK: true, Lines: lines, Zone: z.Name, LastOOM: d.lastOOM(z)})
	case "limits":
		if req.Zone == "" {
			var lims []zoneLimits
			for _, z := range d.zones.List() {
				lims = append(lims, zoneLimits{Name: z.Name, ID: z.ID, IP: z.IP(),
					MemoryMax: z.MemoryMax, CPUMax: z.CPUMax, PidsMax: z.PidsMax, LastOOM: d.lastOOM(z), Stats: d.zoneStats(z)})
			}
			writeJSON(c, apiResponse{OK: true, Limits: lims})
			return
		}
		z := d.requireZone(c, req.Zone)
		if z == nil {
			return
		}
		mem, cpu, pids := z.MemoryMax, z.CPUMax, z.PidsMax
		if req.HasMem {
			mem = req.MemoryMax
		}
		if req.HasCPU {
			cpu = req.CPUMax
		}
		if req.HasPids {
			pids = req.PidsMax
		}
		if err := d.zones.SetLimits(z.Name, mem, cpu, pids); err != nil {
			writeJSON(c, apiResponse{OK: false, Error: err.Error()})
			return
		}
		if cgEnabled {
			if err := cgApply(z.Name, mem, cpu, pids); err != nil {
				writeJSON(c, apiResponse{OK: false, Error: "cgroup apply: " + err.Error()})
				return
			}
		}
		writeJSON(c, apiResponse{OK: true, Limits: []zoneLimits{{Name: z.Name, ID: z.ID, IP: z.IP(),
			MemoryMax: z.MemoryMax, CPUMax: z.CPUMax, PidsMax: z.PidsMax, LastOOM: d.lastOOM(z), Stats: d.zoneStats(z)}}})
	case "add":
		z, err := d.addZone(req.Zone)
		if err != nil {
			writeJSON(c, apiResponse{OK: false, Error: err.Error()})
			return
		}
		mem, cpu, pids := z.MemoryMax, z.CPUMax, z.PidsMax
		if req.HasMem {
			mem = req.MemoryMax
		}
		if req.HasCPU {
			cpu = req.CPUMax
		}
		if req.HasPids {
			pids = req.PidsMax
		}
		if req.HasMem || req.HasCPU || req.HasPids {
			_ = d.zones.SetLimits(z.Name, mem, cpu, pids)
			if cgEnabled {
				if err := cgApply(z.Name, mem, cpu, pids); err != nil {
					writeJSON(c, apiResponse{OK: false, Error: "cgroup apply: " + err.Error()})
					return
				}
			}
		}
		writeJSON(c, apiResponse{OK: true, Count: z.ID, IP: z.IP()})
	case "del":
		if err := d.deleteZone(req.Zone, req.KeepFiles); err != nil {
			writeJSON(c, apiResponse{OK: false, Error: err.Error()})
			return
		}
		writeJSON(c, apiResponse{OK: true})
	case "start":
		count := req.Count
		if count <= 0 {
			count = defaultZones
		}
		if err := d.startAll(count); err != nil {
			writeJSON(c, apiResponse{OK: false, Error: err.Error()})
			return
		}
		writeJSON(c, apiResponse{OK: true, Count: count})
	case "debug":
		cmd := req.Cmd
		if len(cmd) == 0 {
			cmd = []string{"sh", "-c", "ip addr"}
		}
		out, err := exec.Command(cmd[0], cmd[1:]...).CombinedOutput()
		resp := apiResponse{OK: true, Stdout: string(out)}
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				resp.RC = ee.ExitCode()
			} else {
				resp.RC = 1
				resp.Stderr = err.Error()
			}
		}
		writeJSON(c, resp)
	case "exec":
		d.apiExec(c, req)
	case "enter":
		d.apiEnter(c, br, req)
	case "fs":
		d.apiFs(c, req)
	case "zone_info":
		d.apiZoneInfo(c, req)
	case "spawn_to_file":
		d.apiSpawnToFile(c, req)
	case "spawn":
		d.apiSpawn(c, br, req)
	case "wait":
		d.apiWait(c, req)
	case "signal":
		d.apiSignal(c, req)
	case "svc_list":
		z := d.requireZone(c, req.Zone)
		if z != nil {
			writeJSON(c, d.svcList(z))
		}
	case "svc_add":
		z := d.requireZone(c, req.Zone)
		if z != nil {
			writeJSON(c, d.svcAdd(z, req.Name, req.Cmd))
		}
	case "svc_del":
		z := d.requireZone(c, req.Zone)
		if z != nil {
			writeJSON(c, d.svcDel(z, req.Name))
		}
	case "svc_ctl":
		z := d.requireZone(c, req.Zone)
		if z != nil {
			writeJSON(c, d.svcCtl(z, req.Name, req.Action))
		}
	case "svc_logs":
		z := d.requireZone(c, req.Zone)
		if z != nil {
			writeJSON(c, d.svcLogs(z, req.Name, req.Lines))
		}
	default:
		writeJSON(c, apiResponse{OK: false, Error: "unknown op"})
	}
}

func (d *Daemon) apiExec(c net.Conn, req *apiRequest) {
	z := d.requireZone(c, req.Zone)
	if z == nil {
		return
	}
	cwd := req.Cwd
	if cwd == "" {
		cwd = z.Dir()
	}
	var out, errb strings.Builder
	rc, err := d.execInZone(z, cwd, req.Cmd, 0, &out, &errb)
	if err != nil {
		writeJSON(c, apiResponse{OK: false, Error: err.Error()})
		return
	}
	writeJSON(c, apiResponse{OK: true, RC: rc, Stdout: out.String(), Stderr: errb.String()})
}

func (d *Daemon) apiEnter(c net.Conn, br *bufio.Reader, req *apiRequest) {
	z := d.requireZone(c, req.Zone)
	if z == nil {
		return
	}
	cmd, err := d.zoneCmd(z, z.Dir(), []string{"bash", "-l"})
	if err != nil {
		return
	}
	rows, cols := uint16(req.Rows), uint16(req.Cols)
	if rows == 0 {
		rows = 24
	}
	if cols == 0 {
		cols = 80
	}
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: rows, Cols: cols})
	if err != nil {
		logf("enter zone %s: pty start: %v", z.Name, err)
		return
	}
	defer func() {
		_ = ptmx.Close()
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Process.Kill()
		}
	}()
	go func() {
		_, _ = io.Copy(ptmx, br)
	}()
	_, _ = io.Copy(c, ptmx)
}
