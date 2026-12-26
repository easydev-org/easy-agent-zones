package main

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// ---------- spawn / fs socket ops (used by the opencode zone provider) ----------
//
// These extend the root-only control socket with the primitives opencode's
// EnvironmentDriver needs:
//
//   fs             one in-zone filesystem operation (runs the __fshelper
//                  subcommand through __zone-exec: zone uid + Landlock)
//   spawn          streaming command in the zone (NDJSON frames on the same
//                  connection: stdout/stderr/exit, stdin/signal frames in)
//   spawn_to_file  detached command whose merged output is written to a file
//                  inside the zone home, tracked by spawn_id for wait/signal
//   wait/signal    control a spawned process
//   zone_info      zone metadata for session binding validation
//
// None of these accept arbitrary environment from the caller: env overrides are
// whitelisted by zoneEnvOverrides and the zone's own env always wins / comes
// first so nothing from the daemon's (root) environment leaks into a zone.

type apiRequestExt struct {
	fsHelperRequest
	Op         string            `json:"op"`
	Zone       string            `json:"zone"`
	Cwd        string            `json:"cwd,omitempty"`
	Cmd        []string          `json:"cmd,omitempty"`
	Count      int               `json:"count,omitempty"`
	Name       string            `json:"name,omitempty"`
	Action     string            `json:"action,omitempty"`
	Lines      int               `json:"lines,omitempty"`
	Rows       int               `json:"rows,omitempty"`
	Cols       int               `json:"cols,omitempty"`
	KeepFiles  bool              `json:"keep_files,omitempty"`
	FsOp       string            `json:"fs_op,omitempty"`
	OutputFile string            `json:"output_file,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	SpawnID    string            `json:"spawn_id,omitempty"`
	Sig        string            `json:"signal,omitempty"`
	Stdout     string            `json:"stdout,omitempty"`
	Stderr     string            `json:"stderr,omitempty"`
	Event      string            `json:"event,omitempty"`
	Code       *int              `json:"code,omitempty"`
	SignalOut  string            `json:"signal_out,omitempty"`
	OutputErr  string            `json:"output_error,omitempty"`
	Exited     bool              `json:"exited,omitempty"`
	Found      bool              `json:"found,omitempty"`
	Home       string            `json:"home,omitempty"`
	MemoryMax  int64             `json:"memory_max,omitempty"`
	CPUMax     float64           `json:"cpu_max,omitempty"`
	PidsMax    int64             `json:"pids_max,omitempty"`
	HasMem     bool              `json:"has_mem,omitempty"`
	HasCPU     bool              `json:"has_cpu,omitempty"`
	HasPids    bool              `json:"has_pids,omitempty"`
}

// spawnProc is a process started by spawn_to_file (tracked for wait/signal).
type spawnProc struct {
	cmd       *exec.Cmd
	done      chan struct{}
	mu        sync.Mutex
	rc        int
	signal    string
	outputErr string
	exited    bool
	started   time.Time
}

func spawnSignalName(sig syscall.Signal) string {
	switch sig {
	case syscall.SIGTERM:
		return "SIGTERM"
	case syscall.SIGKILL:
		return "SIGKILL"
	case syscall.SIGINT:
		return "SIGINT"
	case syscall.SIGHUP:
		return "SIGHUP"
	case syscall.SIGQUIT:
		return "SIGQUIT"
	case syscall.SIGUSR1:
		return "SIGUSR1"
	case syscall.SIGUSR2:
		return "SIGUSR2"
	case syscall.SIGABRT:
		return "SIGABRT"
	default:
		return sig.String()
	}
}

func parseSpawnSignal(name string) syscall.Signal {
	name = strings.ToUpper(strings.TrimSpace(name))
	name = strings.TrimPrefix(name, "SIG")
	switch name {
	case "TERM":
		return syscall.SIGTERM
	case "KILL":
		return syscall.SIGKILL
	case "INT":
		return syscall.SIGINT
	case "HUP":
		return syscall.SIGHUP
	case "QUIT":
		return syscall.SIGQUIT
	case "USR1":
		return syscall.SIGUSR1
	case "USR2":
		return syscall.SIGUSR2
	case "ABRT":
		return syscall.SIGABRT
	default:
		return syscall.SIGTERM
	}
}

// spawnOutputScript mirrors opencode's execSpawnToFile wrapper: the zone's own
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

var spawnSeq uint64

func (d *Daemon) nextSpawnID() string {
	n := atomic.AddUint64(&spawnSeq, 1)
	return fmt.Sprintf("sp%d-%d", os.Getpid(), n)
}

// ensureSpawnMap lazily initialises the daemon's spawn registry.
func (d *Daemon) spawnRegistry() map[string]*spawnProc {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.spawns == nil {
		d.spawns = map[string]*spawnProc{}
	}
	return d.spawns
}

// apiFs runs one filesystem operation through the __fshelper re-exec inside the
// zone (uid + Landlock + netns + cgroup).
func (d *Daemon) apiFs(c net.Conn, req *apiRequestExt) {
	z := d.requireZoneConn(c, req.Zone)
	if z == nil {
		return
	}
	op := req.FsOp
	if op == "" {
		op = req.Op
	}
	if op == "" || op == "fs" {
		writeJSON(c, apiResponse{OK: false, Error: "missing fs_op"})
		return
	}
	path := req.Path
	if path == "" {
		path = z.Dir()
	} else if !filepath.IsAbs(path) {
		path = filepath.Join(z.Dir(), path)
	}
	if _, err := zonePath(z, path); err != nil {
		writeJSON(c, apiResponse{OK: false, Error: err.Error()})
		return
	}
	if req.Dest != "" {
		if _, err := zonePath(z, req.Dest); err != nil {
			writeJSON(c, apiResponse{OK: false, Error: err.Error()})
			return
		}
	}
	helperReq := fsHelperRequest{
		Op:     op,
		Path:   path,
		Dest:   req.Dest,
		Offset: req.Offset,
		Length: req.Length,
		Range:  req.Range,
		Follow: req.Follow,
		Data:   req.Data,
	}
	if req.Dest != "" && !filepath.IsAbs(req.Dest) {
		helperReq.Dest = filepath.Join(z.Dir(), req.Dest)
	}
	if helperReq.Op == "move" {
		// A relative dest is joined above; the helper itself handles an existing
		// target directory by appending the source basename.
	}
	body, _ := json.Marshal(helperReq)
	cmd, err := d.zoneCmd(z, z.Dir(), []string{d.exe, "__fshelper"}, zoneEnvOverrides(z, req.Env)...)
	if err != nil {
		writeJSON(c, apiResponse{OK: false, Error: err.Error()})
		return
	}
	cmd.Stdin = strings.NewReader(string(body))
	var out, errb strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			writeJSON(c, apiResponse{OK: false, Error: fmt.Sprintf("fs helper exited %d: %s", ee.ExitCode(), strings.TrimSpace(errb.String()))})
			return
		}
		writeJSON(c, apiResponse{OK: false, Error: err.Error()})
		return
	}
	resp := &fsHelperResponse{}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out.String())), resp); err != nil {
		writeJSON(c, apiResponse{OK: false, Error: "invalid fs helper response: " + err.Error()})
		return
	}
	writeJSON(c, apiResponse{
		OK:      resp.OK,
		Error:   resp.Error,
		ErrCode: resp.ErrCode,
		Actual:  resp.Actual,
		Info:    resp.Info,
		Data:    resp.Data,
		Entries: resp.Entries,
		Path:    resp.Path,
	})
}

func (d *Daemon) requireZoneConn(c net.Conn, name string) *Zone {
	z := d.zones.Get(name)
	if z == nil {
		writeJSON(c, apiResponse{OK: false, Error: fmt.Sprintf("zone %q not found", name)})
		return nil
	}
	return z
}

func (d *Daemon) apiZoneInfo(c net.Conn, req *apiRequestExt) {
	z := d.zones.Get(req.Zone)
	if z == nil {
		writeJSON(c, apiResponse{OK: false, Error: fmt.Sprintf("zone %q not found", req.Zone)})
		return
	}
	writeJSON(c, apiResponse{OK: true, Found: true, Zone: z.Name, ID: z.ID, IP: z.IP(), Home: z.Dir(),
		MemoryMax: z.MemoryMax, CPUMax: z.CPUMax, PidsMax: z.PidsMax})
}

// apiSpawnToFile starts a detached zone command writing merged output to
// output_file, returning a spawn_id that wait/signal address.
func (d *Daemon) apiSpawnToFile(c net.Conn, req *apiRequestExt) {
	z := d.requireZoneConn(c, req.Zone)
	if z == nil {
		return
	}
	if len(req.Cmd) == 0 {
		writeJSON(c, apiResponse{OK: false, Error: "empty cmd"})
		return
	}
	cwd, err := zoneCwd(z, req.Cwd)
	if err != nil {
		writeJSON(c, apiResponse{OK: false, Error: err.Error()})
		return
	}
	outFile := req.OutputFile
	if outFile == "" {
		writeJSON(c, apiResponse{OK: false, Error: "missing output_file"})
		return
	}
	if !filepath.IsAbs(outFile) {
		outFile = filepath.Join(z.Dir(), outFile)
	}
	outFile = filepath.Clean(outFile)
	home := filepath.Clean(z.Dir())
	if outFile != home && !strings.HasPrefix(outFile, home+"/") {
		writeJSON(c, apiResponse{OK: false, Error: fmt.Sprintf("output_file %q is outside zone home %s", outFile, home)})
		return
	}
	if strings.HasPrefix(req.Cmd[0], "-") {
		writeJSON(c, apiResponse{OK: false, Error: "command may not start with '-'"})
		return
	}
	argv := append([]string{"sh", "-c", spawnOutputScript, "sh", outFile}, req.Cmd...)
	cmd, err := d.zoneCmd(z, cwd, argv, zoneEnvOverrides(z, req.Env)...)
	if err != nil {
		writeJSON(c, apiResponse{OK: false, Error: err.Error()})
		return
	}
	var errb strings.Builder
	cmd.Stdout = nil
	cmd.Stderr = &errb
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		writeJSON(c, apiResponse{OK: false, Error: err.Error()})
		return
	}
	sp := &spawnProc{cmd: cmd, done: make(chan struct{}), started: time.Now()}
	id := d.nextSpawnID()
	reg := d.spawnRegistry()
	d.mu.Lock()
	reg[id] = sp
	d.mu.Unlock()
	go func() {
		err := cmd.Wait()
		rc := 0
		sigName := ""
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
					rc = 128 + int(ws.Signal())
					sigName = spawnSignalName(ws.Signal())
				} else {
					rc = ee.ExitCode()
				}
			} else {
				rc = 1
			}
		}
		sp.mu.Lock()
		sp.rc = rc
		sp.signal = sigName
		sp.outputErr = strings.TrimSpace(errb.String())
		sp.exited = true
		sp.mu.Unlock()
		close(sp.done)
	}()
	writeJSON(c, apiResponse{OK: true, SpawnID: id, PID: cmd.Process.Pid})
}

func (d *Daemon) lookupSpawn(id string) *spawnProc {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.spawns == nil {
		return nil
	}
	return d.spawns[id]
}

func (d *Daemon) apiWait(c net.Conn, req *apiRequestExt) {
	sp := d.lookupSpawn(req.SpawnID)
	if sp == nil {
		writeJSON(c, apiResponse{OK: false, Error: "unknown spawn_id"})
		return
	}
	<-sp.done
	sp.mu.Lock()
	rc := sp.rc
	sig := sp.signal
	oerr := sp.outputErr
	sp.mu.Unlock()
	code := rc
	writeJSON(c, apiResponse{OK: true, SpawnID: req.SpawnID, RC: rc, Code: &code, SignalOut: sig, OutputErr: oerr, Exited: true})
}

func (d *Daemon) apiSignal(c net.Conn, req *apiRequestExt) {
	sp := d.lookupSpawn(req.SpawnID)
	if sp == nil {
		writeJSON(c, apiResponse{OK: false, Error: "unknown spawn_id"})
		return
	}
	sig := parseSpawnSignal(req.Sig)
	if sp.cmd.Process != nil {
		// Negative pid targets the process group started with Setpgid.
		if err := syscall.Kill(-sp.cmd.Process.Pid, sig); err != nil {
			// Group may already be gone; fall back to the direct pid.
			_ = sp.cmd.Process.Signal(sig)
		}
	}
	writeJSON(c, apiResponse{OK: true, SpawnID: req.SpawnID})
}

func (d *Daemon) reapSpawn(id string) {
	sp := d.lookupSpawn(id)
	if sp == nil {
		return
	}
	select {
	case <-sp.done:
		d.mu.Lock()
		delete(d.spawns, id)
		d.mu.Unlock()
	case <-time.After(30 * time.Second):
		d.mu.Lock()
		delete(d.spawns, id)
		d.mu.Unlock()
	}
}

// spawnFrame is the NDJSON event written to a `spawn` connection.
type spawnFrame struct {
	Event  string `json:"event"` // started | stdout | stderr | exit | error
	PID    int    `json:"pid,omitempty"`
	Data   string `json:"data,omitempty"`
	Code   *int   `json:"code,omitempty"`
	Signal string `json:"signal,omitempty"`
	Error  string `json:"error,omitempty"`
}

type spawnInputFrame struct {
	Op   string `json:"op"` // stdin | stdin_eof | signal
	Data string `json:"data,omitempty"`
	Sig  string `json:"signal,omitempty"`
}

// apiSpawn runs a streaming command in the zone over the current connection.
// The request has already been read; br delivers further client frames.
func (d *Daemon) apiSpawn(c net.Conn, br *bufio.Reader, req *apiRequestExt) {
	write := func(f spawnFrame) {
		b, _ := json.Marshal(f)
		b = append(b, '\n')
		_, _ = c.Write(b)
	}
	z := d.requireZone(c, req.Zone)
	if z == nil {
		return
	}
	if len(req.Cmd) == 0 {
		write(spawnFrame{Event: "error", Error: "empty cmd"})
		return
	}
	cwd, err := zoneCwd(z, req.Cwd)
	if err != nil {
		write(spawnFrame{Event: "error", Error: err.Error()})
		return
	}
	cmd, err := d.zoneCmd(z, cwd, req.Cmd, zoneEnvOverrides(z, req.Env)...)
	if err != nil {
		write(spawnFrame{Event: "error", Error: err.Error()})
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		write(spawnFrame{Event: "error", Error: err.Error()})
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		write(spawnFrame{Event: "error", Error: err.Error()})
		return
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		write(spawnFrame{Event: "error", Error: err.Error()})
		return
	}
	if err := cmd.Start(); err != nil {
		write(spawnFrame{Event: "error", Error: err.Error()})
		return
	}
	write(spawnFrame{Event: "started", PID: cmd.Process.Pid})

	var wmu sync.Mutex
	send := func(f spawnFrame) {
		wmu.Lock()
		defer wmu.Unlock()
		write(f)
	}
	pump := func(r io.Reader, event string, wg *sync.WaitGroup) {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		for {
			n, rerr := r.Read(buf)
			if n > 0 {
				send(spawnFrame{Event: event, Data: base64.StdEncoding.EncodeToString(buf[:n])})
			}
			if rerr != nil {
				return
			}
		}
	}
	var outWG sync.WaitGroup
	outWG.Add(2)
	go pump(stdout, "stdout", &outWG)
	go pump(stderr, "stderr", &outWG)

	// Client frames: stdin data, stdin EOF, signals. Closing the connection
	// terminates the process group so nothing outlives its consumer.
	go func() {
		for {
			line, rerr := br.ReadBytes('\n')
			if len(line) > 0 && (rerr == nil || len(strings.TrimSpace(string(line))) > 0) {
				var in spawnInputFrame
				if json.Unmarshal(line, &in) == nil {
					switch in.Op {
					case "stdin":
						if raw, derr := base64.StdEncoding.DecodeString(in.Data); derr == nil {
							_, _ = stdin.Write(raw)
						}
					case "stdin_eof":
						_ = stdin.Close()
					case "signal":
						sig := parseSpawnSignal(in.Sig)
						_ = syscall.Kill(-cmd.Process.Pid, sig)
					}
				}
			}
			if rerr != nil {
				_ = stdin.Close()
				if cmd.Process != nil {
					_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
					time.AfterFunc(3*time.Second, func() {
						if cmd.ProcessState == nil {
							_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
						}
					})
				}
				return
			}
		}
	}()

	waitErr := cmd.Wait()
	outWG.Wait()
	code := 0
	sigName := ""
	if waitErr != nil {
		if ee, ok := waitErr.(*exec.ExitError); ok {
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				code = 128 + int(ws.Signal())
				sigName = spawnSignalName(ws.Signal())
			} else {
				code = ee.ExitCode()
			}
		} else {
			code = 1
		}
	}
	send(spawnFrame{Event: "exit", Code: &code, Signal: sigName})
}

var _ = strconv.Itoa
