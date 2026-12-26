package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Soft-limit machinery was removed: limits are now real cgroup v2 limits
// (see cgroup.go). This file keeps small shared helpers (size parsing/format,
// OOM event records) used by the cgroup observer and the CLI.

type oomRecord struct {
	Time      string   `json:"time"`
	Zone      string   `json:"zone"`
	ID        int      `json:"id"`
	UID       int      `json:"uid"`
	RSSBytes  int64    `json:"rss_bytes"`
	Limit     int64    `json:"limit_bytes"`
	Kind      string   `json:"kind"` // "exec" or "service"
	Exit      int      `json:"exit_code,omitempty"`
	VictimPID int      `json:"victim_pid,omitempty"`
	VictimRSS int64    `json:"victim_rss_bytes,omitempty"`
	Victims   []string `json:"victims,omitempty"`
	OOMKills  int64    `json:"oom_kill_count,omitempty"`
}

func writeLastOOM(z *Zone, rec oomRecord) {
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(z.Dir(), "last_oom.json"), b, 0o644)
	_ = os.Chown(filepath.Join(z.Dir(), "last_oom.json"), z.UID(), z.UID())
}

func fmtBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1fGiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1fMiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1fKiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%dB", n)
}

// parseBytes parses sizes like "16g", "16GiB", "512m", "1024" (bytes).
// "0", "none", "unlimited" mean no limit.
func parseBytes(s string) (int64, error) {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" || s == "0" || s == "none" || s == "unlimited" {
		return 0, nil
	}
	mult := int64(1)
	for _, suf := range []struct {
		s string
		m int64
	}{
		{"gib", 1 << 30}, {"gb", 1 << 30}, {"g", 1 << 30},
		{"mib", 1 << 20}, {"mb", 1 << 20}, {"m", 1 << 20},
		{"kib", 1 << 10}, {"kb", 1 << 10}, {"k", 1 << 10},
		{"b", 1},
	} {
		if strings.HasSuffix(s, suf.s) {
			s = strings.TrimSuffix(s, suf.s)
			mult = suf.m
			break
		}
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	return int64(f * float64(mult)), nil
}

func defaultMemoryMax() int64 {
	v, err := parseBytes(os.Getenv("ZONE_MEMORY_MAX"))
	if err != nil {
		return 0
	}
	return v
}

func defaultCPUMax() float64 {
	v, _ := strconv.ParseFloat(strings.TrimSpace(os.Getenv("ZONE_CPU_MAX")), 64)
	return v
}

func defaultPidsMax() int64 {
	v, _ := strconv.ParseInt(strings.TrimSpace(os.Getenv("ZONE_PIDS_MAX")), 10, 64)
	return v
}
