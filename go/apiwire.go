package main

import (
	"strings"
	"syscall"
)

// apiRequestExt is the control-socket request. Zonecode no longer uses the
// control socket for execution or files (it talks to per-zone agents speaking
// the worker wire protocol); the remaining fields serve zone management ops.
type apiRequestExt struct {
	Op        string   `json:"op"`
	Zone      string   `json:"zone"`
	Cwd       string   `json:"cwd,omitempty"`
	Cmd       []string `json:"cmd,omitempty"`
	Count     int      `json:"count,omitempty"`
	Name      string   `json:"name,omitempty"`
	Action    string   `json:"action,omitempty"`
	Lines     int      `json:"lines,omitempty"`
	Rows      int      `json:"rows,omitempty"`
	Cols      int      `json:"cols,omitempty"`
	KeepFiles bool     `json:"keep_files,omitempty"`
	MemoryMax int64    `json:"memory_max,omitempty"`
	CPUMax    float64  `json:"cpu_max,omitempty"`
	PidsMax   int64    `json:"pids_max,omitempty"`
	HasMem    bool     `json:"has_mem,omitempty"`
	HasCPU    bool     `json:"has_cpu,omitempty"`
	HasPids   bool     `json:"has_pids,omitempty"`
	Proxy     string   `json:"proxy,omitempty"`
	HasProxy  bool     `json:"has_proxy,omitempty"`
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
