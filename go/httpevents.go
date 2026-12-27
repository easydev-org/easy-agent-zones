package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------- process event log + subscriptions ----------
//
// Every zone process the daemon starts is a child of the daemon (through
// __zone-exec), so the daemon is the one source of truth for start/kill/exit
// events. Each transition is:
//   1. appended to /root/zones/run/events/<zone>.jsonl (seq, ts, ...), and
//   2. published to in-memory subscribers, which the HTTP SSE endpoint streams.
//
// Events survive daemon restarts: on startup the daemon reconciles the logs
// (running -> killed daemon-restart + exit; starting -> failed), then clients
// reconnect with Last-Event-ID and replay what they missed.

type ProcEvent struct {
	Seq     uint64         `json:"seq"`
	TS      string         `json:"ts"`
	Zone    string         `json:"zone"`
	Proc    string         `json:"proc,omitempty"`
	Type    string         `json:"type"` // proc.start|proc.started|proc.killed|proc.exit|proc.failed|zone.oom|daemon.started
	Argv    []string       `json:"argv,omitempty"`
	Cwd     string         `json:"cwd,omitempty"`
	Mode    string         `json:"mode,omitempty"`
	PID     int            `json:"pid,omitempty"`
	Code    *int           `json:"code,omitempty"`
	Signal  string         `json:"signal,omitempty"`
	By      string         `json:"by,omitempty"`
	Reason  string         `json:"reason,omitempty"`
	Message string         `json:"message,omitempty"`
	Bytes   int64          `json:"bytes,omitempty"`
	Lines   int64          `json:"lines,omitempty"`
	Extra   map[string]any `json:"extra,omitempty"`
}

type eventSub struct {
	zone   string
	proc   string
	ch     chan ProcEvent
	mu     sync.Mutex
	seq    uint64 // last seq sent to this subscriber
	closed bool
}

type eventHub struct {
	mu      sync.Mutex
	seq     uint64
	subs    map[*eventSub]struct{}
	logDir  string
	fileMu  map[string]*sync.Mutex
	fileMuM sync.Mutex
}

func newEventHub() *eventHub {
	h := &eventHub{
		subs:   map[*eventSub]struct{}{},
		logDir: filepath.Join(runDir, "events"),
		fileMu: map[string]*sync.Mutex{},
	}
	_ = os.MkdirAll(h.logDir, 0o700)
	h.seq = h.recoverSeq()
	return h
}

func (h *eventHub) zoneFile(zone string) string {
	return filepath.Join(h.logDir, zone+".jsonl")
}

func (h *eventHub) lockFor(zone string) *sync.Mutex {
	h.fileMuM.Lock()
	defer h.fileMuM.Unlock()
	m := h.fileMu[zone]
	if m == nil {
		m = &sync.Mutex{}
		h.fileMu[zone] = m
	}
	return m
}

// recoverSeq finds the highest seq in any zone log.
func (h *eventHub) recoverSeq() uint64 {
	var max uint64
	entries, _ := os.ReadDir(h.logDir)
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		f, err := os.Open(filepath.Join(h.logDir, e.Name()))
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var ev ProcEvent
			if json.Unmarshal(sc.Bytes(), &ev) == nil && ev.Seq > max {
				max = ev.Seq
			}
		}
		_ = f.Close()
	}
	return max
}

// emit assigns a seq, appends the event to the zone log, and fans it out.
func (h *eventHub) emit(ev ProcEvent) ProcEvent {
	h.mu.Lock()
	h.seq++
	ev.Seq = h.seq
	if ev.TS == "" {
		ev.TS = time.Now().UTC().Format(time.RFC3339Nano)
	}
	subs := make([]*eventSub, 0, len(h.subs))
	for s := range h.subs {
		subs = append(subs, s)
	}
	h.mu.Unlock()

	if ev.Zone != "" {
		m := h.lockFor(ev.Zone)
		m.Lock()
		if f, err := os.OpenFile(h.zoneFile(ev.Zone), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			b, _ := json.Marshal(ev)
			_, _ = f.Write(append(b, '\n'))
			_ = f.Close()
		}
		m.Unlock()
	}

	for _, s := range subs {
		if s.zone != "" && s.zone != ev.Zone {
			continue
		}
		if s.proc != "" && s.proc != ev.Proc {
			continue
		}
		s.mu.Lock()
		if !s.closed {
			select {
			case s.ch <- ev:
			default:
				// Slow subscriber: drop it; it reconnects with Last-Event-ID.
				s.closed = true
				close(s.ch)
			}
		}
		s.mu.Unlock()
	}
	return ev
}

func (h *eventHub) subscribe(zone, proc string) *eventSub {
	s := &eventSub{zone: zone, proc: proc, ch: make(chan ProcEvent, 1024)}
	h.mu.Lock()
	h.subs[s] = struct{}{}
	h.mu.Unlock()
	return s
}

func (h *eventHub) unsubscribe(s *eventSub) {
	h.mu.Lock()
	delete(h.subs, s)
	h.mu.Unlock()
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.ch)
	}
	s.mu.Unlock()
}

// replay returns events for a zone (or all zones when zone == "") with seq > since, in order.
func (h *eventHub) replay(zone string, since uint64) []ProcEvent {
	var files []string
	if zone != "" {
		files = []string{h.zoneFile(zone)}
	} else {
		entries, _ := os.ReadDir(h.logDir)
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".jsonl") {
				files = append(files, filepath.Join(h.logDir, e.Name()))
			}
		}
	}
	var out []ProcEvent
	for _, file := range files {
		m := h.lockFor(strings.TrimSuffix(filepath.Base(file), ".jsonl"))
		m.Lock()
		f, err := os.Open(file)
		if err != nil {
			m.Unlock()
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var ev ProcEvent
			if json.Unmarshal(sc.Bytes(), &ev) == nil && ev.Seq > since {
				out = append(out, ev)
			}
		}
		_ = f.Close()
		m.Unlock()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out
}

// reconcile fixes logs after a daemon restart: processes that were running are
// gone (the daemon kills zone processes on restart), so close them out.
func (h *eventHub) reconcile() {
	entries, _ := os.ReadDir(h.logDir)
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		zone := strings.TrimSuffix(e.Name(), ".jsonl")
		evs := h.replay(zone, 0)
		open := map[string]string{} // proc -> last state (start|started|killed)
		order := []string{}
		for _, ev := range evs {
			if ev.Proc == "" {
				continue
			}
			switch ev.Type {
			case "proc.start":
				if _, ok := open[ev.Proc]; !ok {
					order = append(order, ev.Proc)
				}
				open[ev.Proc] = "start"
			case "proc.started":
				open[ev.Proc] = "started"
			case "proc.killed":
				open[ev.Proc] = "killed"
			case "proc.exit", "proc.failed":
				delete(open, ev.Proc)
			}
		}
		for _, proc := range order {
			state := open[proc]
			switch state {
			case "start":
				h.emit(ProcEvent{Zone: zone, Proc: proc, Type: "proc.failed", Message: "daemon restarted before the process started", Reason: "daemon-restart"})
			case "started", "killed":
				if state == "started" {
					h.emit(ProcEvent{Zone: zone, Proc: proc, Type: "proc.killed", Signal: "SIGKILL", By: "zone-daemon", Reason: "daemon-restart"})
				}
				h.emit(ProcEvent{Zone: zone, Proc: proc, Type: "proc.exit", Signal: "SIGKILL", Reason: "daemon-restart"})
			}
		}
	}
}

func parseLastEventID(r *httpRequest) uint64 {
	if v := r.header("Last-Event-ID"); v != "" {
		if n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64); err == nil {
			return n
		}
	}
	if v := r.query("since"); v != "" {
		if n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64); err == nil {
			return n
		}
	}
	return 0
}

var _ = fmt.Sprintf
