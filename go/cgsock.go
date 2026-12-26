package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
)

// cgroup RPC between the holder (inside a user namespace, cannot write
// cgroupfs) and the supervisor (parent, pod userns, has CAP_SYS_ADMIN).
// The supervisor owns cgroupSetup() and serves the requests on a Unix socket.

type cgRequest struct {
	Op   string  `json:"op"` // ensure | apply | add | remove | kill | stats
	Name string  `json:"name"`
	Mem  int64   `json:"mem"`
	CPU  float64 `json:"cpu"`
	Pids int64   `json:"pids"`
	PID  int     `json:"pid"`
}

type cgResponse struct {
	OK    bool         `json:"ok"`
	Error string       `json:"error,omitempty"`
	Ready bool         `json:"ready"`
	Stats *cgroupStats `json:"stats,omitempty"`
}

var (
	cgRPCReady bool // holder side: supervisor cgroup RPC available
)

func cgSockPath() string { return filepath.Join(runDir, "cgroup.sock") }

func cgCall(req cgRequest) (*cgResponse, error) {
	c, err := net.Dial("unix", cgSockPath())
	if err != nil {
		return nil, err
	}
	defer c.Close()
	b, _ := json.Marshal(req)
	if _, err := c.Write(append(b, '\n')); err != nil {
		return nil, err
	}
	var resp cgResponse
	if err := json.NewDecoder(c).Decode(&resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// cgReady asks the supervisor whether cgroup v2 is available and active.
func cgReady() bool {
	r, err := cgCall(cgRequest{Op: "ready"})
	return err == nil && r.OK && r.Ready
}

func cgEnsure(name string, mem int64, cpu float64, pids int64) error {
	_, err := cgCall(cgRequest{Op: "ensure", Name: name, Mem: mem, CPU: cpu, Pids: pids})
	return err
}

func cgApply(name string, mem int64, cpu float64, pids int64) error {
	_, err := cgCall(cgRequest{Op: "apply", Name: name, Mem: mem, CPU: cpu, Pids: pids})
	return err
}

func cgAdd(name string, pid int) error {
	_, err := cgCall(cgRequest{Op: "add", Name: name, PID: pid})
	return err
}

func cgRemove(name string) {
	_, _ = cgCall(cgRequest{Op: "remove", Name: name})
}

func cgStats(name string) *cgroupStats {
	r, err := cgCall(cgRequest{Op: "stats", Name: name})
	if err != nil || r == nil || !r.OK {
		return nil
	}
	return r.Stats
}

// supervisor side

type cgServer struct {
	ready bool
	mu    sync.Mutex
}

func startCgroupServer() *cgServer {
	s := &cgServer{}
	_ = os.MkdirAll(runDir, 0o755)
	_ = os.Remove(cgSockPath())
	ln, err := net.Listen("unix", cgSockPath())
	if err != nil {
		logf("WARN: cgroup server listen: %v", err)
		return s
	}
	_ = os.Chmod(cgSockPath(), 0o600)
	s.ready = true // cgroupSetup already ran before listen
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				continue
			}
			go s.handle(c)
		}
	}()
	return s
}

func (s *cgServer) handle(c net.Conn) {
	defer c.Close()
	if uid, ok := peerUID(c); ok && uid != 0 {
		_ = writeJSONLine(c, cgResponse{OK: false, Error: "permission denied"})
		return
	}
	br := bufio.NewReader(c)
	line, err := br.ReadBytes('\n')
	if err != nil {
		return
	}
	var req cgRequest
	if json.Unmarshal(line, &req) != nil {
		_ = writeJSONLine(c, cgResponse{OK: false, Error: "bad request"})
		return
	}
	resp := cgResponse{OK: true}
	switch req.Op {
	case "ready":
		resp.Ready = cgRealReady
	case "ensure":
		s.mu.Lock()
		if !cgRealReady {
			resp = cgResponse{OK: false, Error: "cgroup not ready"}
		} else if err := cgroupEnsureZone(req.Name, req.Mem, req.CPU, req.Pids); err != nil {
			resp = cgResponse{OK: false, Error: err.Error()}
		}
		s.mu.Unlock()
	case "apply":
		s.mu.Lock()
		if !cgRealReady {
			resp = cgResponse{OK: false, Error: "cgroup not ready"}
		} else if err := cgroupApplyLimits(req.Name, req.Mem, req.CPU, req.Pids); err != nil {
			resp = cgResponse{OK: false, Error: err.Error()}
		}
		s.mu.Unlock()
	case "add":
		s.mu.Lock()
		if !cgRealReady {
			resp = cgResponse{OK: false, Error: "cgroup not ready"}
		} else if err := cgroupAddPid(req.Name, req.PID); err != nil {
			resp = cgResponse{OK: false, Error: err.Error()}
		}
		s.mu.Unlock()
	case "remove":
		s.mu.Lock()
		if cgRealReady {
			cgroupRemoveZone(req.Name)
		}
		s.mu.Unlock()
	case "kill":
		s.mu.Lock()
		if cgRealReady {
			cgroupKillAll(req.Name)
		}
		s.mu.Unlock()
	case "stats":
		if cgRealReady {
			resp.Stats = cgroupReadStats(req.Name)
		}
	default:
		resp = cgResponse{OK: false, Error: "unknown op"}
	}
	_ = writeJSONLine(c, resp)
}

func writeJSONLine(c net.Conn, v any) error {
	b, _ := json.Marshal(v)
	_, err := c.Write(append(b, '\n'))
	return err
}

var _ = fmt.Sprintf
