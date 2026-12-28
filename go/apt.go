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
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// ---------- shared pod apt helper ----------
//
// Zones run as unprivileged uids under Landlock and cannot write /usr or
// /var/lib/dpkg. The supervisor (root, pod namespaces) therefore serves a
// root-only apt broker on a Unix socket that zones may connect to. The helper
// runs apt-get/apt/apt-cache as root so every zone installs into the pod's
// shared Ubuntu userland (backed by the PVC and shared by all zones).
//
// Safety: only a small set of read/install/remove subcommands is accepted, and
// options that could execute commands or load config files (-o, -c,
// --pre-invoke/--post-invoke, ...) plus local .deb/URL/path arguments are
// rejected. That keeps a zone from turning apt into arbitrary root execution.

const (
	aptSockPath = "/run/zone-apt.sock"
	aptRealDir  = "/usr/bin/"
)

type aptRequest struct {
	Type string   `json:"type"` // req | stdin | stdin_eof
	Tool string   `json:"tool,omitempty"`
	Args []string `json:"args,omitempty"`
	B64  string   `json:"b64,omitempty"`
}

type aptFrame struct {
	Type    string `json:"type"` // out | err | exit
	Stream  string `json:"stream,omitempty"`
	B64     string `json:"b64,omitempty"`
	Message string `json:"message,omitempty"`
	Code    int    `json:"code,omitempty"`
}

var aptMu sync.Mutex

func startAptServer() {
	if os.Getenv("ZONE_APT_SOCKET") == "-" {
		return
	}
	_ = os.Remove(aptSockPath)
	ln, err := net.Listen("unix", aptSockPath)
	if err != nil {
		logf("WARN: apt helper listen %s: %v", aptSockPath, err)
		return
	}
	_ = os.Chmod(aptSockPath, 0o666)
	logf("apt helper listening on %s", aptSockPath)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				continue
			}
			go handleAptConn(c)
		}
	}()
}

func aptPeerAllowed(c net.Conn) bool {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return false
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return false
	}
	uid := -1
	_ = raw.Control(func(fd uintptr) {
		cred, err := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		if err == nil {
			uid = int(cred.Uid)
		}
	})
	// Supervisor sees outer uids: 0 for the pod root, uidMapBase.. for zones.
	return uid == 0 || (uid >= uidMapBase && uid < uidMapBase+uidMapCount)
}

func handleAptConn(c net.Conn) {
	defer c.Close()
	if !aptPeerAllowed(c) {
		writeAptFrame(c, nil, aptFrame{Type: "err", Message: "permission denied"})
		return
	}
	br := bufio.NewReaderSize(c, 64*1024)
	line, err := readAptLine(br)
	if err != nil {
		return
	}
	var req aptRequest
	if err := json.Unmarshal(line, &req); err != nil || req.Type != "req" {
		writeAptFrame(c, nil, aptFrame{Type: "err", Message: "invalid request"})
		return
	}
	if err := validateAptCall(req.Tool, req.Args); err != nil {
		writeAptFrame(c, nil, aptFrame{Type: "err", Message: err.Error()})
		return
	}

	aptMu.Lock()
	defer aptMu.Unlock()

	cmd := exec.Command(aptRealDir+req.Tool, req.Args...)
	cmd.Dir = "/"
	cmd.Env = aptServerEnv()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		writeAptFrame(c, nil, aptFrame{Type: "err", Message: err.Error()})
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		writeAptFrame(c, nil, aptFrame{Type: "err", Message: err.Error()})
		return
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		writeAptFrame(c, nil, aptFrame{Type: "err", Message: err.Error()})
		return
	}
	if err := cmd.Start(); err != nil {
		writeAptFrame(c, nil, aptFrame{Type: "err", Message: err.Error()})
		return
	}

	var sendMu sync.Mutex
	send := func(f aptFrame) { writeAptFrame(c, &sendMu, f) }
	// Forward client stdin frames to the process. Stop when the process ends
	// or the client disconnects.
	go func() {
		for {
			line, err := readAptLine(br)
			if err != nil {
				_ = stdin.Close()
				return
			}
			var f aptRequest
			if json.Unmarshal(line, &f) != nil {
				continue
			}
			switch f.Type {
			case "stdin":
				if b, err := base64.StdEncoding.DecodeString(f.B64); err == nil {
					_, _ = stdin.Write(b)
				}
			case "stdin_eof":
				_ = stdin.Close()
				return
			}
		}
	}()

	var wg sync.WaitGroup
	stream := func(r io.Reader, name string) {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				send(aptFrame{Type: "out", Stream: name, B64: base64.StdEncoding.EncodeToString(buf[:n])})
			}
			if err != nil {
				return
			}
		}
	}
	wg.Add(2)
	go stream(stdout, "stdout")
	go stream(stderr, "stderr")
	wg.Wait()
	err = cmd.Wait()
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			code = 1
			send(aptFrame{Type: "out", Stream: "stderr", B64: base64.StdEncoding.EncodeToString([]byte(err.Error() + "\n"))})
		}
	}
	send(aptFrame{Type: "exit", Code: code})
}

func aptServerEnv() []string {
	env := []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/root",
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"DEBIAN_FRONTEND=noninteractive",
		"no_proxy=" + defaultNoProxy,
	}
	if proxy := proxyURL(); proxy != "" {
		env = append(env, "http_proxy="+proxy, "https_proxy="+proxy)
	}
	return env
}

func readAptLine(r *bufio.Reader) ([]byte, error) {
	line, err := r.ReadBytes('\n')
	if err != nil {
		return nil, err
	}
	if len(line) > 1<<20 {
		return nil, fmt.Errorf("request too large")
	}
	return line, nil
}

func writeAptFrame(w io.Writer, mu *sync.Mutex, f aptFrame) {
	b, _ := json.Marshal(f)
	b = append(b, '\n')
	if mu != nil {
		mu.Lock()
		defer mu.Unlock()
	}
	_, _ = w.Write(b)
}

var aptGetCommands = map[string]bool{
	"update": true, "upgrade": true, "full-upgrade": true, "dist-upgrade": true,
	"install": true, "remove": true, "purge": true, "autoremove": true,
	"autoclean": true, "clean": true, "check": true, "satisfy": true,
	"show": true, "search": true, "list": true, "policy": true,
	"depends": true, "rdepends": true, "markauto": true, "unmarkauto": true,
	"build-dep": false, "source": false, "download": false, "dselect-upgrade": true,
}

var aptCommands = map[string]bool{
	"update": true, "upgrade": true, "full-upgrade": true, "dist-upgrade": true,
	"install": true, "remove": true, "purge": true, "autoremove": true,
	"autoclean": true, "clean": true, "check": true, "satisfy": true,
	"show": true, "search": true, "list": true, "policy": true,
	"depends": true, "rdepends": true, "markauto": true, "unmarkauto": true,
	"dselect-upgrade": true,
}

var aptCacheCommands = map[string]bool{
	"show": true, "search": true, "policy": true, "depends": true,
	"rdepends": true, "pkgnames": true, "stats": true, "unmet": true,
	"madison": true, "showsrc": true, "dump": true, "dumpavail": true,
	"gencaches": true,
}

// safeAptOptions is an allowlist of options that cannot execute commands or
// load arbitrary configuration. Everything else (including -o, -c, bundled
// short options such as -yo, --pre-invoke/--post-invoke, --config-file) is
// rejected.
var safeAptOptions = map[string]bool{
	"-y": true, "--yes": true, "--assume-yes": true, "--assume-no": true,
	"-q": true, "-qq": true, "-qqq": true, "--quiet": true,
	"--no-install-recommends": true, "--install-recommends": true,
	"--no-install-suggests": true, "--install-suggests": true,
	"--reinstall": true, "--purge": true, "--auto-remove": true,
	"--fix-broken": true, "-f": true, "--fix-missing": true,
	"--allow-downgrades": true, "--allow-change-held-packages": true,
	"--allow-unauthenticated": false, "--only-upgrade": true,
	"--no-upgrade": true, "--no-remove": true, "--download-only": true,
	"--print-uris": true, "--just-print": true, "--dry-run": true,
	"-s": true, "--simulate": true, "--show-upgraded": true, "-u": true,
	"--with-new-pkgs": true, "--no-auto-remove": true,
	"-V": true, "--version": true, "-h": true, "--help": true,
	"-v": true, "--verbose": true,
	"--installed": true, "--upgradable": true, "--all-versions": true,
	"--manual-installed": true, "--all-names": true, "--full": true,
	"--names-only": true, "--no-all-versions": true,
	"--cache": true, "--no-cache": true, "--recursive": true,
	"--important": true, "--installed-only": true, "--not-installed": true,
	"--no-generate": true, "--all": true,
}

func validateAptCall(tool string, args []string) error {
	var allowed map[string]bool
	switch tool {
	case "apt-get":
		allowed = aptGetCommands
	case "apt":
		allowed = aptCommands
	case "apt-cache":
		allowed = aptCacheCommands
	default:
		return fmt.Errorf("unsupported tool %q", tool)
	}
	if len(args) > 64 {
		return fmt.Errorf("too many arguments")
	}
	command := ""
	optionsEnded := false
	for _, a := range args {
		if len(a) > 1024 || strings.ContainsAny(a, "\x00\n\r") {
			return fmt.Errorf("invalid argument")
		}
		if !optionsEnded && a == "--" {
			optionsEnded = true
			continue
		}
		if !optionsEnded && strings.HasPrefix(a, "-") {
			if !safeAptOptions[a] {
				return fmt.Errorf("option not allowed: %s", a)
			}
			continue
		}
		if command == "" {
			if !allowed[a] {
				return fmt.Errorf("command not allowed: %s", a)
			}
			command = a
			continue
		}
		if strings.HasPrefix(a, ".") || strings.HasPrefix(a, "/") || strings.HasPrefix(a, "~") ||
			strings.Contains(a, "://") || strings.HasSuffix(a, ".deb") {
			return fmt.Errorf("argument must be a package name: %s", a)
		}
		if strings.Contains(a, "/") {
			// Only pkg/release (apt install pkg/resolute) is allowed.
			parts := strings.Split(a, "/")
			if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
				return fmt.Errorf("argument must be a package name: %s", a)
			}
		}
	}
	if command == "" {
		return fmt.Errorf("missing command")
	}
	return nil
}

// aptClientMain is the zone-side client: it forwards one apt invocation to the
// supervisor's apt helper and relays stdout/stderr/stdin and the exit code.
func aptClientMain(args []string) int {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "apt-client: missing tool")
		return 2
	}
	tool, toolArgs := args[0], args[1:]
	conn, err := net.Dial("unix", aptSockPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: apt helper is unavailable: %v\n", tool, err)
		return 1
	}
	defer conn.Close()

	enc := json.NewEncoder(conn)
	if err := enc.Encode(aptRequest{Type: "req", Tool: tool, Args: toolArgs}); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", tool, err)
		return 1
	}
	var writeMu sync.Mutex
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 {
				writeMu.Lock()
				_ = enc.Encode(aptRequest{Type: "stdin", B64: base64.StdEncoding.EncodeToString(buf[:n])})
				writeMu.Unlock()
			}
			if err != nil {
				writeMu.Lock()
				_ = enc.Encode(aptRequest{Type: "stdin_eof"})
				writeMu.Unlock()
				return
			}
		}
	}()

	br := bufio.NewReaderSize(conn, 64*1024)
	for {
		line, err := readAptLine(br)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: connection to apt helper closed\n", tool)
			return 1
		}
		var f aptFrame
		if err := json.Unmarshal(line, &f); err != nil {
			continue
		}
		switch f.Type {
		case "out":
			b, _ := base64.StdEncoding.DecodeString(f.B64)
			if f.Stream == "stderr" {
				_, _ = os.Stderr.Write(b)
			} else {
				_, _ = os.Stdout.Write(b)
			}
		case "err":
			fmt.Fprintf(os.Stderr, "%s: %s\n", tool, f.Message)
			return 1
		case "exit":
			return f.Code
		}
	}
}
