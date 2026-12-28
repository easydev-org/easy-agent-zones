package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func sockConn() (net.Conn, error) {
	path := os.Getenv("ZONE_SOCK")
	if path == "" {
		path = sockPath
	}
	return net.Dial("unix", path)
}

func call(req apiRequest) (*apiResponse, error) {
	c, err := sockConn()
	if err != nil {
		return nil, err
	}
	defer c.Close()
	b, _ := json.Marshal(req)
	b = append(b, '\n')
	if _, err := c.Write(b); err != nil {
		return nil, err
	}
	var resp apiResponse
	if err := json.NewDecoder(c).Decode(&resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func usage() {
	fmt.Println(`usage: zonectl <command> ...
  ping
  status
  list                        # list registered zones (name, id, ip)
  add <name> [--mem 16g] [--cpu 2] [--pids 512] [--proxy URL]   # dynamically add a zone by name
  del <name> [--keep-files]   # dynamically delete a zone (processes + netns + veth + files)
  limits [<name>]             # show limits, live usage and last OOM event (all zones or one)
  oomlog <name> [lines]       # show OOM history of a zone (killed processes, time, rss)
  limits <name> --mem 16g --cpu 2 --pids 512      # set cgroup limits (dynamic, no restart)
  start [count]               # create/re-adopt default zones zone001..zoneNNN
  exec <zone> [--cwd DIR] -- <cmd...>
  svc ls <zone>
  svc add <zone> <name> -- <cmd...>
  svc del <zone> <name>
  svc start|stop|restart|status|enable|disable <zone> <name>
  svc logs <zone> <name> [lines]
  enter <zone>       # interactive shell in zone (PTY)
  restart            # restart the whole zone-network service (holder)`)
}

func ctlClient(args []string) int {
	op := args[0]
	switch op {
	case "ping":
		r, err := call(apiRequest{Op: "ping"})
		if err != nil {
			fmt.Println("ERROR:", err)
			return 1
		}
		fmt.Printf("map[ok:true pid:%d]\n", r.PID)
	case "status":
		r, err := call(apiRequest{Op: "status"})
		if err != nil {
			fmt.Println("ERROR:", err)
			return 1
		}
		fmt.Printf("map[keepers:%d ok:true zones:%d]\n", r.Keepers, r.Zones)
	case "list":
		r, err := call(apiRequest{Op: "list"})
		if err != nil || !r.OK {
			fmt.Println("ERROR:", errOr(r, err))
			return 1
		}
		for _, n := range r.Names {
			fmt.Println(n)
		}
	case "add":
		if len(args) < 2 {
			usage()
			return 2
		}
		zoneName := ""
		req := apiRequest{Op: "add"}
		for i := 1; i < len(args); i++ {
			switch args[i] {
			case "--mem":
				i++
				if i >= len(args) {
					usage()
					return 2
				}
				v, err := parseBytes(args[i])
				if err != nil {
					fmt.Fprintln(os.Stderr, "ERROR:", err)
					return 2
				}
				req.MemoryMax = v
				req.HasMem = true
			case "--cpu":
				i++
				if i >= len(args) {
					usage()
					return 2
				}
				v, _ := strconv.ParseFloat(args[i], 64)
				req.CPUMax = v
				req.HasCPU = true
			case "--pids":
				i++
				if i >= len(args) {
					usage()
					return 2
				}
				v, _ := strconv.ParseInt(args[i], 10, 64)
				req.PidsMax = v
				req.HasPids = true
			case "--proxy":
				i++
				if i >= len(args) {
					usage()
					return 2
				}
				req.Proxy = args[i]
				req.HasProxy = true
			default:
				if zoneName == "" {
					zoneName = args[i]
				}
			}
		}
		req.Zone = zoneName
		r, err := call(req)
		if err != nil || !r.OK {
			fmt.Println("ERROR:", errOr(r, err))
			return 1
		}
		fmt.Printf("map[ip:%s ok:true id:%d]\n", r.IP, r.Count)
	case "limits":
		req := apiRequest{Op: "limits"}
		zoneName := ""
		for i := 1; i < len(args); i++ {
			switch args[i] {
			case "--mem":
				i++
				if i >= len(args) {
					usage()
					return 2
				}
				v, err := parseBytes(args[i])
				if err != nil {
					fmt.Fprintln(os.Stderr, "ERROR:", err)
					return 2
				}
				req.MemoryMax = v
				req.HasMem = true
			case "--cpu":
				i++
				if i >= len(args) {
					usage()
					return 2
				}
				v, _ := strconv.ParseFloat(args[i], 64)
				req.CPUMax = v
				req.HasCPU = true
			case "--pids":
				i++
				if i >= len(args) {
					usage()
					return 2
				}
				v, _ := strconv.ParseInt(args[i], 10, 64)
				req.PidsMax = v
				req.HasPids = true
			default:
				if zoneName == "" {
					zoneName = args[i]
				}
			}
		}
		req.Zone = zoneName
		r, err := call(req)
		if err != nil || !r.OK {
			fmt.Fprintln(os.Stderr, "ERROR:", errOr(r, err))
			return 1
		}
		for _, l := range r.Limits {
			fmt.Printf("%-12s id=%-4d ip=%-14s mem=%-8s cpu=%-5g pids=%d\n", l.Name, l.ID, l.IP,
				fmtBytes(l.MemoryMax), l.CPUMax, l.PidsMax)
			if l.Proxy != "" {
				fmt.Printf("             proxy: %s\n", l.Proxy)
			}
			if l.Stats != nil {
				fmt.Printf("             current: mem=%s peak=%s cpu=%s pids=%d oom_kills=%d\n",
					fmtBytes(l.Stats.MemoryCurrent), fmtBytes(l.Stats.MemoryPeak), fmtCPUTime(l.Stats.CPUUsageUsec), l.Stats.PidsCurrent, l.Stats.OOMKills)
			}
			if l.LastOOM != nil {
				fmt.Printf("             last OOM: %s kind=%s rss=%s limit=%s", l.LastOOM.Time, l.LastOOM.Kind,
					fmtBytes(l.LastOOM.RSSBytes), fmtBytes(l.LastOOM.Limit))
				if l.LastOOM.Exit != 0 {
					fmt.Printf(" exit=%d", l.LastOOM.Exit)
				}
				fmt.Println()
				for _, v := range l.LastOOM.Victims {
					fmt.Printf("               killed: %s\n", v)
				}
			}
		}
	case "oomlog":
		if len(args) < 2 {
			usage()
			return 2
		}
		lines := 50
		if len(args) > 2 {
			lines, _ = strconv.Atoi(args[2])
		}
		r, err := call(apiRequest{Op: "oomlog", Zone: args[1], Lines: lines})
		if err != nil || !r.OK {
			fmt.Fprintln(os.Stderr, "ERROR:", errOr(r, err))
			return 1
		}
		if r.LastOOM != nil {
			b, _ := json.MarshalIndent(r.LastOOM, "", "  ")
			fmt.Println("last OOM:")
			fmt.Println(string(b))
		}
		if len(r.Lines) == 0 {
			fmt.Println("(no OOM history)")
		} else {
			fmt.Println("oom.log:")
			fmt.Println(strings.Join(r.Lines, "\n"))
		}
	case "del", "rm":
		if len(args) < 2 {
			usage()
			return 2
		}
		keep := len(args) > 2 && args[2] == "--keep-files"
		r, err := call(apiRequest{Op: "del", Zone: args[1], KeepFiles: keep})
		if err != nil || !r.OK {
			fmt.Println("ERROR:", errOr(r, err))
			return 1
		}
		fmt.Println("map[ok:true]")
	case "start":
		count := defaultZones
		if len(args) > 1 {
			count, _ = strconv.Atoi(args[1])
		}
		r, err := call(apiRequest{Op: "start", Count: count})
		if err != nil || !r.OK {
			fmt.Println("ERROR:", errOr(r, err))
			return 1
		}
		fmt.Printf("map[count:%d ok:true]\n", r.Count)
	case "exec":
		return cmdExec(args[1:])
	case "enter":
		return cmdEnter(args[1:])
	case "svc":
		return cmdSvc(args[1:])
	case "restart":
		return cmdRestart()
	case "debug":
		r, err := call(apiRequest{Op: "debug", Cmd: args[1:]})
		if err != nil || !r.OK {
			fmt.Println("ERROR:", errOr(r, err))
			return 1
		}
		fmt.Print(r.Stdout)
		if r.Stderr != "" {
			fmt.Fprint(os.Stderr, r.Stderr)
		}
		return r.RC
	default:
		usage()
		return 2
	}
	return 0
}

func errOr(r *apiResponse, err error) string {
	if err != nil {
		return err.Error()
	}
	if r != nil && r.Error != "" {
		return r.Error
	}
	return "unknown error"
}

func cmdExec(args []string) int {
	if len(args) < 1 {
		usage()
		return 2
	}
	zone := args[0]
	rest := args[1:]
	cwd := ""
	if len(rest) >= 2 && rest[0] == "--cwd" {
		cwd = rest[1]
		rest = rest[2:]
	}
	if len(rest) > 0 && rest[0] == "--" {
		rest = rest[1:]
	}
	if len(rest) == 0 {
		fmt.Fprintln(os.Stderr, "no command")
		return 2
	}
	r, err := call(apiRequest{Op: "exec", Zone: zone, Cmd: rest, Cwd: cwd})
	if err != nil || !r.OK {
		fmt.Fprintln(os.Stderr, "ERROR:", errOr(r, err))
		return 1
	}
	fmt.Fprint(os.Stdout, r.Stdout)
	fmt.Fprint(os.Stderr, r.Stderr)
	return r.RC
}

func cmdEnter(args []string) int {
	if len(args) < 1 {
		usage()
		return 2
	}
	zone := args[0]
	// Get local terminal size.
	rows, cols := uint16(24), uint16(80)
	if ws, err := unix.IoctlGetWinsize(int(os.Stdin.Fd()), unix.TIOCGWINSZ); err == nil {
		rows, cols = ws.Row, ws.Col
	}
	c, err := sockConn()
	if err != nil {
		fmt.Fprintln(os.Stderr, "ERROR:", err)
		return 1
	}
	defer c.Close()
	b, _ := json.Marshal(apiRequest{Op: "enter", Zone: zone, Rows: int(rows), Cols: int(cols)})
	b = append(b, '\n')
	if _, err := c.Write(b); err != nil {
		fmt.Fprintln(os.Stderr, "ERROR:", err)
		return 1
	}
	// Raw mode on stdin while attached.
	fd := int(os.Stdin.Fd())
	hasTTY := false
	var old *unix.Termios
	if t, err := unix.IoctlGetTermios(fd, unix.TCGETS); err == nil {
		old = t
		hasTTY = true
		raw := *t
		raw.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
		raw.Oflag &^= unix.OPOST
		raw.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
		raw.Cflag &^= unix.CSIZE | unix.PARENB
		raw.Cflag |= unix.CS8
		raw.Cc[unix.VMIN] = 1
		raw.Cc[unix.VTIME] = 0
		_ = unix.IoctlSetTermios(fd, unix.TCSETS, &raw)
	}
	if hasTTY {
		defer unix.IoctlSetTermios(fd, unix.TCSETS, old)
	}
	// Also react to terminal resize by forwarding updated size through the
	// socket? The server side keeps the initial size; ok for now.
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(c, os.Stdin)
		if uc, ok := c.(*net.UnixConn); ok {
			_ = uc.CloseWrite()
		}
		close(done)
	}()
	_, _ = io.Copy(os.Stdout, c)
	if hasTTY {
		_ = unix.IoctlSetTermios(fd, unix.TCSETS, old)
	}
	return 0
}

func cmdSvc(args []string) int {
	if len(args) < 2 {
		usage()
		return 2
	}
	sub := args[0]
	zone := args[1]
	switch sub {
	case "ls":
		r, err := call(apiRequest{Op: "svc_list", Zone: zone})
		if err != nil || !r.OK {
			fmt.Fprintln(os.Stderr, "ERROR:", errOr(r, err))
			return 1
		}
		if len(r.Services) == 0 {
			fmt.Printf("%s: (no services)\n", zone)
			return 0
		}
		for _, s := range r.Services {
			down := ""
			if d, _ := s["down"].(bool); d {
				down = "DOWN "
			}
			fmt.Printf("  %-20s %s%v\n", s["name"], down, s["status"])
		}
	case "add":
		if len(args) < 3 {
			usage()
			return 2
		}
		if sub == "add" && len(args) < 4 {
			usage()
			return 2
		}
		name := args[2]
		rest := args[3:]
		if len(rest) > 0 && rest[0] == "--" {
			rest = rest[1:]
		}
		r, err := call(apiRequest{Op: "svc_add", Zone: zone, Name: name, Cmd: rest})
		if err != nil {
			fmt.Fprintln(os.Stderr, "ERROR:", err)
			return 1
		}
		b, _ := json.Marshal(map[string]any{"ok": r.OK, "service": r.Service, "runsvdir": r.Runsvdir, "path": r.Path, "error": r.Error})
		fmt.Println(string(b))
		if !r.OK {
			return 1
		}
	case "del":
		if len(args) < 3 {
			usage()
			return 2
		}
		r, err := call(apiRequest{Op: "svc_del", Zone: zone, Name: args[2]})
		if err != nil {
			fmt.Fprintln(os.Stderr, "ERROR:", err)
			return 1
		}
		b, _ := json.Marshal(map[string]any{"ok": r.OK, "error": r.Error})
		fmt.Println(string(b))
		if !r.OK {
			return 1
		}
	case "start", "stop", "restart", "status", "enable", "disable":
		if len(args) < 3 {
			usage()
			return 2
		}
		r, err := call(apiRequest{Op: "svc_ctl", Zone: zone, Name: args[2], Action: sub})
		if err != nil {
			fmt.Fprintln(os.Stderr, "ERROR:", err)
			return 1
		}
		if r.Stdout != "" {
			fmt.Fprint(os.Stdout, r.Stdout)
		}
		if r.Stderr != "" {
			fmt.Fprint(os.Stderr, r.Stderr)
		}
		if !r.OK && r.Error != "" {
			fmt.Fprintln(os.Stderr, "ERROR:", r.Error)
		}
		if !r.OK {
			return 1
		}
	case "logs":
		if len(args) < 3 {
			usage()
			return 2
		}
		lines := 100
		if len(args) > 3 {
			lines, _ = strconv.Atoi(args[3])
		}
		r, err := call(apiRequest{Op: "svc_logs", Zone: zone, Name: args[2], Lines: lines})
		if err != nil || !r.OK {
			fmt.Fprintln(os.Stderr, "ERROR:", errOr(r, err))
			return 1
		}
		fmt.Println(strings.Join(r.Lines, "\n"))
	default:
		usage()
		return 2
	}
	return 0
}

// cmdRestart kills the holder process; the runit service (supervisor) notices,
// exits, and runit restarts it with a fresh holder and fresh zone netns.
func cmdRestart() int {
	// Kill holder if present.
	pidBytes, err := os.ReadFile(filepath.Join(runDir, "holder.pid"))
	if err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes))); err == nil && pid > 1 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			fmt.Println("killed holder", pid)
		}
	}
	// Wait for the old holder to disappear and clean up stale zone processes.
	for i := 0; i < 30; i++ {
		if pidBytes, err := os.ReadFile(filepath.Join(runDir, "holder.pid")); err == nil {
			pid, _ := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
			if pid <= 1 || !procAlive(pid) {
				break
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	// The runit supervisor restarts automatically after the holder exits and
	// cleans up leftover zone processes on startup.
	// Wait for the new socket.
	for i := 0; i < 900; i++ {
		if _, err := os.Stat(sockPath); err == nil {
			time.Sleep(600 * time.Millisecond)
			r, err := call(apiRequest{Op: "status"})
			if err == nil && r.OK {
				fmt.Printf("status: map[keepers:%d ok:true zones:%d]\n", r.Keepers, r.Zones)
				return 0
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	fmt.Println("status: socket not ready")
	return 1
}

func procAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

func fmtCPUTime(usec int64) string {
	return fmt.Sprintf("%.2fs", float64(usec)/1e6)
}
