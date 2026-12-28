package main

import (
	"bufio"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ---------- HTTP process table ----------
//
// zone-daemon owns every zone process as a child (via __zone-exec), so it
// records the authoritative start/killed/exit events and streams output. A
// single HTTP server serves all zones; zonecode only needs its URL + token.

type httpProc struct {
	ID         string
	Zone       string
	PID        int
	PGID       int
	Argv       []string
	Cwd        string
	Mode       string // stream | file
	OutputFile string
	ReadOnly   bool
	Detached   bool
	Owner      string
	StartedAt  time.Time
	EndedAt    time.Time
	State      string // running | exited | killed | failed
	ExitCode   *int
	Signal     string
	Reason     string
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	mu         sync.Mutex
	chunks     []outChunk
	bytes      int64
	lines      int64
	ended      bool
	outputErr  string
	done       chan struct{}
}

type outChunk struct {
	offset int64
	stream string
	data   []byte
}

const maxOutputBuffer = 64 * 1024 * 1024

func newProcID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "proc_" + hex.EncodeToString(b[:])
}

func (d *Daemon) procRegistry() map[string]*httpProc {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.procs == nil {
		d.procs = map[string]*httpProc{}
	}
	return d.procs
}

func (d *Daemon) lookupProc(id string) *httpProc {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.procs[id]
}

func (d *Daemon) removeProc(id string) {
	d.mu.Lock()
	delete(d.procs, id)
	d.mu.Unlock()
}

// startProc launches a zone process under the daemon and records its events.
func (d *Daemon) startProc(z *Zone, req *procStartRequest) (*httpProc, error) {
	if len(req.Argv) == 0 {
		return nil, fmt.Errorf("empty argv")
	}
	cwd, err := zoneCwd(z, req.Cwd)
	if err != nil {
		return nil, err
	}
	mode := req.Mode
	if mode == "" {
		mode = "stream"
	}
	if mode != "stream" && mode != "file" {
		return nil, fmt.Errorf("invalid mode %q", mode)
	}
	var outFile string
	if mode == "file" {
		if req.OutputFile == "" {
			return nil, fmt.Errorf("file mode requires outputFile")
		}
		p, err := zonePath(z, req.OutputFile)
		if err != nil {
			return nil, err
		}
		outFile = p
	}
	if strings.HasPrefix(req.Argv[0], "-") {
		return nil, fmt.Errorf("command may not start with '-'")
	}

	env := zoneEnvOverrides(z, req.Env)
	var argv []string
	var outputFileArg string
	var outputHandle *os.File
	if mode == "file" {
		outputFileArg = outFile
		if req.ReadOnly {
			// The read-only process cannot create or open its output file. The
			// daemon prepares the file (inside the zone, owned by the zone) and
			// hands the process only this already-open write descriptor.
			outputHandle, err = prepareZoneOutputFile(z, outFile)
			if err != nil {
				return nil, err
			}
			argv = req.Argv
		} else {
			argv = append([]string{"sh", "-c", spawnOutputScript, "sh", outFile}, req.Argv...)
		}
	} else {
		argv = req.Argv
	}
	cmd, err := d.zoneCmdReadOnly(z, cwd, argv, req.ReadOnly, env...)
	if err != nil {
		if outputHandle != nil {
			_ = outputHandle.Close()
		}
		return nil, err
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdoutR, stderrR io.ReadCloser
	var stdinW io.WriteCloser
	if mode == "stream" {
		if req.Stdin {
			sw, err := cmd.StdinPipe()
			if err != nil {
				return nil, err
			}
			stdinW = sw
		}
		so, err := cmd.StdoutPipe()
		if err != nil {
			return nil, err
		}
		se, err := cmd.StderrPipe()
		if err != nil {
			return nil, err
		}
		stdoutR, stderrR = so, se
	} else if outputHandle != nil {
		cmd.Stdout = outputHandle
		cmd.Stderr = outputHandle
	}

	p := &httpProc{
		ID:         newProcID(),
		Zone:       z.Name,
		Argv:       req.Argv,
		Cwd:        cwd,
		Mode:       mode,
		OutputFile: outputFileArg,
		ReadOnly:   req.ReadOnly,
		Detached:   req.Detach,
		Owner:      req.Owner,
		StartedAt:  time.Now(),
		State:      "starting",
		cmd:        cmd,
		stdin:      stdinW,
		done:       make(chan struct{}),
	}
	d.procRegistry()[p.ID] = p
	d.events.emit(ProcEvent{Zone: z.Name, Proc: p.ID, Type: "proc.start", Argv: req.Argv, Cwd: cwd, Mode: mode})

	if err := cmd.Start(); err != nil {
		if outputHandle != nil {
			_ = outputHandle.Close()
		}
		p.mu.Lock()
		p.State = "failed"
		p.ended = true
		p.EndedAt = time.Now()
		p.mu.Unlock()
		d.events.emit(ProcEvent{Zone: z.Name, Proc: p.ID, Type: "proc.failed", Message: err.Error(), Reason: "start"})
		close(p.done)
		d.removeProc(p.ID)
		return nil, err
	}
	if outputHandle != nil {
		_ = outputHandle.Close()
	}
	p.PID = cmd.Process.Pid
	p.PGID = p.PID
	p.mu.Lock()
	p.State = "running"
	p.mu.Unlock()
	d.events.emit(ProcEvent{Zone: z.Name, Proc: p.ID, Type: "proc.started", PID: p.PID})

	if stdoutR != nil {
		go d.pumpOutput(p, stdoutR, "stdout")
	}
	if stderrR != nil {
		go d.pumpOutput(p, stderrR, "stderr")
	}

	go func() {
		err := cmd.Wait()
		if stdinW != nil {
			_ = stdinW.Close()
		}
		code := 0
		signal := ""
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
					code = 128 + int(ws.Signal())
					signal = spawnSignalName(ws.Signal())
					code = -1
				} else {
					code = ee.ExitCode()
				}
			} else {
				code = 1
			}
		}
		p.mu.Lock()
		p.ended = true
		p.EndedAt = time.Now()
		if signal != "" {
			p.State = "exited"
			p.Signal = signal
			p.ExitCode = nil
		} else {
			p.State = "exited"
			c := code
			p.ExitCode = &c
		}
		bytesTotal, linesTotal := p.bytes, p.lines
		if p.Mode == "file" && p.OutputFile != "" {
			// File mode writes straight to the zone's output file; report its
			// final size and line count so clients can page it without a stat.
			if fi, statErr := os.Stat(p.OutputFile); statErr == nil {
				bytesTotal = fi.Size()
				linesTotal = countFileLines(p.OutputFile)
				p.bytes, p.lines = bytesTotal, linesTotal
			}
		}
		p.mu.Unlock()
		ev := ProcEvent{Zone: z.Name, Proc: p.ID, Type: "proc.exit", Bytes: bytesTotal, Lines: linesTotal}
		if signal != "" {
			ev.Signal = signal
		} else {
			c := code
			ev.Code = &c
		}
		d.events.emit(ev)
		close(p.done)
		notifyOutputEnd(p.ID)
		// Keep exited processes briefly for late attach/status, then forget.
		time.AfterFunc(10*time.Minute, func() { d.removeProc(p.ID) })
	}()
	return p, nil
}

// countFileLines counts newline bytes in a file (bounded to 64 MiB).
func countFileLines(path string) int64 {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	buf := make([]byte, 64*1024)
	var lines int64
	var total int64
	for total < 64*1024*1024 {
		n, rerr := f.Read(buf)
		if n > 0 {
			for _, b := range buf[:n] {
				if b == '\n' {
					lines++
				}
			}
			total += int64(n)
		}
		if rerr != nil {
			break
		}
	}
	return lines
}

func (d *Daemon) pumpOutput(p *httpProc, r io.Reader, stream string) {
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			data := make([]byte, n)
			copy(data, buf[:n])
			p.mu.Lock()
			offset := p.bytes
			p.chunks = append(p.chunks, outChunk{offset: offset, stream: stream, data: data})
			p.bytes += int64(n)
			for _, b := range data {
				if b == '\n' {
					p.lines++
				}
			}
			// Trim old chunks beyond the cap.
			for p.bytes-p.chunks[0].offset > maxOutputBuffer && len(p.chunks) > 1 {
				p.chunks = p.chunks[1:]
			}
			p.mu.Unlock()
			// Notify live output subscribers.
			d.notifyOutput(p.ID, offset, stream, data)
		}
		if err != nil {
			return
		}
	}
}

// killProc sends a signal to the process group and records the kill event.
func (d *Daemon) killProc(p *httpProc, sig string, by, reason string) error {
	if sig == "" {
		sig = "SIGTERM"
	}
	p.mu.Lock()
	if p.ended {
		p.mu.Unlock()
		return fmt.Errorf("process already exited")
	}
	pid := p.PID
	p.mu.Unlock()
	d.events.emit(ProcEvent{Zone: p.Zone, Proc: p.ID, Type: "proc.killed", Signal: sig, By: by, Reason: reason})
	s := parseSpawnSignal(sig)
	if pid > 0 {
		if err := syscall.Kill(-pid, s); err != nil {
			_ = syscall.Kill(pid, s)
		}
	}
	return nil
}

// killZoneProcs kills every live process of a zone (used by deleteZone).
func (d *Daemon) killZoneProcs(zone, reason string) {
	d.mu.Lock()
	var list []*httpProc
	for _, p := range d.procs {
		if p.Zone == zone {
			list = append(list, p)
		}
	}
	d.mu.Unlock()
	for _, p := range list {
		_ = d.killProc(p, "SIGKILL", "zone-daemon", reason)
	}
}

// ---------- HTTP request helpers ----------

type httpRequest struct {
	r *http.Request
}

func (h *httpRequest) header(name string) string { return h.r.Header.Get(name) }
func (h *httpRequest) query(name string) string  { return h.r.URL.Query().Get(name) }

// ---------- HTTP API ----------

type procStartRequest struct {
	Argv       []string          `json:"argv"`
	Cwd        string            `json:"cwd,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	Mode       string            `json:"mode,omitempty"` // stream (default) | file
	OutputFile string            `json:"outputFile,omitempty"`
	ReadOnly   bool              `json:"readOnly,omitempty"`
	Stdin      bool              `json:"stdin,omitempty"`
	Detach     bool              `json:"detach,omitempty"`
	Owner      string            `json:"owner,omitempty"`
}

func bearerToken(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	if t := r.URL.Query().Get("token"); t != "" {
		return t
	}
	return ""
}

func tokenMatches(expected, got string) bool {
	if expected == "" {
		return true
	}
	if len(got) != len(expected) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(expected), []byte(got)) == 1
}

func (d *Daemon) httpAuth(r *http.Request) bool {
	cfg := loadZoneDaemonConfig()
	if strings.EqualFold(cfg.Token, "off") {
		return true
	}
	expected := cfg.Token
	if expected == "" {
		if b, err := os.ReadFile(filepath.Join(runDir, "http.token")); err == nil {
			expected = strings.TrimSpace(string(b))
		}
	}
	if expected == "" {
		return false
	}
	got := bearerToken(r)
	return tokenMatches(expected, got)
}

func (d *Daemon) startHTTPAPI() {
	cfg := loadZoneDaemonConfig()
	addr := strings.TrimSpace(cfg.HTTP)
	if addr == "-" {
		return
	}
	if addr == "" {
		addr = envOr("ZONE_DAEMON_HTTP", "10.200.0.1:8080")
	}
	// Ensure a token exists when none is configured.
	if cfg.Token == "" {
		tokenPath := filepath.Join(runDir, "http.token")
		if _, err := os.Stat(tokenPath); err != nil {
			var raw [32]byte
			_, _ = rand.Read(raw[:])
			_ = os.WriteFile(tokenPath, []byte(hex.EncodeToString(raw[:])+"\n"), 0o600)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/info", d.handleHTTPInfo)
	mux.HandleFunc("/v1/zones", d.handleHTTPZones)
	mux.HandleFunc("/v1/zones/", d.handleHTTPZone)
	mux.HandleFunc("/v1/procs/", d.handleHTTPProc)
	mux.HandleFunc("/v1/events", d.handleHTTPEvents)
	srv := &http.Server{Addr: addr, Handler: d.withCORS(mux)}
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logf("ERROR: http api: %v", err)
		}
	}()
	logf("http api listening on %s", addr)
}

func (d *Daemon) withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Last-Event-ID")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if !d.httpAuth(r) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="zone-daemon"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeHTTPJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func httpErr(w http.ResponseWriter, status int, msg string) {
	writeHTTPJSON(w, status, map[string]any{"ok": false, "error": msg})
}

func (d *Daemon) handleHTTPInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpErr(w, 405, "method not allowed")
		return
	}
	writeHTTPJSON(w, 200, map[string]any{"ok": true, "zones": d.zones.Count(), "pid": os.Getpid(), "version": "zone-daemon"})
}

func zoneHTTPInfo(z *Zone) map[string]any {
	return map[string]any{
		"name": z.Name, "id": z.ID, "ip": z.IP(), "home": z.Dir(),
		"memoryMax": z.MemoryMax, "cpuMax": z.CPUMax, "pidsMax": z.PidsMax,
	}
}

func (d *Daemon) handleHTTPZones(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		var out []map[string]any
		for _, z := range d.zones.List() {
			out = append(out, zoneHTTPInfo(z))
		}
		writeHTTPJSON(w, 200, map[string]any{"ok": true, "zones": out})
	case http.MethodPost:
		var req struct {
			Name      string   `json:"name"`
			MemoryMax *int64   `json:"memoryMax"`
			CPUMax    *float64 `json:"cpuMax"`
			PidsMax   *int64   `json:"pidsMax"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			httpErr(w, 400, "invalid json: "+err.Error())
			return
		}
		name := strings.ToLower(strings.TrimSpace(req.Name))
		if !validZoneName(name) {
			httpErr(w, 400, fmt.Sprintf("invalid zone name %q (allowed: lowercase letters, digits, '-'; max 63 chars; no '--')", req.Name))
			return
		}
		if d.zones.Exists(name) {
			httpErr(w, 409, fmt.Sprintf("zone %q already exists", name))
			return
		}
		z, err := d.addZone(name)
		if err != nil {
			httpErr(w, 500, err.Error())
			return
		}
		if req.MemoryMax != nil || req.CPUMax != nil || req.PidsMax != nil {
			mem, cpu, pids := z.MemoryMax, z.CPUMax, z.PidsMax
			if req.MemoryMax != nil {
				mem = *req.MemoryMax
			}
			if req.CPUMax != nil {
				cpu = *req.CPUMax
			}
			if req.PidsMax != nil {
				pids = *req.PidsMax
			}
			if err := d.zones.SetLimits(z.Name, mem, cpu, pids); err != nil {
				httpErr(w, 500, err.Error())
				return
			}
			if cgEnabled {
				if err := cgApply(z.Name, mem, cpu, pids); err != nil {
					httpErr(w, 500, "cgroup apply: "+err.Error())
					return
				}
			}
		}
		writeHTTPJSON(w, 201, map[string]any{"ok": true, "zone": zoneHTTPInfo(z)})
	default:
		httpErr(w, 405, "method not allowed")
	}
}

// handleHTTPZone dispatches /v1/zones/{zone}[/{sub}...]
func (d *Daemon) handleHTTPZone(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/v1/zones/")
	parts := strings.Split(rest, "/")
	zoneName := parts[0]
	if zoneName == "" {
		httpErr(w, 404, "missing zone")
		return
	}
	z := d.zones.Get(zoneName)
	if z == nil {
		httpErr(w, 404, fmt.Sprintf("zone %q not found", zoneName))
		return
	}
	sub := ""
	if len(parts) > 1 {
		sub = parts[1]
	}
	switch {
	case sub == "" && r.Method == http.MethodGet:
		writeHTTPJSON(w, 200, map[string]any{
			"ok": true, "name": z.Name, "id": z.ID, "ip": z.IP(), "home": z.Dir(),
			"memoryMax": z.MemoryMax, "cpuMax": z.CPUMax, "pidsMax": z.PidsMax,
		})
	case sub == "limits" && (r.Method == http.MethodPatch || r.Method == http.MethodPost || r.Method == http.MethodPut):
		d.httpZoneUpdateLimits(w, r, z)
	case sub == "fs" && r.Method == http.MethodPost:
		d.httpZoneFS(w, r, z)
	case sub == "procs" && r.Method == http.MethodGet:
		d.httpZoneListProcs(w, r, z)
	case sub == "procs" && r.Method == http.MethodPost:
		d.httpZoneStartProc(w, r, z)
	case sub == "events" && r.Method == http.MethodGet:
		d.httpZoneEvents(w, r, z.Name)
	default:
		httpErr(w, 404, "not found")
	}
}

func (d *Daemon) httpZoneUpdateLimits(w http.ResponseWriter, r *http.Request, z *Zone) {
	var req struct {
		MemoryMax *int64   `json:"memoryMax"`
		CPUMax    *float64 `json:"cpuMax"`
		PidsMax   *int64   `json:"pidsMax"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		httpErr(w, 400, "invalid json: "+err.Error())
		return
	}
	mem, cpu, pids := z.MemoryMax, z.CPUMax, z.PidsMax
	if req.MemoryMax != nil {
		if *req.MemoryMax < 0 {
			httpErr(w, 400, "memoryMax must be >= 0")
			return
		}
		mem = *req.MemoryMax
	}
	if req.CPUMax != nil {
		if *req.CPUMax < 0 {
			httpErr(w, 400, "cpuMax must be >= 0")
			return
		}
		cpu = *req.CPUMax
	}
	if req.PidsMax != nil {
		if *req.PidsMax < 0 {
			httpErr(w, 400, "pidsMax must be >= 0")
			return
		}
		pids = *req.PidsMax
	}
	if err := d.zones.SetLimits(z.Name, mem, cpu, pids); err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	if cgEnabled {
		if err := cgApply(z.Name, mem, cpu, pids); err != nil {
			httpErr(w, 500, "cgroup apply: "+err.Error())
			return
		}
	}
	writeHTTPJSON(w, 200, map[string]any{"ok": true, "zone": zoneHTTPInfo(z)})
}

func (d *Daemon) httpZoneStartProc(w http.ResponseWriter, r *http.Request, z *Zone) {
	var req procStartRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024*1024)).Decode(&req); err != nil {
		httpErr(w, 400, "invalid json: "+err.Error())
		return
	}
	p, err := d.startProc(z, &req)
	if err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	writeHTTPJSON(w, 200, map[string]any{"ok": true, "proc": p.ID, "pid": p.PID, "zone": z.Name})
}

func (d *Daemon) httpZoneListProcs(w http.ResponseWriter, r *http.Request, z *Zone) {
	d.mu.Lock()
	var out []map[string]any
	for _, p := range d.procs {
		if p.Zone != z.Name {
			continue
		}
		p.mu.Lock()
		entry := map[string]any{
			"proc": p.ID, "pid": p.PID, "state": p.State, "argv": p.Argv, "cwd": p.Cwd,
			"mode": p.Mode, "readOnly": p.ReadOnly, "startedAt": p.StartedAt.UTC().Format(time.RFC3339Nano),
			"bytes": p.bytes, "lines": p.lines,
		}
		if p.ExitCode != nil {
			entry["code"] = *p.ExitCode
		}
		if p.Signal != "" {
			entry["signal"] = p.Signal
		}
		p.mu.Unlock()
		out = append(out, entry)
	}
	d.mu.Unlock()
	writeHTTPJSON(w, 200, map[string]any{"ok": true, "procs": out})
}

func (d *Daemon) httpZoneFS(w http.ResponseWriter, r *http.Request, z *Zone) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 128*1024*1024))
	if err != nil {
		httpErr(w, 400, "read body: "+err.Error())
		return
	}
	var req fsHelperRequest
	if err := json.Unmarshal(body, &req); err != nil {
		httpErr(w, 400, "invalid json: "+err.Error())
		return
	}
	resp := d.fsCall(z, &req)
	writeHTTPJSON(w, 200, resp)
}

// fsCall runs one filesystem request through __fshelper inside the zone.
func (d *Daemon) fsCall(z *Zone, req *fsHelperRequest) fsHelperResponse {
	path := req.Path
	if path == "" {
		path = z.Dir()
	} else if !filepath.IsAbs(path) {
		path = filepath.Join(z.Dir(), path)
	}
	if _, err := zonePath(z, path); err != nil {
		return fsHelperResponse{OK: false, ErrCode: fsErrFailed, Error: err.Error()}
	}
	req.Path = path
	if req.Dest != "" {
		if !filepath.IsAbs(req.Dest) {
			req.Dest = filepath.Join(z.Dir(), req.Dest)
		}
		if _, err := zonePath(z, req.Dest); err != nil {
			return fsHelperResponse{OK: false, ErrCode: fsErrFailed, Error: err.Error()}
		}
	}
	reqBody, _ := json.Marshal(req)
	cmd, err := d.zoneCmd(z, z.Dir(), []string{d.exe, "__fshelper"})
	if err != nil {
		return fsHelperResponse{OK: false, ErrCode: fsErrFailed, Error: err.Error()}
	}
	cmd.Stdin = strings.NewReader(string(reqBody))
	var out, errb strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return fsHelperResponse{OK: false, ErrCode: fsErrFailed, Error: fmt.Sprintf("fs helper exited %d: %s", ee.ExitCode(), strings.TrimSpace(errb.String()))}
		}
		return fsHelperResponse{OK: false, ErrCode: fsErrFailed, Error: err.Error()}
	}
	resp := fsHelperResponse{}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out.String())), &resp); err != nil {
		return fsHelperResponse{OK: false, ErrCode: fsErrFailed, Error: "invalid fs helper response: " + err.Error()}
	}
	return resp
}

// ---------- /v1/procs/{id}[/{sub}] ----------

func (d *Daemon) handleHTTPProc(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/v1/procs/")
	parts := strings.Split(rest, "/")
	id := parts[0]
	if id == "" {
		httpErr(w, 404, "missing proc id")
		return
	}
	p := d.lookupProc(id)
	if p == nil {
		httpErr(w, 404, fmt.Sprintf("proc %q not found", id))
		return
	}
	sub := ""
	if len(parts) > 1 {
		sub = parts[1]
	}
	switch {
	case sub == "" && r.Method == http.MethodGet:
		p.mu.Lock()
		entry := map[string]any{
			"ok": true, "proc": p.ID, "zone": p.Zone, "pid": p.PID, "state": p.State,
			"argv": p.Argv, "cwd": p.Cwd, "mode": p.Mode, "readOnly": p.ReadOnly, "startedAt": p.StartedAt.UTC().Format(time.RFC3339Nano),
			"bytes": p.bytes, "lines": p.lines,
		}
		if p.ExitCode != nil {
			entry["code"] = *p.ExitCode
		}
		if p.Signal != "" {
			entry["signal"] = p.Signal
		}
		if !p.EndedAt.IsZero() {
			entry["endedAt"] = p.EndedAt.UTC().Format(time.RFC3339Nano)
		}
		p.mu.Unlock()
		writeHTTPJSON(w, 200, entry)
	case sub == "output" && r.Method == http.MethodGet:
		d.httpProcOutput(w, r, p)
	case sub == "wait" && r.Method == http.MethodGet:
		d.httpProcWait(w, r, p)
	case sub == "signal" && r.Method == http.MethodPost:
		d.httpProcSignal(w, r, p)
	case sub == "stdin" && r.Method == http.MethodPost:
		d.httpProcStdin(w, r, p)
	default:
		httpErr(w, 404, "not found")
	}
}

func (d *Daemon) httpProcSignal(w http.ResponseWriter, r *http.Request, p *httpProc) {
	var req struct {
		Signal           string `json:"signal"`
		By               string `json:"by"`
		Reason           string `json:"reason"`
		ForceKillAfter   string `json:"forceKillAfter"`
		ForceKillAfterMs int64  `json:"forceKillAfterMs"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)
	by := req.By
	if by == "" {
		by = "client"
	}
	reason := req.Reason
	if reason == "" {
		reason = "client"
	}
	if err := d.killProc(p, req.Signal, by, reason); err != nil {
		httpErr(w, 409, err.Error())
		return
	}
	var forceAfter time.Duration
	if req.ForceKillAfterMs > 0 {
		forceAfter = time.Duration(req.ForceKillAfterMs) * time.Millisecond
	} else if req.ForceKillAfter != "" {
		if dur, err := time.ParseDuration(req.ForceKillAfter); err == nil && dur > 0 {
			forceAfter = dur
		}
	}
	if forceAfter > 0 {
		go func() {
			select {
			case <-p.done:
			case <-time.After(forceAfter):
				_ = d.killProc(p, "SIGKILL", by, "force-kill")
			}
		}()
	}
	writeHTTPJSON(w, 200, map[string]any{"ok": true})
}

func (d *Daemon) httpProcStdin(w http.ResponseWriter, r *http.Request, p *httpProc) {
	p.mu.Lock()
	wc := p.stdin
	p.mu.Unlock()
	if wc == nil {
		httpErr(w, 400, "process stdin is not open")
		return
	}
	var req struct {
		Data *string `json:"data"` // base64; null closes stdin
		Eof  bool    `json:"eof"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 32*1024*1024)).Decode(&req); err != nil {
		httpErr(w, 400, "invalid json")
		return
	}
	if req.Eof || req.Data == nil {
		_ = wc.Close()
		p.mu.Lock()
		p.stdin = nil
		p.mu.Unlock()
		writeHTTPJSON(w, 200, map[string]any{"ok": true})
		return
	}
	raw, err := base64.StdEncoding.DecodeString(*req.Data)
	if err != nil {
		httpErr(w, 400, "invalid base64")
		return
	}
	if _, err := wc.Write(raw); err != nil {
		httpErr(w, 409, err.Error())
		return
	}
	writeHTTPJSON(w, 200, map[string]any{"ok": true})
}

func (d *Daemon) httpProcWait(w http.ResponseWriter, r *http.Request, p *httpProc) {
	select {
	case <-p.done:
	case <-r.Context().Done():
		return
	}
	p.mu.Lock()
	entry := map[string]any{"ok": true, "proc": p.ID, "zone": p.Zone, "state": p.State}
	if p.ExitCode != nil {
		entry["code"] = *p.ExitCode
	}
	if p.Signal != "" {
		entry["signal"] = p.Signal
	}
	entry["bytes"] = p.bytes
	entry["lines"] = p.lines
	p.mu.Unlock()
	writeHTTPJSON(w, 200, entry)
}

// ---------- SSE output stream ----------

type outputSub struct {
	proc *httpProc
	ch   chan outChunk
	mu   sync.Mutex
	gone bool
}

var outputHub = struct {
	mu   sync.Mutex
	subs map[string]map[*outputSub]struct{}
}{subs: map[string]map[*outputSub]struct{}{}}

func (d *Daemon) notifyOutput(procID string, offset int64, stream string, data []byte) {
	outputHub.mu.Lock()
	defer outputHub.mu.Unlock()
	for s := range outputHub.subs[procID] {
		s.mu.Lock()
		if !s.gone {
			select {
			case s.ch <- outChunk{offset: offset, stream: stream, data: data}:
			default:
				// Slow consumer: it can reconnect from its offset.
				s.gone = true
				close(s.ch)
			}
		}
		s.mu.Unlock()
	}
}

// notifyOutputEnd wakes every output stream waiting on a proc that exited, so it sends
// the final exit event instead of hanging until the connection drops.
func notifyOutputEnd(procID string) {
	outputHub.mu.Lock()
	defer outputHub.mu.Unlock()
	for s := range outputHub.subs[procID] {
		s.mu.Lock()
		if !s.gone {
			s.gone = true
			close(s.ch)
		}
		s.mu.Unlock()
	}
}

func subscribeOutput(procID string) *outputSub {
	s := &outputSub{ch: make(chan outChunk, 512)}
	outputHub.mu.Lock()
	if outputHub.subs[procID] == nil {
		outputHub.subs[procID] = map[*outputSub]struct{}{}
	}
	outputHub.subs[procID][s] = struct{}{}
	outputHub.mu.Unlock()
	return s
}

func unsubscribeOutput(procID string, s *outputSub) {
	outputHub.mu.Lock()
	if set := outputHub.subs[procID]; set != nil {
		delete(set, s)
		if len(set) == 0 {
			delete(outputHub.subs, procID)
		}
	}
	outputHub.mu.Unlock()
	s.mu.Lock()
	if !s.gone {
		s.gone = true
		close(s.ch)
	}
	s.mu.Unlock()
}

func (d *Daemon) httpProcOutput(w http.ResponseWriter, r *http.Request, p *httpProc) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		httpErr(w, 500, "streaming unsupported")
		return
	}
	from := int64(0)
	if v := r.URL.Query().Get("from"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
			from = n
		}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)
	flusher.Flush()

	// Subscribe before reading the buffer so no chunk between replay and live is lost.
	sub := subscribeOutput(p.ID)
	defer unsubscribeOutput(p.ID, sub)

	p.mu.Lock()
	chunks := make([]outChunk, 0, len(p.chunks))
	for _, c := range p.chunks {
		if c.offset+int64(len(c.data)) > from {
			chunks = append(chunks, c)
		}
	}
	ended := p.ended
	p.mu.Unlock()

	sendChunk := func(c outChunk) bool {
		skip := int64(0)
		if from > c.offset {
			skip = from - c.offset
		}
		data := c.data[skip:]
		if len(data) == 0 {
			return true
		}
		b, _ := json.Marshal(map[string]any{
			"offset": c.offset + skip, "stream": c.stream, "data": base64.StdEncoding.EncodeToString(data),
		})
		if _, err := fmt.Fprintf(w, "event: output\nid: %d\ndata: %s\n\n", c.offset+skip, b); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}
	sendEnd := func() bool {
		p.mu.Lock()
		state, code, signal := p.State, p.ExitCode, p.Signal
		bytesTotal, linesTotal := p.bytes, p.lines
		if p.Mode == "file" && p.OutputFile != "" {
			if fi, statErr := os.Stat(p.OutputFile); statErr == nil {
				bytesTotal = fi.Size()
				linesTotal = countFileLines(p.OutputFile)
			}
		}
		p.mu.Unlock()
		ev := map[string]any{"state": state, "bytes": bytesTotal, "lines": linesTotal}
		if code != nil {
			ev["code"] = *code
		}
		if signal != "" {
			ev["signal"] = signal
		}
		b, _ := json.Marshal(ev)
		_, err := fmt.Fprintf(w, "event: exit\ndata: %s\n\n", b)
		flusher.Flush()
		return err == nil
	}

	last := from
	for _, c := range chunks {
		if !sendChunk(c) {
			return
		}
		if end := c.offset + int64(len(c.data)); end > last {
			last = end
		}
	}
	if ended {
		sendEnd()
		return
	}

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case c, ok := <-sub.ch:
			if !ok {
				p.mu.Lock()
				done := p.ended
				p.mu.Unlock()
				if done {
					sendEnd()
					return
				}
				// Slow-consumer drop: tell the client to reconnect from `last`.
				_, _ = fmt.Fprintf(w, "event: reset\ndata: {\"from\":%d}\n\n", last)
				flusher.Flush()
				return
			}
			if c.offset+int64(len(c.data)) <= last {
				continue
			}
			if !sendChunk(c) {
				return
			}
			if end := c.offset + int64(len(c.data)); end > last {
				last = end
			}
		}
	}
}

// ---------- SSE event stream ----------

func (d *Daemon) handleHTTPEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpErr(w, 405, "method not allowed")
		return
	}
	d.httpZoneEvents(w, r, r.URL.Query().Get("zone"))
}

func (d *Daemon) httpZoneEvents(w http.ResponseWriter, r *http.Request, zone string) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		httpErr(w, 500, "streaming unsupported")
		return
	}
	procFilter := r.URL.Query().Get("proc")
	since := parseLastEventID(&httpRequest{r})

	// Subscribe first, then replay: the subscriber's buffer keeps anything that
	// arrives during replay; replay is bounded by the snapshot seq.
	sub := d.events.subscribe(zone, procFilter)
	defer d.events.unsubscribe(sub)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)
	flusher.Flush()

	writeEvent := func(ev ProcEvent) bool {
		b, _ := json.Marshal(ev)
		if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.Seq, ev.Type, b); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	last := since
	for _, ev := range d.events.replay(zone, since) {
		if procFilter != "" && ev.Proc != procFilter {
			continue
		}
		if !writeEvent(ev) {
			return
		}
		if ev.Seq > last {
			last = ev.Seq
		}
	}

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case ev, ok := <-sub.ch:
			if !ok {
				_, _ = fmt.Fprintf(w, "event: reset\ndata: {\"from\":%d}\n\n", last)
				flusher.Flush()
				return
			}
			if ev.Seq <= last {
				continue
			}
			if !writeEvent(ev) {
				return
			}
			last = ev.Seq
		}
	}
}

var _ = bufio.NewReader

// prepareZoneOutputFile creates the output file's parent directories inside
// the zone (owned by the zone uid) and opens the file for the daemon to pass
// as stdout/stderr to a read-only process.
func prepareZoneOutputFile(z *Zone, file string) (*os.File, error) {
	home := filepath.Clean(z.Dir())
	dir := filepath.Clean(filepath.Dir(file))
	if dir != home && !strings.HasPrefix(dir, home+string(os.PathSeparator)) {
		return nil, fmt.Errorf("output path %q is outside zone %q", file, z.Name)
	}
	rel, err := filepath.Rel(home, dir)
	if err != nil {
		return nil, err
	}
	cur := home
	if rel != "." {
		for _, part := range strings.Split(rel, string(os.PathSeparator)) {
			if part == "" || part == "." || part == ".." {
				continue
			}
			cur = filepath.Join(cur, part)
			if err := os.Mkdir(cur, 0o755); err != nil && !os.IsExist(err) {
				return nil, err
			}
			_ = os.Chmod(cur, 0o755)
			_ = os.Chown(cur, z.UID(), z.UID())
		}
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	_ = os.Chmod(file, 0o644)
	_ = os.Chown(file, z.UID(), z.UID())
	return f, nil
}
