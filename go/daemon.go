package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/vishvananda/netlink"
)

const (
	defaultZones = 100
	maxZones     = 1000
)

var (
	bridgeName   = envOr("ZONE_BRIDGE", "br0")
	bridgeIP     = envOr("ZONE_BRIDGE_IP", "10.200.0.1")
	bridgeMask   = envOr("ZONE_BRIDGE_MASK", "16")
	zoneSubnet   = envOr("ZONE_SUBNET", "10.200")
	uplinkHolder = envOr("ZONE_UPLINK_HOLDER", "up-holder")
	uplinkPod    = envOr("ZONE_UPLINK_POD", "up-pod")
	uplinkIP     = envOr("ZONE_UPLINK_IP", "10.201.0.2")
	uplinkPodIP  = envOr("ZONE_UPLINK_POD_IP", "10.201.0.254")
	uplinkMask   = envOr("ZONE_UPLINK_MASK", "16")
	uplinkNet    = envOr("ZONE_UPLINK_NET", "10.201")
	dnsUpstream  = envOr("ZONE_DNS_UPSTREAM", "172.18.0.10")

	uidBase     = envInt("ZONE_UID_BASE", 20000)
	uidMapBase  = envInt("ZONE_UIDMAP_BASE", 20001)
	uidMapCount = envInt("ZONE_UIDMAP_COUNT", maxZones)
	homeRoot    = envOr("ZONE_HOME_ROOT", "/home")
	zonesRoot   = envOr("ZONE_ROOT", "/root/zones")
	runDir      = filepath.Join(zonesRoot, "run")
	sockPath    = envOr("ZONE_SOCK", filepath.Join(zonesRoot, "run", "zone.sock"))
	podHTTPAddr = envOr("ZONE_HTTP_ADDR", ":80")
	resolvPath  = envOr("ZONE_RESOLV", "/etc/resolv.conf")
	nameRe      = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]*$`)
	zoneEnvPath = "/nix/var/nix/profiles/zones/bin:/nix/var/nix/profiles/default/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
)

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func envInt(k string, d int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return d
}

func logf(format string, a ...any) {
	fmt.Printf("[zone-daemon] "+format+"\n", a...)
}

func zoneUID(n int) int        { return n }
func zoneDir(n int) string     { return filepath.Join(homeRoot, fmt.Sprintf("zone%03d", n)) }
func zoneSvcDir(n int) string  { return filepath.Join(zoneDir(n), "service") }
func zoneLogsDir(n int) string { return filepath.Join(zoneDir(n), "logs") }
func zoneIP(n int) string      { return fmt.Sprintf("%s.%d.2", zoneSubnet, n) }

const defaultNoProxy = "localhost,127.0.0.1,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,.svc,.svc.cluster.local"

func zoneEnv(n int) []string {
	zone := zoneDir(n)
	env := []string{
		"HOME=" + zone,
		"PATH=" + zoneEnvPath,
		"TERM=" + getenvDefault("TERM", "xterm-256color"),
		"NIX_REMOTE=daemon",
		"TMPDIR=" + filepath.Join(zone, "tmp"),
	}
	if p := proxyURL(); p != "" {
		env = append(env, "http_proxy="+p, "https_proxy="+p, "no_proxy="+getenvDefault("ZONE_NO_PROXY", defaultNoProxy))
	}
	return env
}

func getenvDefault(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

// Daemon is the holder-side state.
type Daemon struct {
	exe      string
	count    int
	br       *netlink.Bridge
	mu       sync.Mutex
	netns    map[int]*os.File
	children map[int]*exec.Cmd
	dns      *dnsServer
	gwHTTP   *http.Server
}

func newDaemon(count int) *Daemon {
	exe, _ := os.Executable()
	return &Daemon{
		exe:      exe,
		count:    count,
		netns:    map[int]*os.File{},
		children: map[int]*exec.Cmd{},
	}
}

// ---------- holder network setup ----------

func (d *Daemon) setupBridge() error {
	if l, err := netlink.LinkByName(bridgeName); err == nil {
		b, ok := l.(*netlink.Bridge)
		if !ok {
			return fmt.Errorf("%s exists but is not a bridge", bridgeName)
		}
		d.br = b
		return nil
	}
	br := &netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Name: bridgeName}}
	if err := netlink.LinkAdd(br); err != nil {
		return fmt.Errorf("add bridge: %w", err)
	}
	addr, err := netlink.ParseAddr(bridgeIP + "/" + bridgeMask)
	if err != nil {
		return err
	}
	if err := netlink.AddrAdd(br, addr); err != nil && !isExist(err) {
		return fmt.Errorf("bridge addr: %w", err)
	}
	if err := netlink.LinkSetUp(br); err != nil {
		return fmt.Errorf("bridge up: %w", err)
	}
	d.br = br
	logf("created bridge %s %s/%s", bridgeName, bridgeIP, bridgeMask)
	return nil
}

func isExist(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "file exists") || strings.Contains(err.Error(), "already exists"))
}

func (d *Daemon) setupUplink() error {
	l, err := netlink.LinkByName(uplinkHolder)
	if err != nil {
		return fmt.Errorf("uplink %s not found: %w", uplinkHolder, err)
	}
	addr, _ := netlink.ParseAddr(uplinkIP + "/" + uplinkMask)
	has := false
	addrs, _ := netlink.AddrList(l, netlink.FAMILY_V4)
	for _, a := range addrs {
		if a.IP.Equal(addr.IP) {
			has = true
		}
	}
	if !has {
		if err := netlink.AddrAdd(l, addr); err != nil && !isExist(err) {
			return fmt.Errorf("uplink addr: %w", err)
		}
	}
	if err := netlink.LinkSetUp(l); err != nil {
		return fmt.Errorf("uplink up: %w", err)
	}
	defaultDst := &net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)}
	rt := &netlink.Route{
		LinkIndex: l.Attrs().Index,
		Dst:       defaultDst,
		Gw:        net.ParseIP(uplinkPodIP),
	}
	if err := netlink.RouteReplace(rt); err != nil {
		return fmt.Errorf("uplink default route: %w", err)
	}
	if err := nftEnsureSNAT(zoneTableName(), uplinkHolder, []*net.IPNet{mustCIDR(zoneSubnet + ".0.0/16"), mustCIDR(uplinkNet + ".0.0/16")}); err != nil {
		return fmt.Errorf("uplink nftables: %w", err)
	}
	logf("uplink configured: %s %s -> default via %s", uplinkHolder, uplinkIP, uplinkPodIP)
	return nil
}

// ---------- zone netns ----------

func (d *Daemon) ensureZoneNetns(n int) (*os.File, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if f, ok := d.netns[n]; ok {
		return f, nil
	}
	f, err := createNetns()
	if err != nil {
		return nil, err
	}
	d.netns[n] = f
	return f, nil
}

func (d *Daemon) setupZoneVeth(n int, f *os.File) error {
	vName, eName := fmt.Sprintf("v%d", n), fmt.Sprintf("e%d", n)
	// Clean any stale veth from a previous attempt.
	if old, err := netlink.LinkByName(vName); err == nil {
		_ = netlink.LinkDel(old)
	}
	la := netlink.NewLinkAttrs()
	la.Name = vName
	veth := &netlink.Veth{LinkAttrs: la, PeerName: eName}
	if err := netlink.LinkAdd(veth); err != nil {
		return fmt.Errorf("add veth %s/%s: %w", vName, eName, err)
	}
	v, err := netlink.LinkByName(vName)
	if err != nil {
		return err
	}
	e, err := netlink.LinkByName(eName)
	if err != nil {
		return err
	}
	if err := netlink.LinkSetMaster(v, d.br); err != nil {
		return fmt.Errorf("set master: %w", err)
	}
	// Enable bridge port isolation so zones can reach the gateway but not each other.
	if err := netlink.LinkSetIsolated(v, true); err != nil {
		logf("WARN: zone %d: set isolated failed: %v", n, err)
	}
	if err := netlink.LinkSetUp(v); err != nil {
		return fmt.Errorf("up %s: %w", vName, err)
	}
	if err := netlink.LinkSetNsFd(e, int(f.Fd())); err != nil {
		return fmt.Errorf("move %s into zone netns: %w", eName, err)
	}
	// Configure inside the zone netns through a handle bound to its fd.
	h, err := handleFor(int(f.Fd()))
	if err != nil {
		return fmt.Errorf("netlink handle for zone %d: %w", n, err)
	}
	defer h.Close()
	el, err := h.LinkByName(eName)
	if err != nil {
		return fmt.Errorf("zone %d: find %s: %w", n, eName, err)
	}
	if err := h.LinkSetUp(el); err != nil {
		return fmt.Errorf("zone %d: up %s: %w", n, eName, err)
	}
	addr, _ := netlink.ParseAddr(zoneIP(n) + "/" + bridgeMask)
	if err := h.AddrAdd(el, addr); err != nil && !isExist(err) {
		return fmt.Errorf("zone %d: addr: %w", n, err)
	}
	def := &netlink.Route{
		LinkIndex: el.Attrs().Index,
		Dst:       &net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)},
		Gw:        net.ParseIP(bridgeIP),
	}
	if err := h.RouteReplace(def); err != nil {
		return fmt.Errorf("zone %d: default route: %w", n, err)
	}
	return nil
}

func (d *Daemon) ensureZoneNet(n int) error {
	if n < 1 || n > maxZones {
		return fmt.Errorf("zone %d out of range 1..%d", n, maxZones)
	}
	d.mu.Lock()
	_, had := d.netns[n]
	d.mu.Unlock()
	f, err := d.ensureZoneNetns(n)
	if err != nil {
		return err
	}
	// Existing zone with a live veth: keep it (do not recreate the veth, which
	// would drop the zone's connectivity).
	if had {
		if _, err := netlink.LinkByName(fmt.Sprintf("v%d", n)); err == nil {
			return nil
		}
	}
	return d.setupZoneVeth(n, f)
}

// deleteZone removes a zone at runtime: kills its processes, deletes its veth,
// releases the netns fd (destroying the namespace) and removes its files.
func (d *Daemon) deleteZone(n int, keepFiles bool) error {
	if n < 1 || n > maxZones {
		return fmt.Errorf("zone %d out of range 1..%d", n, maxZones)
	}
	// Kill the zone's processes (all processes with the zone's outer uid, plus
	// the tracked runsvdir child if it is still around).
	killByUID(uidMapBase + n - 1)
	d.mu.Lock()
	if cmd, ok := d.children[n]; ok {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		delete(d.children, n)
	}
	f, had := d.netns[n]
	delete(d.netns, n)
	d.mu.Unlock()
	if had && f != nil {
		_ = f.Close()
	}
	// Delete the veth (peer disappears with the netns).
	if v, err := netlink.LinkByName(fmt.Sprintf("v%d", n)); err == nil {
		_ = netlink.LinkDel(v)
	}
	// Remove the compatibility symlink; optionally the zone directory.
	_ = os.Remove(filepath.Join(zonesRoot, fmt.Sprintf("zone-%03d", n)))
	if !keepFiles {
		_ = os.RemoveAll(zoneDir(n))
	}
	logf("zone %d deleted (keepFiles=%v)", n, keepFiles)
	return nil
}

// ---------- zone filesystem ----------

func createZoneDir(n int) error {
	d := zoneDir(n)
	uid := zoneUID(n)
	if err := os.MkdirAll(d, 0o755); err != nil {
		return err
	}
	_ = os.Chmod(d, 0o755)
	if err := os.Chown(d, uid, uid); err != nil {
		return err
	}
	for sub, mode := range map[string]os.FileMode{"tmp": 0o700, "service": 0o755, "logs": 0o755} {
		p := filepath.Join(d, sub)
		if err := os.MkdirAll(p, mode); err != nil {
			return err
		}
		_ = os.Chmod(p, mode)
		if err := os.Chown(p, uid, uid); err != nil {
			return err
		}
	}
	profile := filepath.Join(d, ".profile")
	if _, err := os.Stat(profile); os.IsNotExist(err) {
		if err := os.WriteFile(profile, []byte("[ -f \"$HOME/.bashrc\" ] && . \"$HOME/.bashrc\"\n"), 0o644); err != nil {
			return err
		}
		_ = os.Chown(profile, uid, uid)
	}
	bashrc := filepath.Join(d, ".bashrc")
	if _, err := os.Stat(bashrc); os.IsNotExist(err) {
		content := "export PATH=\"$HOME/.nix-profile/bin:$HOME/bin:" + zoneEnvPath + "\"\n"
		if p := proxyURL(); p != "" {
			content += "export http_proxy=\"" + p + "\"\n" +
				"export https_proxy=\"" + p + "\"\n" +
				"export no_proxy=\"" + getenvDefault("ZONE_NO_PROXY", defaultNoProxy) + "\"\n"
		}
		content += "export NIX_REMOTE=daemon\n" +
			"export TMPDIR=\"$HOME/tmp\"\n"
		if err := os.WriteFile(bashrc, []byte(content), 0o644); err != nil {
			return err
		}
		_ = os.Chown(bashrc, uid, uid)
	}
	ensureZoneLinks(n)
	return nil
}

func ensureZoneLinks(n int) {
	home := zoneDir(n)
	compat := filepath.Join(zonesRoot, fmt.Sprintf("zone-%03d", n))
	_ = os.MkdirAll("/home", 0o755)
	if fi, err := os.Lstat(home); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		_ = os.Remove(home)
	}
	if fi, err := os.Lstat(compat); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			if tgt, _ := os.Readlink(compat); tgt != home {
				_ = os.Remove(compat)
				_ = os.Symlink(home, compat)
			}
			return
		}
		// Old real directory at /root/zones/zone-NNN: migrate its contents.
		_ = os.MkdirAll(home, 0o755)
		entries, _ := os.ReadDir(compat)
		for _, e := range entries {
			src := filepath.Join(compat, e.Name())
			dst := filepath.Join(home, e.Name())
			if _, err := os.Lstat(dst); err == nil {
				continue
			}
			_ = os.Rename(src, dst)
		}
		if rest, _ := os.ReadDir(compat); len(rest) == 0 {
			_ = os.Remove(compat)
			_ = os.Symlink(home, compat)
		}
		return
	}
	if _, err := os.Lstat(compat); os.IsNotExist(err) {
		_ = os.Symlink(home, compat)
	}
}

// ---------- spawn zone process through ourselves ----------

func (d *Daemon) zoneCmd(n int, cwd string, argv []string) (*exec.Cmd, error) {
	if err := d.ensureZoneNet(n); err != nil {
		return nil, err
	}
	f, err := d.ensureZoneNetns(n)
	if err != nil {
		return nil, err
	}
	args := []string{"__zone-exec", "--zone", zoneDir(n), "--cwd", cwd,
		"--uid", strconv.Itoa(zoneUID(n)), "--gid", strconv.Itoa(zoneUID(n)),
		"--netfd", "3", "--"}
	args = append(args, argv...)
	cmd := exec.Command(d.exe, args...)
	cmd.Env = zoneEnv(n)
	cmd.ExtraFiles = []*os.File{f} // becomes fd 3 in the child
	return cmd, nil
}

type execResult struct {
	RC     int    `json:"rc"`
	Stdout string `json:"stdout"`
	Stderr string `json:"stderr"`
}

func (d *Daemon) execInZone(n int, cwd string, argv []string, timeout time.Duration, stdout, stderr io.Writer) (int, error) {
	if cwd == "" {
		cwd = zoneDir(n)
	}
	ctx := context.Background()
	var cancel context.CancelFunc
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	cmd, err := d.zoneCmd(n, cwd, argv)
	if err != nil {
		return 1, err
	}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return 1, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				return ee.ExitCode(), nil
			}
			return 1, err
		}
		return 0, nil
	case <-ctx.Done():
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
		return 124, nil
	}
}

// procUID returns the real uid of pid (outer uid as seen from the holder).
func procUID(pid int) int {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "status"))
	if err != nil {
		return -1
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "Uid:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				u, _ := strconv.Atoi(fields[1])
				return u
			}
		}
	}
	return -1
}

func killByUID(uid int) {
	self := os.Getpid()
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self || pid == 1 {
			continue
		}
		if procUID(pid) == uid {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

// killZoneProcesses kills every process whose outer uid is in the zone range.
// Zone processes always run as uid 20001..20NNN (inside the holder userns they
// appear as 1..N).
func killZoneProcesses(max int) {
	if max <= 0 {
		max = uidMapCount
	}
	self := os.Getpid()
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self || pid == 1 {
			continue
		}
		uid := procUID(pid)
		if uid >= uidMapBase && uid < uidMapBase+max {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

// ---------- per-zone services ----------

func listZoneServices(n int) []string {
	sd := zoneSvcDir(n)
	entries, err := os.ReadDir(sd)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if !nameRe.MatchString(name) || !e.IsDir() {
			continue
		}
		if fi, err := os.Stat(filepath.Join(sd, name, "run")); err == nil && !fi.IsDir() {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func (d *Daemon) ensureZoneServices(n int) {
	names := listZoneServices(n)
	if len(names) == 0 {
		return
	}
	d.mu.Lock()
	if _, ok := d.children[n]; ok {
		d.mu.Unlock()
		return
	}
	d.mu.Unlock()

	cmd, err := d.zoneCmd(n, zoneDir(n), []string{"runsvdir", "-P", zoneSvcDir(n)})
	if err != nil {
		logf("WARN: zone %d: runsvdir cmd: %v", n, err)
		return
	}
	logPath := filepath.Join(zoneLogsDir(n), "runsvdir.log")
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err == nil {
		cmd.Stdout = lf
		cmd.Stderr = lf
		defer lf.Close()
	}
	if err := cmd.Start(); err != nil {
		logf("WARN: zone %d: runsvdir start: %v", n, err)
		return
	}
	d.mu.Lock()
	d.children[n] = cmd
	d.mu.Unlock()
	logf("zone %d: runsvdir started pid=%d services=%v", n, cmd.Process.Pid, names)
	go func() {
		_ = cmd.Wait()
		d.mu.Lock()
		if d.children[n] == cmd {
			delete(d.children, n)
		}
		d.mu.Unlock()
	}()
}

// ---------- zone setup ----------

func (d *Daemon) addZone(n int) error {
	if err := d.ensureZoneNet(n); err != nil {
		return err
	}
	if err := createZoneDir(n); err != nil {
		return err
	}
	if os.Getenv("ZONE_NO_SVC") == "" {
		d.ensureZoneServices(n)
	}
	return nil
}

func (d *Daemon) startAll(count int) error {
	if err := d.setupBridge(); err != nil {
		return err
	}
	if err := d.setupUplink(); err != nil {
		return err
	}
	for i := 1; i <= count; i++ {
		if err := d.addZone(i); err != nil {
			logf("WARN: setup zone %d failed: %v", i, err)
		}
	}
	// Second pass for any zone that failed on the first attempt.
	for i := 1; i <= count; i++ {
		d.mu.Lock()
		_, ok := d.netns[i]
		d.mu.Unlock()
		if !ok {
			if err := d.addZone(i); err != nil {
				logf("WARN: retry zone %d failed: %v", i, err)
			}
		}
	}
	return nil
}

// ---------- socket API ----------

type apiRequest struct {
	Op        string   `json:"op"`
	Zone      int      `json:"zone"`
	Count     int      `json:"count"`
	Total     int      `json:"total"`
	Cmd       []string `json:"cmd"`
	Cwd       string   `json:"cwd"`
	Name      string   `json:"name"`
	Action    string   `json:"action"`
	Lines     int      `json:"lines"`
	Rows      int      `json:"rows"`
	Cols      int      `json:"cols"`
	KeepFiles bool     `json:"keep_files"`
}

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
	_ = os.Chmod(sockPath, 0o666)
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
	_, _ = c.Write(b)
}

func (d *Daemon) handleClient(c net.Conn) {
	defer c.Close()
	req, br, err := readInitialJSON(c)
	if err != nil {
		return
	}
	switch req.Op {
	case "ping":
		writeJSON(c, apiResponse{OK: true, PID: os.Getpid()})
	case "status":
		d.mu.Lock()
		nz := len(d.netns)
		d.mu.Unlock()
		writeJSON(c, apiResponse{OK: true, Zones: nz, Keepers: nz})
	case "add":
		n := req.Zone
		if err := d.addZone(n); err != nil {
			writeJSON(c, apiResponse{OK: false, Error: err.Error()})
			return
		}
		writeJSON(c, apiResponse{OK: true})
	case "del":
		n := req.Zone
		if err := d.deleteZone(n, req.KeepFiles); err != nil {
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
		d.count = count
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
	case "svc_list":
		writeJSON(c, d.svcList(req.Zone))
	case "svc_add":
		writeJSON(c, d.svcAdd(req.Zone, req.Name, req.Cmd))
	case "svc_del":
		writeJSON(c, d.svcDel(req.Zone, req.Name))
	case "svc_ctl":
		writeJSON(c, d.svcCtl(req.Zone, req.Name, req.Action))
	case "svc_logs":
		writeJSON(c, d.svcLogs(req.Zone, req.Name, req.Lines))
	default:
		writeJSON(c, apiResponse{OK: false, Error: "unknown op"})
	}
}

func (d *Daemon) apiExec(c net.Conn, req *apiRequest) {
	n := req.Zone
	if err := createZoneDir(n); err != nil {
		writeJSON(c, apiResponse{OK: false, Error: err.Error()})
		return
	}
	cwd := req.Cwd
	if cwd == "" {
		cwd = zoneDir(n)
	}
	var out, errb strings.Builder
	rc, err := d.execInZone(n, cwd, req.Cmd, 0, &out, &errb)
	if err != nil {
		writeJSON(c, apiResponse{OK: false, Error: err.Error()})
		return
	}
	writeJSON(c, apiResponse{OK: true, RC: rc, Stdout: out.String(), Stderr: errb.String()})
}

func (d *Daemon) apiEnter(c net.Conn, br *bufio.Reader, req *apiRequest) {
	n := req.Zone
	if err := d.addZone(n); err != nil {
		writeJSON(c, apiResponse{OK: false, Error: err.Error()})
		return
	}
	cmd, err := d.zoneCmd(n, zoneDir(n), []string{"bash", "-l"})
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
		logf("enter zone %d: pty start: %v", n, err)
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

// ---------- service operations ----------

func shellQuote(args []string) string {
	parts := make([]string, len(args))
	for i, a := range args {
		parts[i] = "'" + strings.ReplaceAll(a, "'", "'\"'\"'") + "'"
	}
	return strings.Join(parts, " ")
}

func (d *Daemon) svcList(n int) apiResponse {
	names := listZoneServices(n)
	if len(names) == 0 {
		return apiResponse{OK: true, Services: []map[string]any{}}
	}
	sd := zoneSvcDir(n)
	argv := append([]string{"sv", "status"}, func() []string {
		var p []string
		for _, x := range names {
			p = append(p, filepath.Join(sd, x))
		}
		return p
	}()...)
	var out, errb strings.Builder
	_, _ = d.execInZone(n, "", argv, 15*time.Second, &out, &errb)
	statusLines := []string{}
	for _, l := range strings.Split(out.String(), "\n") {
		if strings.TrimSpace(l) != "" {
			statusLines = append(statusLines, l)
		}
	}
	var res []map[string]any
	for _, name := range names {
		path := filepath.Join(sd, name)
		line := ""
		for _, l := range statusLines {
			if strings.Contains(l, path) {
				line = l
				break
			}
		}
		_, downErr := os.Stat(filepath.Join(path, "down"))
		res = append(res, map[string]any{"name": name, "down": downErr == nil, "status": line})
	}
	return apiResponse{OK: true, Services: res}
}

func (d *Daemon) svcAdd(n int, name string, cmd []string) apiResponse {
	if !nameRe.MatchString(name) {
		return apiResponse{OK: false, Error: "invalid service name"}
	}
	if len(cmd) == 0 {
		return apiResponse{OK: false, Error: "empty command"}
	}
	if err := createZoneDir(n); err != nil {
		return apiResponse{OK: false, Error: err.Error()}
	}
	uid := zoneUID(n)
	dir := filepath.Join(zoneSvcDir(n), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return apiResponse{OK: false, Error: err.Error()}
	}
	_ = os.Chmod(dir, 0o755)
	_ = os.Chown(dir, uid, uid)
	content := "#!/bin/sh\ncd \"$HOME\"\nexec " + shellQuote(cmd) + " >> $HOME/logs/" + name + ".log 2>&1\n"
	runPath := filepath.Join(dir, "run")
	if err := os.WriteFile(runPath, []byte(content), 0o755); err != nil {
		return apiResponse{OK: false, Error: err.Error()}
	}
	_ = os.Chmod(runPath, 0o755)
	_ = os.Chown(runPath, uid, uid)
	d.ensureZoneServices(n)
	runsvdir := 0
	d.mu.Lock()
	if c, ok := d.children[n]; ok && c.Process != nil {
		runsvdir = c.Process.Pid
	}
	d.mu.Unlock()
	return apiResponse{OK: true, Service: name, Runsvdir: runsvdir, Path: dir}
}

func (d *Daemon) svcDel(n int, name string) apiResponse {
	if !nameRe.MatchString(name) {
		return apiResponse{OK: false, Error: "invalid service name"}
	}
	dir := filepath.Join(zoneSvcDir(n), name)
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return apiResponse{OK: false, Error: "not found"}
	}
	_, _ = d.execInZone(n, "", []string{"sv", "-w", "3", "down", dir}, 10*time.Second, io.Discard, io.Discard)
	if err := os.RemoveAll(dir); err != nil {
		return apiResponse{OK: false, Error: err.Error()}
	}
	return apiResponse{OK: true}
}

func (d *Daemon) svcCtl(n int, name, action string) apiResponse {
	if !nameRe.MatchString(name) {
		return apiResponse{OK: false, Error: "invalid service name"}
	}
	dir := filepath.Join(zoneSvcDir(n), name)
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return apiResponse{OK: false, Error: "not found"}
	}
	down := filepath.Join(dir, "down")
	switch action {
	case "enable", "disable":
		if action == "disable" {
			_ = os.WriteFile(down, nil, 0o644)
			_ = os.Chown(down, zoneUID(n), zoneUID(n))
			_, _ = d.execInZone(n, "", []string{"sv", "-w", "3", "down", dir}, 10*time.Second, io.Discard, io.Discard)
		} else {
			_ = os.Remove(down)
			_, _ = d.execInZone(n, "", []string{"sv", "up", dir}, 10*time.Second, io.Discard, io.Discard)
		}
		return apiResponse{OK: true, Action: action}
	case "start", "stop", "restart", "status", "up", "down", "once", "term", "hup":
		var out, errb strings.Builder
		rc, _ := d.execInZone(n, "", []string{"sv", "-w", "5", action, dir}, 15*time.Second, &out, &errb)
		return apiResponse{OK: rc == 0, RC: rc, Stdout: out.String(), Stderr: errb.String()}
	default:
		return apiResponse{OK: false, Error: "unsupported action"}
	}
}

func (d *Daemon) svcLogs(n int, name string, lines int) apiResponse {
	if !nameRe.MatchString(name) {
		return apiResponse{OK: false, Error: "invalid service name"}
	}
	p := filepath.Join(zoneLogsDir(n), name+".log")
	data, err := os.ReadFile(p)
	if err != nil {
		return apiResponse{OK: false, Error: "no log file " + p}
	}
	all := strings.Split(string(data), "\n")
	if lines <= 0 {
		lines = 100
	}
	if len(all) > 0 && all[len(all)-1] == "" {
		all = all[:len(all)-1]
	}
	if len(all) > lines {
		all = all[len(all)-lines:]
	}
	return apiResponse{OK: true, Lines: all}
}

// ---------- holder entry ----------

func holderMain(count int) int {
	// Bring up loopback of the holder netns (the holder only uses it for its
	// own gateway/local connections; zones have their own loopback).
	if lo, err := netlink.LinkByName("lo"); err == nil {
		_ = netlink.LinkSetUp(lo)
	}
	d := newDaemon(count)
	// Wait for the uplink device to be moved into this netns by the parent.
	var uplinkReady bool
	for i := 0; i < 300; i++ {
		if _, err := netlink.LinkByName(uplinkHolder); err == nil {
			uplinkReady = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !uplinkReady {
		logf("ERROR: uplink %s did not appear", uplinkHolder)
		return 1
	}
	if err := d.startAll(count); err != nil {
		logf("ERROR: startAll: %v", err)
		return 1
	}
	// DNS server on the gateway IP.
	dnsAddr := os.Getenv("ZONE_DNS_ADDR")
	if dnsAddr == "" {
		dnsAddr = bridgeIP + ":53"
	}
	d.dns = newDNSServer(dnsAddr, getenvDefault("ZONE_DNS_UPSTREAM", dnsUpstream), bridgeIP)
	if err := d.dns.start(); err != nil {
		logf("ERROR: dns: %v", err)
		return 1
	}
	// Gateway HTTP server (zone -> gateway -> zone service).
	gwAddr := os.Getenv("ZONE_GW_HTTP")
	if gwAddr == "" {
		gwAddr = bridgeIP + ":80"
	}
	d.gwHTTP = &http.Server{Addr: gwAddr, Handler: gatewayProxy()}
	go func() {
		if err := d.gwHTTP.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logf("ERROR: gateway http: %v", err)
		}
	}()
	logf("started %d zones, dns at %s, gateway http at %s", count, dnsAddr, gwAddr)

	// Resolve netlink default handle etc. Start the control socket.
	if err := d.serveSocket(); err != nil {
		logf("ERROR: socket: %v", err)
		return 1
	}
	return 0
}
