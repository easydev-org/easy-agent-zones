package main

import (
	"bufio"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ---------- zone agent ----------
//
// The zone agent speaks the same worker wire protocol as zonecode's original
// machine workers (packages/core/src/machine/wire.ts), using the stdio
// framing (4-byte big-endian length prefix + UTF-8 JSON) over a Unix socket.
//
// Phase 1 is Linux-only and uses the wire-v3 JSON message set:
//
//   home -> agent : hello, start, stdin, attach, kill, release, fs
//   agent -> home : hello, started, failed, output, stdin ack, exit, fs
//
// The agent is deliberately independent of zone-daemon: the same code runs
// inside a zone (started by zone-daemon with `__agent --root ... --listen-fd`)
// and standalone on any Linux machine (`zone-daemon agent --root ... --socket`).
// It confines every filesystem path to its root and never accepts paths
// outside it.

const agentProtocol = 3
const agentVersion = "0.2.0"

type agentFSInfo struct {
	Type    string `json:"type"`
	Size    int64  `json:"size"`
	MtimeMs int64  `json:"mtimeMs"`
}

type agentFSEntry struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

type agentRange struct {
	Offset int64 `json:"offset"`
	Length int64 `json:"length"`
}

type agentInMsg struct {
	Type       string            `json:"type"`
	ID         string            `json:"id,omitempty"`
	Req        int               `json:"req,omitempty"`
	Argv       []string          `json:"argv,omitempty"`
	Cwd        string            `json:"cwd,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	Stdin      bool              `json:"stdin,omitempty"`
	OutputFile string            `json:"outputFile,omitempty"`
	Data       *string           `json:"data,omitempty"` // base64; null closes stdin
	From       int64             `json:"from,omitempty"`
	Signal     string            `json:"signal,omitempty"`
	Call       string            `json:"call,omitempty"`
	Path       string            `json:"path,omitempty"`
	Range      *agentRange       `json:"range,omitempty"`
	Bytes      []byte            `json:"bytes,omitempty"`
	To         string            `json:"to,omitempty"`
}

type agentChunk struct {
	offset int64
	stream string
	data   []byte
}

type agentProc struct {
	id     string
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	pid    int
	mu     sync.Mutex
	chunks []agentChunk
	bytes  int64
	lines  int64
	sent   *int64 // bytes delivered on the current connection; nil when not attached
	ended  bool
	code   *int
	signal string
	// outputFile mode
	outputFile  string
	outputError string
}

type agent struct {
	root     string
	rootReal string
	home     string
	instance string
	mu       sync.Mutex
	procs    map[string]*agentProc
}

func newAgent(root string) (*agent, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(real)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("root %s is not a directory", root)
	}
	var b [16]byte
	_, _ = rand.Read(b[:])
	return &agent{
		root:     abs,
		rootReal: real,
		home:     abs,
		instance: hex.EncodeToString(b[:]),
		procs:    map[string]*agentProc{},
	}, nil
}

func (a *agent) resolve(p string) (string, error) {
	if p == "" {
		return a.root, nil
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(a.root, p)
	}
	p = filepath.Clean(p)
	if p != a.root && !strings.HasPrefix(p, a.root+"/") {
		return "", fmt.Errorf("path %q is outside root %s", p, a.root)
	}
	// Follow symlinks on the path (or its deepest existing ancestor) so a link
	// inside the root cannot escape it when the agent runs without Landlock.
	probe := p
	for {
		if r, err := filepath.EvalSymlinks(probe); err == nil {
			if r != a.rootReal && !strings.HasPrefix(r, a.rootReal+"/") {
				return "", fmt.Errorf("path %q resolves outside root %s", p, a.root)
			}
			break
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			break
		}
		probe = parent
	}
	return p, nil
}

// ---------- framing ----------

type agentConn struct {
	a  *agent
	c  net.Conn
	br *bufio.Reader
	w  io.Writer
	wm sync.Mutex
}

func (c *agentConn) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(b) == 0 || len(b) > 160*1024*1024 {
		return fmt.Errorf("message too large")
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(b)))
	c.wm.Lock()
	defer c.wm.Unlock()
	if _, err := c.w.Write(hdr[:]); err != nil {
		return err
	}
	_, err = c.w.Write(b)
	return err
}

func readAgentFrame(r *bufio.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n == 0 || n > 160*1024*1024 {
		return nil, fmt.Errorf("invalid frame length %d", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func writeAgentFrame(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(b) == 0 || len(b) > 160*1024*1024 {
		return fmt.Errorf("message too large")
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(b)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err = w.Write(b)
	return err
}

// ---------- serving ----------

// agentServe accepts connections on an already-listening Unix socket. It is
// used by both the in-zone `__agent` mode (inherited fd) and standalone
// `zone-daemon agent --socket`.
func agentServe(a *agent, ln net.Listener) error {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			continue
		}
		go a.handleConn(conn)
	}
}

func (a *agent) handleConn(nc net.Conn) {
	defer nc.Close()
	c := &agentConn{a: a, c: nc, br: bufio.NewReaderSize(nc, 64*1024), w: nc}
	if err := c.send(a.hello()); err != nil {
		return
	}
	defer a.detachAll()
	for {
		raw, err := readAgentFrame(c.br)
		if err != nil {
			return
		}
		var msg agentInMsg
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		if !a.dispatch(c, &msg) {
			return
		}
	}
}

func (a *agent) detachAll() {
	a.mu.Lock()
	procs := make([]*agentProc, 0, len(a.procs))
	for _, p := range a.procs {
		procs = append(procs, p)
	}
	a.mu.Unlock()
	for _, p := range procs {
		p.mu.Lock()
		p.sent = nil
		p.mu.Unlock()
	}
}

func (a *agent) hello() map[string]any {
	a.mu.Lock()
	procs := make([]*agentProc, 0, len(a.procs))
	for _, p := range a.procs {
		procs = append(procs, p)
	}
	a.mu.Unlock()
	sort.Slice(procs, func(i, j int) bool { return procs[i].pid < procs[j].pid })
	list := make([]map[string]any, 0, len(procs))
	for _, p := range procs {
		p.mu.Lock()
		entry := map[string]any{
			"id":    p.id,
			"pid":   p.pid,
			"bytes": p.bytes,
		}
		if p.ended {
			entry["state"] = "exited"
			if p.signal != "" {
				entry["code"] = nil
				entry["signal"] = p.signal
			} else {
				code := 0
				if p.code != nil {
					code = *p.code
				}
				entry["code"] = code
			}
		} else {
			entry["state"] = "running"
		}
		p.mu.Unlock()
		list = append(list, entry)
	}
	return map[string]any{
		"type":         "hello",
		"protocol":     agentProtocol,
		"os":           "linux",
		"arch":         agentArch(),
		"home":         a.home,
		"shell":        "sh",
		"instance":     a.instance,
		"processes":    list,
		"version":      agentVersion,
		"capabilities": []string{"output-file"},
	}
}

func agentArch() string {
	if runtime.GOARCH == "arm64" {
		return "arm64"
	}
	return "x64"
}

// dispatch returns false when the connection should close.
func (a *agent) dispatch(c *agentConn, msg *agentInMsg) bool {
	switch msg.Type {
	case "start":
		a.start(c, msg)
	case "stdin":
		a.stdin(c, msg)
	case "attach":
		a.attach(c, msg)
	case "kill":
		a.kill(c, msg)
	case "release":
		a.release(msg)
	case "fs":
		a.fs(c, msg)
	case "peer-accept", "peer-connect", "peer-receive", "peer-send", "peer-allow", "peer-forward", "peer-revoke", "peer-close":
		_ = c.send(map[string]any{"type": "peer", "req": msg.Req, "ok": false, "message": "peer links are not supported by zone agent"})
	case "update":
		resp := map[string]any{"type": "update", "ok": false, "reason": "unsupported"}
		if msg.Req != 0 {
			resp["req"] = msg.Req
		}
		_ = c.send(resp)
	case "hello-refused":
		return false
	default:
		// Unknown message types are ignored so newer homes degrade gracefully.
	}
	return true
}

func (a *agent) start(c *agentConn, msg *agentInMsg) {
	fail := func(format string, args ...any) {
		_ = c.send(map[string]any{"type": "failed", "id": msg.ID, "request": "start", "message": fmt.Sprintf(format, args...)})
	}
	if len(msg.Argv) == 0 {
		fail("empty argv")
		return
	}
	if msg.ID == "" {
		fail("missing id")
		return
	}
	a.mu.Lock()
	_, exists := a.procs[msg.ID]
	a.mu.Unlock()
	if exists {
		fail("process exists")
		return
	}
	cwd := msg.Cwd
	if cwd == "" {
		cwd = a.root
	}
	resolvedCwd, err := a.resolve(cwd)
	if err != nil {
		fail("%v", err)
		return
	}
	if st, err := os.Stat(resolvedCwd); err != nil || !st.IsDir() {
		fail("invalid cwd: %s", cwd)
		return
	}
	var outFile *os.File
	var outPath string
	if msg.OutputFile != "" {
		p, err := a.resolve(msg.OutputFile)
		if err != nil {
			fail("%v", err)
			return
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o777); err != nil {
			fail("%v", err)
			return
		}
		f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			fail("%v", err)
			return
		}
		outFile = f
		outPath = p
	}

	cmd := exec.Command(msg.Argv[0], msg.Argv[1:]...)
	cmd.Dir = resolvedCwd
	cmd.Env = mergeEnv(os.Environ(), msg.Env)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	p := &agentProc{id: msg.ID, cmd: cmd, outputFile: outPath}
	var stdinPipe io.WriteCloser
	if msg.Stdin {
		sp, err := cmd.StdinPipe()
		if err != nil {
			fail("%v", err)
			return
		}
		stdinPipe = sp
		p.stdin = sp
	}
	var stdoutR, stderrR io.ReadCloser
	if outFile != nil {
		cw := &agentCountWriter{p: p}
		cmd.Stdout = cw
		cmd.Stderr = cw
	} else {
		so, err := cmd.StdoutPipe()
		if err != nil {
			fail("%v", err)
			return
		}
		se, err := cmd.StderrPipe()
		if err != nil {
			fail("%v", err)
			return
		}
		stdoutR, stderrR = so, se
	}
	if err := cmd.Start(); err != nil {
		if outFile != nil {
			_ = outFile.Close()
		}
		fail("%v", err)
		return
	}
	if outFile != nil {
		// The child holds its own duplicate; close ours when it exits.
		defer outFile.Close()
	}
	p.pid = cmd.Process.Pid
	if msg.OutputFile != "" {
		p.sent = nil
	} else {
		zero := int64(0)
		p.sent = &zero
	}
	a.mu.Lock()
	a.procs[msg.ID] = p
	a.mu.Unlock()
	_ = c.send(map[string]any{"type": "started", "id": msg.ID, "pid": p.pid})

	if stdoutR != nil {
		go a.pump(c, p, stdoutR, "stdout")
	}
	if stderrR != nil {
		go a.pump(c, p, stderrR, "stderr")
	}

	go func() {
		err := cmd.Wait()
		if outFile != nil {
			_ = outFile.Close()
		}
		if stdinPipe != nil {
			_ = stdinPipe.Close()
		}
		p.mu.Lock()
		p.ended = true
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
					p.code = nil
					p.signal = spawnSignalName(ws.Signal())
				} else {
					code := ee.ExitCode()
					p.code = &code
				}
			} else {
				code := 1
				p.code = &code
				p.outputError = err.Error()
			}
		} else {
			code := 0
			p.code = &code
		}
		p.mu.Unlock()
		a.flush(c, p)
	}()
}

type agentCountWriter struct {
	p *agentProc
}

func (w *agentCountWriter) Write(b []byte) (int, error) {
	w.p.mu.Lock()
	w.p.bytes += int64(len(b))
	for _, ch := range b {
		if ch == '\n' {
			w.p.lines++
		}
	}
	w.p.mu.Unlock()
	return len(b), nil
}

func (a *agent) pump(c *agentConn, p *agentProc, r io.Reader, stream string) {
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			data := make([]byte, n)
			copy(data, buf[:n])
			p.mu.Lock()
			offset := p.bytes
			p.chunks = append(p.chunks, agentChunk{offset: offset, stream: stream, data: data})
			p.bytes += int64(n)
			for _, ch := range data {
				if ch == '\n' {
					p.lines++
				}
			}
			p.mu.Unlock()
			a.flush(c, p)
		}
		if err != nil {
			return
		}
	}
}

// flush sends every buffered chunk past the attachment's sent offset, then
// the exit once all output has been sent.
func (a *agent) flush(c *agentConn, p *agentProc) {
	p.mu.Lock()
	if p.sent == nil {
		p.mu.Unlock()
		return
	}
	from := *p.sent
	// outputFile mode has no streamed chunks: bytes are counted as written.
	if p.outputFile != "" {
		p.sent = &p.bytes
		if !p.ended {
			p.mu.Unlock()
			return
		}
		msg := map[string]any{"type": "exit", "id": p.id, "bytes": p.bytes, "lines": p.lines}
		if p.signal != "" {
			msg["code"] = nil
			msg["signal"] = p.signal
		} else {
			code := 0
			if p.code != nil {
				code = *p.code
			}
			msg["code"] = code
		}
		if p.outputError != "" {
			msg["outputError"] = p.outputError
		}
		p.sent = nil
		p.mu.Unlock()
		_ = c.send(msg)
		return
	}
	var out []agentChunk
	for _, ch := range p.chunks {
		if ch.offset+int64(len(ch.data)) <= from {
			continue
		}
		skip := int64(0)
		if from > ch.offset {
			skip = from - ch.offset
		}
		out = append(out, agentChunk{offset: ch.offset + skip, stream: ch.stream, data: ch.data[skip:]})
	}
	p.sent = &p.bytes
	ended := p.ended
	total := p.bytes
	lines := p.lines
	code := p.code
	signal := p.signal
	outputErr := p.outputError
	if ended {
		p.sent = nil
	}
	p.mu.Unlock()
	for _, ch := range out {
		_ = c.send(map[string]any{
			"type":   "output",
			"id":     p.id,
			"offset": ch.offset,
			"stream": ch.stream,
			"data":   base64.StdEncoding.EncodeToString(ch.data),
		})
	}
	if ended {
		msg := map[string]any{"type": "exit", "id": p.id, "bytes": total, "lines": lines}
		if signal != "" {
			msg["code"] = nil
			msg["signal"] = signal
		} else {
			c := 0
			if code != nil {
				c = *code
			}
			msg["code"] = c
		}
		if outputErr != "" {
			msg["outputError"] = outputErr
		}
		_ = c.send(msg)
	}
}

func (a *agent) attach(c *agentConn, msg *agentInMsg) {
	a.mu.Lock()
	p := a.procs[msg.ID]
	a.mu.Unlock()
	if p == nil {
		_ = c.send(map[string]any{"type": "failed", "id": msg.ID, "request": "attach", "message": "unknown process"})
		return
	}
	from := msg.From
	if from < 0 {
		from = 0
	}
	p.mu.Lock()
	p.sent = &from
	p.mu.Unlock()
	a.flush(c, p)
}

func (a *agent) stdin(c *agentConn, msg *agentInMsg) {
	ack := func(ok bool, message string) {
		resp := map[string]any{"type": "stdin", "id": msg.ID, "req": msg.Req, "ok": ok}
		if message != "" {
			resp["message"] = message
		}
		_ = c.send(resp)
	}
	a.mu.Lock()
	p := a.procs[msg.ID]
	a.mu.Unlock()
	if p == nil || p.stdin == nil {
		ack(false, "Broken pipe")
		return
	}
	p.mu.Lock()
	ended := p.ended
	p.mu.Unlock()
	if ended {
		ack(false, "Broken pipe")
		return
	}
	if msg.Data == nil {
		_ = p.stdin.Close()
		p.mu.Lock()
		p.stdin = nil
		p.mu.Unlock()
		ack(true, "")
		return
	}
	raw, err := base64.StdEncoding.DecodeString(*msg.Data)
	if err != nil {
		ack(false, "invalid base64")
		return
	}
	if _, err := p.stdin.Write(raw); err != nil {
		ack(false, "Broken pipe")
		return
	}
	ack(true, "")
}

func (a *agent) kill(c *agentConn, msg *agentInMsg) {
	a.mu.Lock()
	p := a.procs[msg.ID]
	a.mu.Unlock()
	if p == nil {
		_ = c.send(map[string]any{"type": "failed", "id": msg.ID, "request": "kill", "message": "unknown process"})
		return
	}
	p.mu.Lock()
	ended := p.ended
	pid := p.pid
	p.mu.Unlock()
	if ended {
		_ = c.send(map[string]any{"type": "failed", "id": msg.ID, "request": "kill", "message": "already exited"})
		return
	}
	sig := parseSpawnSignal(msg.Signal)
	if pid > 0 {
		if err := syscall.Kill(-pid, sig); err != nil {
			_ = syscall.Kill(pid, sig)
		}
	}
}

func (a *agent) release(msg *agentInMsg) {
	a.mu.Lock()
	delete(a.procs, msg.ID)
	a.mu.Unlock()
}

func mergeEnv(base []string, overrides map[string]string) []string {
	if len(overrides) == 0 {
		return base
	}
	merged := make(map[string]string, len(base)+len(overrides))
	order := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		eq := strings.IndexByte(entry, '=')
		if eq < 0 {
			continue
		}
		k := entry[:eq]
		if _, seen := merged[k]; !seen {
			order = append(order, k)
		}
		merged[k] = entry[eq+1:]
	}
	for k, v := range overrides {
		if _, seen := merged[k]; !seen {
			order = append(order, k)
		}
		merged[k] = v
	}
	out := make([]string, 0, len(order))
	for _, k := range order {
		out = append(out, k+"="+merged[k])
	}
	return out
}

// ---------- fs ops ----------

func agentFileType(mode os.FileMode) string {
	switch {
	case mode&os.ModeSymlink != 0:
		return "symlink"
	case mode.IsDir():
		return "directory"
	case mode.IsRegular():
		return "file"
	default:
		return "other"
	}
}

func agentStatInfo(fi os.FileInfo) agentFSInfo {
	return agentFSInfo{Type: agentFileType(fi.Mode()), Size: fi.Size(), MtimeMs: fi.ModTime().UnixMilli()}
}

func (a *agent) fs(c *agentConn, msg *agentInMsg) {
	ok := func(result any) {
		_ = c.send(map[string]any{"type": "fs", "req": msg.Req, "ok": true, "result": result})
	}
	fail := func(kind, message string) {
		errObj := map[string]any{"kind": kind, "message": message}
		_ = c.send(map[string]any{"type": "fs", "req": msg.Req, "ok": false, "error": errObj})
	}
	wrongKind := func(actual, message string) {
		_ = c.send(map[string]any{"type": "fs", "req": msg.Req, "ok": false, "error": map[string]any{"kind": "wrong_kind", "message": message, "actual": actual}})
	}
	failErr := func(err error) {
		if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
			fail("not_found", err.Error())
			return
		}
		fail("failed", err.Error())
	}
	path, err := a.resolve(msg.Path)
	if err != nil {
		fail("failed", err.Error())
		return
	}
	switch msg.Call {
	case "stat":
		fi, err := os.Lstat(path)
		if err != nil {
			failErr(err)
			return
		}
		ok(agentStatInfo(fi))
	case "list":
		fi, err := os.Stat(path)
		if err != nil {
			failErr(err)
			return
		}
		if !fi.IsDir() {
			wrongKind(agentFileType(fi.Mode()), "not a directory")
			return
		}
		ents, err := os.ReadDir(path)
		if err != nil {
			failErr(err)
			return
		}
		out := make([]agentFSEntry, 0, len(ents))
		for _, e := range ents {
			t := "other"
			if e.IsDir() {
				t = "directory"
			} else if e.Type()&os.ModeSymlink != 0 {
				t = "symlink"
			} else if e.Type().IsRegular() {
				t = "file"
			}
			out = append(out, agentFSEntry{Name: e.Name(), Type: t})
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
		ok(out)
	case "read":
		fi, err := os.Stat(path)
		if err != nil {
			failErr(err)
			return
		}
		if fi.IsDir() {
			wrongKind("directory", "is a directory")
			return
		}
		if !fi.Mode().IsRegular() {
			wrongKind(agentFileType(fi.Mode()), "not a regular file")
			return
		}
		if msg.Range != nil {
			if msg.Range.Offset < 0 || msg.Range.Length < 0 {
				fail("failed", "invalid read range")
				return
			}
			f, err := os.Open(path)
			if err != nil {
				failErr(err)
				return
			}
			defer f.Close()
			limit := msg.Range.Length
			if fi.Size() > 0 && msg.Range.Offset+limit > fi.Size() {
				if msg.Range.Offset >= fi.Size() {
					limit = 0
				} else {
					limit = fi.Size() - msg.Range.Offset
				}
			}
			if limit > 64*1024*1024 {
				fail("failed", "read range too large")
				return
			}
			buf := make([]byte, limit)
			n, rerr := f.ReadAt(buf, msg.Range.Offset)
			if rerr != nil && rerr != io.EOF {
				fail("failed", rerr.Error())
				return
			}
			ok(map[string]any{"info": agentStatInfo(fi), "bytes": buf[:n]})
			return
		}
		if fi.Size() > 64*1024*1024 {
			fail("failed", "file too large for whole-file read")
			return
		}
		data, err := os.ReadFile(path)
		if err != nil {
			failErr(err)
			return
		}
		ok(map[string]any{"info": agentStatInfo(fi), "bytes": data})
	case "write", "append":
		if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
			fail("failed", err.Error())
			return
		}
		flags := os.O_CREATE | os.O_WRONLY
		if msg.Call == "append" {
			flags |= os.O_APPEND
		} else {
			flags |= os.O_TRUNC
		}
		f, err := os.OpenFile(path, flags, 0o666)
		if err != nil {
			failErr(err)
			return
		}
		_, werr := f.Write(msg.Bytes)
		cerr := f.Close()
		if werr != nil {
			fail("failed", werr.Error())
			return
		}
		if cerr != nil {
			fail("failed", cerr.Error())
			return
		}
		ok(nil)
	case "remove":
		if err := os.RemoveAll(path); err != nil {
			failErr(err)
			return
		}
		ok(nil)
	case "mkdir":
		if err := os.MkdirAll(path, 0o777); err != nil {
			failErr(err)
			return
		}
		ok(nil)
	case "move":
		if _, err := os.Lstat(path); err != nil {
			failErr(err)
			return
		}
		dest, err := a.resolve(msg.To)
		if err != nil {
			fail("failed", err.Error())
			return
		}
		if fi, err := os.Lstat(dest); err == nil && fi.IsDir() {
			dest = filepath.Join(dest, filepath.Base(path))
		}
		if err := os.Rename(path, dest); err != nil {
			failErr(err)
			return
		}
		ok(nil)
	default:
		fail("failed", "unknown fs call "+msg.Call)
	}
}

// ---------- entry points ----------

// agentMain runs the in-zone agent (`zone-daemon __agent --root DIR --listen-fd N`).
func agentMain(args []string) int {
	root := ""
	listenFD := -1
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--root":
			if i+1 < len(args) {
				root = args[i+1]
				i++
			}
		case "--listen-fd":
			if i+1 < len(args) {
				listenFD, _ = strconv.Atoi(args[i+1])
				i++
			}
		}
	}
	if root == "" || listenFD < 0 {
		fmt.Fprintln(os.Stderr, "usage: zone-daemon __agent --root DIR --listen-fd FD")
		return 2
	}
	a, err := newAgent(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "zone-agent:", err)
		return 1
	}
	f := os.NewFile(uintptr(listenFD), "agent-listener")
	if f == nil {
		fmt.Fprintln(os.Stderr, "zone-agent: invalid listen fd")
		return 1
	}
	// The listening socket is a Unix socket; recover it with FileListener, then
	// set nonblocking so Go's netpoller can use it (FileListener on a
	// non-blocking socket from exec.Cmd.ExtraFiles is already blocking, but be
	// explicit for both entry paths).
	_ = syscall.SetNonblock(int(f.Fd()), true)
	ln, err := net.FileListener(f)
	if err != nil {
		fmt.Fprintln(os.Stderr, "zone-agent: listener:", err)
		return 1
	}
	_ = f.Close()
	logf("agent ready root=%s fd=%d", root, listenFD)
	if err := agentServe(a, ln); err != nil {
		fmt.Fprintln(os.Stderr, "zone-agent:", err)
		return 1
	}
	return 0
}

// agentStandalone runs `zone-daemon agent --root DIR --socket PATH`.
func agentStandalone(args []string) int {
	root := ""
	sock := ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--root":
			if i+1 < len(args) {
				root = args[i+1]
				i++
			}
		case "--socket":
			if i+1 < len(args) {
				sock = args[i+1]
				i++
			}
		}
	}
	if root == "" {
		if wd, err := os.Getwd(); err == nil {
			root = wd
		}
	}
	if root == "" || sock == "" {
		fmt.Fprintln(os.Stderr, "usage: zone-daemon agent --root DIR --socket PATH")
		return 2
	}
	a, err := newAgent(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "zone-agent:", err)
		return 1
	}
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		fmt.Fprintln(os.Stderr, "zone-agent:", err)
		return 1
	}
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		fmt.Fprintln(os.Stderr, "zone-agent:", err)
		return 1
	}
	_ = os.Chmod(sock, 0o600)
	logf("agent listening on %s root=%s", sock, a.home)
	if err := agentServe(a, ln); err != nil {
		fmt.Fprintln(os.Stderr, "zone-agent:", err)
		return 1
	}
	return 0
}

var _ = time.Now
