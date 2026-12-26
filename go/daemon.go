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
	"golang.org/x/sys/unix"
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

const defaultNoProxy = "localhost,127.0.0.1,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,.svc,.svc.cluster.local"

func getenvDefault(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

// ---------- zone registry ----------

// Zone is a named zone. Its numeric ID (1..maxZones) determines the uid inside
// the holder userns and the IP address on the zone bridge: uid = ID, IP =
// <zoneSubnet>.<ID>.2. The name is the identity; there are no numeric aliases.
type Zone struct {
	Name      string  `json:"name"`
	ID        int     `json:"id"`
	MemoryMax int64   `json:"memory_max,omitempty"` // bytes; 0 = unlimited
	CPUMax    float64 `json:"cpu_max,omitempty"`    // cores; 0 = unlimited
	PidsMax   int64   `json:"pids_max,omitempty"`   // processes+threads of zone uid; 0 = unlimited
}

func (z *Zone) UID() int { return z.ID }
func (z *Zone) Dir() string {
	return filepath.Join(homeRoot, z.Name)
}
func (z *Zone) SvcDir() string  { return filepath.Join(z.Dir(), "service") }
func (z *Zone) LogsDir() string { return filepath.Join(z.Dir(), "logs") }
func (z *Zone) IP() string      { return fmt.Sprintf("%s.%d.2", zoneSubnet, z.ID) }

type zoneRegistry struct {
	mu        sync.RWMutex
	byName    map[string]*Zone
	usedIDs   map[int]bool
	nextID    int
	statePath string
}

type registryFile struct {
	NextID int    `json:"next_id"`
	Zones  []Zone `json:"zones"`
}

func newRegistry() *zoneRegistry {
	return &zoneRegistry{
		byName:    map[string]*Zone{},
		usedIDs:   map[int]bool{},
		nextID:    1,
		statePath: filepath.Join(runDir, "zones.json"),
	}
}

func (r *zoneRegistry) Get(name string) *Zone {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.byName[strings.ToLower(name)]
}

func (r *zoneRegistry) Exists(name string) bool {
	return r.Get(name) != nil
}

func (r *zoneRegistry) List() []*Zone {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*Zone, 0, len(r.byName))
	for _, z := range r.byName {
		out = append(out, z)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (r *zoneRegistry) Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.byName)
}

func (r *zoneRegistry) allocIDLocked() (int, error) {
	for i := 1; i <= maxZones; i++ {
		if !r.usedIDs[i] {
			return i, nil
		}
	}
	return 0, fmt.Errorf("zone limit reached (%d)", maxZones)
}

// Register adds a zone name. If the name already exists it is returned as-is.
func (r *zoneRegistry) Register(name string) (*Zone, error) {
	name = strings.ToLower(name)
	if !validZoneName(name) {
		return nil, fmt.Errorf("invalid zone name %q (allowed: lowercase letters, digits, '-'; max 63 chars; no '--')", name)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if z, ok := r.byName[name]; ok {
		return z, nil
	}
	id, err := r.allocIDLocked()
	if err != nil {
		return nil, err
	}
	z := &Zone{Name: name, ID: id, MemoryMax: defaultMemoryMax(), CPUMax: defaultCPUMax(), PidsMax: defaultPidsMax()}
	r.byName[name] = z
	r.usedIDs[id] = true
	if id >= r.nextID {
		r.nextID = id + 1
	}
	r.saveLocked()
	return z, nil
}

// SetLimits updates the cgroup limits for an existing zone.
func (r *zoneRegistry) SetLimits(name string, mem int64, cpu float64, pids int64) error {
	name = strings.ToLower(name)
	r.mu.Lock()
	defer r.mu.Unlock()
	z, ok := r.byName[name]
	if !ok {
		return fmt.Errorf("zone %q not found", name)
	}
	z.MemoryMax = mem
	z.CPUMax = cpu
	z.PidsMax = pids
	r.saveLocked()
	return nil
}

// registerWithID registers a zone with a fixed ID (used to adopt legacy
// zoneNNN directories whose uid/IP depend on the number).
func (r *zoneRegistry) registerWithID(name string, id int) *Zone {
	name = strings.ToLower(name)
	r.mu.Lock()
	defer r.mu.Unlock()
	if z, ok := r.byName[name]; ok {
		return z
	}
	if id < 1 || id > maxZones || r.usedIDs[id] {
		return nil
	}
	z := &Zone{Name: name, ID: id, MemoryMax: defaultMemoryMax(), CPUMax: defaultCPUMax(), PidsMax: defaultPidsMax()}
	r.byName[name] = z
	r.usedIDs[id] = true
	r.nextID = id + 1
	return z
}

func (r *zoneRegistry) Remove(name string) bool {
	name = strings.ToLower(name)
	r.mu.Lock()
	defer r.mu.Unlock()
	z, ok := r.byName[name]
	if !ok {
		return false
	}
	delete(r.byName, name)
	delete(r.usedIDs, z.ID)
	r.saveLocked()
	return true
}

func (r *zoneRegistry) saveLocked() {
	_ = os.MkdirAll(filepath.Dir(r.statePath), 0o755)
	f := registryFile{NextID: r.nextID}
	for _, z := range r.byName {
		f.Zones = append(f.Zones, *z)
	}
	sort.Slice(f.Zones, func(i, j int) bool { return f.Zones[i].ID < f.Zones[j].ID })
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(r.statePath, b, 0o644)
}

// load restores the registry from zones.json and adopts legacy zoneNNN
// directories found in homeRoot.
func (r *zoneRegistry) load() {
	if b, err := os.ReadFile(r.statePath); err == nil {
		var f registryFile
		if json.Unmarshal(b, &f) == nil {
			for _, z := range f.Zones {
				if z.ID >= 1 && z.ID <= maxZones && validZoneName(z.Name) && !r.usedIDs[z.ID] {
					zz := z
					r.byName[zz.Name] = &zz
					r.usedIDs[zz.ID] = true
					if zz.ID >= r.nextID {
						r.nextID = zz.ID + 1
					}
				}
			}
		}
	}
	// Adopt legacy /home/zoneNNN dirs (name zone001..zoneNNN, id = number).
	entries, _ := os.ReadDir(homeRoot)
	legacyRe := regexp.MustCompile(`^zone(\d{1,3})$`)
	var legacy []int
	for _, e := range entries {
		m := legacyRe.FindStringSubmatch(e.Name())
		if m == nil || !e.IsDir() {
			continue
		}
		n, _ := strconv.Atoi(m[1])
		if n >= 1 && n <= maxZones && !r.usedIDs[n] && !r.Exists(e.Name()) {
			legacy = append(legacy, n)
		}
	}
	sort.Ints(legacy)
	for _, n := range legacy {
		name := fmt.Sprintf("zone%03d", n)
		if r.registerWithID(name, n) != nil {
			logf("adopted legacy zone %s (id=%d)", name, n)
		}
	}
	// Zones stored without limits (0) inherit the deployment defaults.
	dm, dc, dp := defaultMemoryMax(), defaultCPUMax(), defaultPidsMax()
	for _, z := range r.byName {
		if z.MemoryMax == 0 {
			z.MemoryMax = dm
		}
		if z.CPUMax == 0 {
			z.CPUMax = dc
		}
		if z.PidsMax == 0 {
			z.PidsMax = dp
		}
	}
	r.saveLocked()
}

// ---------- daemon ----------

// cgEnabled is true when the holder could reach the supervisor's cgroup service
// and cgroup v2 limits are active.
var cgEnabled bool

// Daemon is the holder-side state.
type Daemon struct {
	exe      string
	br       *netlink.Bridge
	mu       sync.Mutex
	netns    map[string]*os.File
	children map[string]*exec.Cmd
	zones    *zoneRegistry
	dns      *dnsServer
	gwHTTP   *http.Server
}

func newDaemon() *Daemon {
	exe, _ := os.Executable()
	d := &Daemon{
		exe:      exe,
		netns:    map[string]*os.File{},
		children: map[string]*exec.Cmd{},
		zones:    newRegistry(),
	}
	d.zones.load()
	return d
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

func (d *Daemon) ensureZoneNetns(z *Zone) (*os.File, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if f, ok := d.netns[z.Name]; ok {
		return f, nil
	}
	f, err := createNetns()
	if err != nil {
		return nil, err
	}
	d.netns[z.Name] = f
	return f, nil
}

func (d *Daemon) setupZoneVeth(z *Zone, f *os.File) error {
	vName, eName := fmt.Sprintf("v%d", z.ID), fmt.Sprintf("e%d", z.ID)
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
	if err := netlink.LinkSetIsolated(v, true); err != nil {
		logf("WARN: zone %s: set isolated failed: %v", z.Name, err)
	}
	if err := netlink.LinkSetUp(v); err != nil {
		return fmt.Errorf("up %s: %w", vName, err)
	}
	if err := netlink.LinkSetNsFd(e, int(f.Fd())); err != nil {
		return fmt.Errorf("move %s into zone netns: %w", eName, err)
	}
	h, err := handleFor(int(f.Fd()))
	if err != nil {
		return fmt.Errorf("netlink handle for zone %s: %w", z.Name, err)
	}
	defer h.Close()
	el, err := h.LinkByName(eName)
	if err != nil {
		return fmt.Errorf("zone %s: find %s: %w", z.Name, eName, err)
	}
	if err := h.LinkSetUp(el); err != nil {
		return fmt.Errorf("zone %s: up %s: %w", z.Name, eName, err)
	}
	addr, _ := netlink.ParseAddr(z.IP() + "/" + bridgeMask)
	if err := h.AddrAdd(el, addr); err != nil && !isExist(err) {
		return fmt.Errorf("zone %s: addr: %w", z.Name, err)
	}
	def := &netlink.Route{
		LinkIndex: el.Attrs().Index,
		Dst:       &net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)},
		Gw:        net.ParseIP(bridgeIP),
	}
	if err := h.RouteReplace(def); err != nil {
		return fmt.Errorf("zone %s: default route: %w", z.Name, err)
	}
	return nil
}

func (d *Daemon) ensureZoneNet(z *Zone) error {
	d.mu.Lock()
	_, had := d.netns[z.Name]
	d.mu.Unlock()
	f, err := d.ensureZoneNetns(z)
	if err != nil {
		return err
	}
	if had {
		if _, err := netlink.LinkByName(fmt.Sprintf("v%d", z.ID)); err == nil {
			return nil
		}
	}
	return d.setupZoneVeth(z, f)
}

// deleteZone removes a zone at runtime: kills its processes, deletes its veth,
// releases the netns fd (destroying the namespace), removes its files unless
// keepFiles is set, and unregisters the name.
func (d *Daemon) deleteZone(name string, keepFiles bool) error {
	name = strings.ToLower(name)
	z := d.zones.Get(name)
	if z == nil {
		return fmt.Errorf("zone %q not found", name)
	}
	if cgEnabled {
		cgRemove(z.Name)
	}
	killByUID(uidMapBase + z.UID() - 1)
	d.mu.Lock()
	if cmd, ok := d.children[name]; ok {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		delete(d.children, name)
	}
	f, had := d.netns[name]
	delete(d.netns, name)
	d.mu.Unlock()
	if had && f != nil {
		_ = f.Close()
	}
	if v, err := netlink.LinkByName(fmt.Sprintf("v%d", z.ID)); err == nil {
		_ = netlink.LinkDel(v)
	}
	_ = os.Remove(filepath.Join(zonesRoot, "zone-"+name))
	if !keepFiles {
		_ = os.RemoveAll(z.Dir())
	}
	d.zones.Remove(name)
	logf("zone %s (id=%d) deleted (keepFiles=%v)", name, z.ID, keepFiles)
	return nil
}

// ---------- zone filesystem ----------

func createZoneDir(z *Zone) error {
	dir := z.Dir()
	uid := z.UID()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	_ = os.Chmod(dir, 0o755)
	if err := os.Chown(dir, uid, uid); err != nil {
		return err
	}
	for sub, mode := range map[string]os.FileMode{"tmp": 0o700, "service": 0o755, "logs": 0o755} {
		p := filepath.Join(dir, sub)
		if err := os.MkdirAll(p, mode); err != nil {
			return err
		}
		_ = os.Chmod(p, mode)
		if err := os.Chown(p, uid, uid); err != nil {
			return err
		}
	}
	profile := filepath.Join(dir, ".profile")
	if _, err := os.Stat(profile); os.IsNotExist(err) {
		if err := os.WriteFile(profile, []byte("[ -f \"$HOME/.bashrc\" ] && . \"$HOME/.bashrc\"\n"), 0o644); err != nil {
			return err
		}
		_ = os.Chown(profile, uid, uid)
	}
	bashrc := filepath.Join(dir, ".bashrc")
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
	return nil
}

// ---------- spawn zone process through ourselves ----------

func zoneEnv(z *Zone) []string {
	dir := z.Dir()
	domain := zoneDomain()
	env := []string{
		"HOME=" + dir,
		"PATH=" + zoneEnvPath,
		"TERM=" + getenvDefault("TERM", "xterm-256color"),
		"NIX_REMOTE=daemon",
		"TMPDIR=" + filepath.Join(dir, "tmp"),
		"ZONE_NAME=" + z.Name,
		"ZONE_DOMAIN=" + domain,
		"ZONE_FQDN=" + z.Name + "." + domain,
		fmt.Sprintf("ZONE_MEMORY_MAX=%d", z.MemoryMax),
		fmt.Sprintf("ZONE_CPU_MAX=%g", z.CPUMax),
		fmt.Sprintf("ZONE_PIDS_MAX=%d", z.PidsMax),
	}
	if p := proxyURL(); p != "" {
		env = append(env, "http_proxy="+p, "https_proxy="+p, "no_proxy="+getenvDefault("ZONE_NO_PROXY", defaultNoProxy))
	}
	return env
}

func (d *Daemon) zoneCmd(z *Zone, cwd string, argv []string) (*exec.Cmd, error) {
	if err := d.ensureZoneNet(z); err != nil {
		return nil, err
	}
	f, err := d.ensureZoneNetns(z)
	if err != nil {
		return nil, err
	}
	args := []string{"__zone-exec", "--zone", z.Dir(), "--cwd", cwd,
		"--uid", strconv.Itoa(z.UID()), "--gid", strconv.Itoa(z.UID()),
		"--netfd", "3"}
	if cgEnabled {
		args = append(args, "--cgroup", z.Name)
	}
	args = append(args, "--")
	args = append(args, argv...)
	cmd := exec.Command(d.exe, args...)
	cmd.Env = zoneEnv(z)
	cmd.ExtraFiles = []*os.File{f}
	return cmd, nil
}

func (d *Daemon) execInZone(z *Zone, cwd string, argv []string, timeout time.Duration, stdout, stderr io.Writer) (int, error) {
	if cwd == "" {
		cwd = z.Dir()
	}
	ctx := context.Background()
	var cancel context.CancelFunc
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	cmd, err := d.zoneCmd(z, cwd, argv)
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
				if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
					return 128 + int(ws.Signal()), nil
				}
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

func listZoneServices(z *Zone) []string {
	sd := z.SvcDir()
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

func (d *Daemon) ensureZoneServices(z *Zone) {
	names := listZoneServices(z)
	if len(names) == 0 {
		return
	}
	d.mu.Lock()
	if _, ok := d.children[z.Name]; ok {
		d.mu.Unlock()
		return
	}
	d.mu.Unlock()

	cmd, err := d.zoneCmd(z, z.Dir(), []string{"runsvdir", "-P", z.SvcDir()})
	if err != nil {
		logf("WARN: zone %s: runsvdir cmd: %v", z.Name, err)
		return
	}
	logPath := filepath.Join(z.LogsDir(), "runsvdir.log")
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err == nil {
		cmd.Stdout = lf
		cmd.Stderr = lf
		defer lf.Close()
	}
	if err := cmd.Start(); err != nil {
		logf("WARN: zone %s: runsvdir start: %v", z.Name, err)
		return
	}
	d.mu.Lock()
	d.children[z.Name] = cmd
	d.mu.Unlock()
	logf("zone %s: runsvdir started pid=%d services=%v", z.Name, cmd.Process.Pid, names)
	go func() {
		_ = cmd.Wait()
		d.mu.Lock()
		if d.children[z.Name] == cmd {
			delete(d.children, z.Name)
		}
		d.mu.Unlock()
	}()
}

// ---------- zone setup ----------

func (d *Daemon) addZone(name string) (*Zone, error) {
	z, err := d.zones.Register(name)
	if err != nil {
		return nil, err
	}
	if err := d.ensureZoneNet(z); err != nil {
		return nil, err
	}
	if err := createZoneDir(z); err != nil {
		return nil, err
	}
	if cgEnabled {
		if err := cgEnsure(z.Name, z.MemoryMax, z.CPUMax, z.PidsMax); err != nil {
			logf("WARN: zone %s: cgroup ensure: %v", z.Name, err)
		}
	}
	if os.Getenv("ZONE_NO_SVC") == "" {
		d.ensureZoneServices(z)
	}
	return z, nil
}

// startAll creates (or re-adopts) the default zones zone001..zoneNNN and starts
// their services. Names already registered are reused.
func (d *Daemon) startAll(count int) error {
	if err := d.setupBridge(); err != nil {
		return err
	}
	if err := d.setupUplink(); err != nil {
		return err
	}
	var names []string
	for i := 1; i <= count; i++ {
		names = append(names, fmt.Sprintf("zone%03d", i))
	}
	for _, name := range names {
		if _, err := d.addZone(name); err != nil {
			logf("WARN: setup zone %s failed: %v", name, err)
		}
	}
	// Second pass for any zone that failed on the first attempt.
	for _, name := range names {
		z := d.zones.Get(name)
		if z == nil {
			continue
		}
		d.mu.Lock()
		_, ok := d.netns[z.Name]
		d.mu.Unlock()
		if !ok {
			if _, err := d.addZone(name); err != nil {
				logf("WARN: retry zone %s failed: %v", name, err)
			}
		}
	}
	return nil
}

// ---------- socket API ----------

type apiRequest struct {
	Op        string   `json:"op"`
	Zone      string   `json:"zone"`
	Count     int      `json:"count"`
	Cmd       []string `json:"cmd"`
	Cwd       string   `json:"cwd"`
	Name      string   `json:"name"`
	Action    string   `json:"action"`
	Lines     int      `json:"lines"`
	Rows      int      `json:"rows"`
	Cols      int      `json:"cols"`
	KeepFiles bool     `json:"keep_files"`
	MemoryMax int64    `json:"memory_max"`
	CPUMax    float64  `json:"cpu_max"`
	PidsMax   int64    `json:"pids_max"`
	HasMem    bool     `json:"has_mem"`
	HasCPU    bool     `json:"has_cpu"`
	HasPids   bool     `json:"has_pids"`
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
	Names    []string         `json:"names,omitempty"`
	ID       int              `json:"id,omitempty"`
	IP       string           `json:"ip,omitempty"`
	Limits   []zoneLimits     `json:"limits,omitempty"`
	Zone     string           `json:"zone,omitempty"`
	LastOOM  *oomRecord       `json:"last_oom,omitempty"`
}

type zoneLimits struct {
	Name      string       `json:"name"`
	ID        int          `json:"id"`
	IP        string       `json:"ip"`
	MemoryMax int64        `json:"memory_max"`
	CPUMax    float64      `json:"cpu_max"`
	PidsMax   int64        `json:"pids_max"`
	LastOOM   *oomRecord   `json:"last_oom,omitempty"`
	Stats     *cgroupStats `json:"stats,omitempty"`
}

func (d *Daemon) zoneStats(z *Zone) *cgroupStats {
	if !cgEnabled {
		return nil
	}
	return cgStats(z.Name)
}

func (d *Daemon) lastOOM(z *Zone) *oomRecord {
	b, err := os.ReadFile(filepath.Join(z.Dir(), "last_oom.json"))
	if err != nil {
		return nil
	}
	var r oomRecord
	if json.Unmarshal(b, &r) != nil {
		return nil
	}
	return &r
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
	// Only root (the operator / zonectl) may talk to the control socket;
	// zone processes run as uid 1..N and must not control other zones.
	_ = os.Chmod(sockPath, 0o600)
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

func (d *Daemon) requireZone(c net.Conn, name string) *Zone {
	z := d.zones.Get(name)
	if z == nil {
		writeJSON(c, apiResponse{OK: false, Error: fmt.Sprintf("zone %q not found (create with: zone-daemon add %s)", name, name)})
		return nil
	}
	return z
}

// peerUID returns the uid of the peer of a Unix socket connection.
func peerUID(c net.Conn) (int, bool) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return -1, false
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return -1, false
	}
	uid := -1
	got := false
	_ = raw.Control(func(fd uintptr) {
		cred, err := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		if err == nil {
			uid = int(cred.Uid)
			got = true
		}
	})
	return uid, got
}

func (d *Daemon) handleClient(c net.Conn) {
	defer c.Close()
	if uid, ok := peerUID(c); ok && uid != 0 {
		// Reject non-root clients (zone processes).
		writeJSON(c, apiResponse{OK: false, Error: "permission denied: control socket is root-only"})
		return
	}
	req, br, err := readInitialJSON(c)
	if err != nil {
		return
	}
	switch req.Op {
	case "ping":
		writeJSON(c, apiResponse{OK: true, PID: os.Getpid()})
	case "status":
		var names []string
		for _, z := range d.zones.List() {
			names = append(names, z.Name+":"+z.IP())
		}
		n := d.zones.Count()
		writeJSON(c, apiResponse{OK: true, Zones: n, Keepers: n, Names: names})
	case "list":
		var names []string
		var lims []zoneLimits
		for _, z := range d.zones.List() {
			names = append(names, fmt.Sprintf("%s\t%d\t%s", z.Name, z.ID, z.IP()))
			lims = append(lims, zoneLimits{Name: z.Name, ID: z.ID, IP: z.IP(),
				MemoryMax: z.MemoryMax, CPUMax: z.CPUMax, PidsMax: z.PidsMax, LastOOM: d.lastOOM(z), Stats: d.zoneStats(z)})
		}
		writeJSON(c, apiResponse{OK: true, Names: names, Limits: lims})
	case "oomlog":
		z := d.requireZone(c, req.Zone)
		if z == nil {
			return
		}
		p := filepath.Join(z.LogsDir(), "oom.log")
		data, _ := os.ReadFile(p)
		var lines []string
		for _, l := range strings.Split(string(data), "\n") {
			if strings.TrimSpace(l) != "" {
				lines = append(lines, l)
			}
		}
		if req.Lines > 0 && len(lines) > req.Lines {
			lines = lines[len(lines)-req.Lines:]
		}
		writeJSON(c, apiResponse{OK: true, Lines: lines, Zone: z.Name, LastOOM: d.lastOOM(z)})
	case "limits":
		if req.Zone == "" {
			var lims []zoneLimits
			for _, z := range d.zones.List() {
				lims = append(lims, zoneLimits{Name: z.Name, ID: z.ID, IP: z.IP(),
					MemoryMax: z.MemoryMax, CPUMax: z.CPUMax, PidsMax: z.PidsMax, LastOOM: d.lastOOM(z), Stats: d.zoneStats(z)})
			}
			writeJSON(c, apiResponse{OK: true, Limits: lims})
			return
		}
		z := d.requireZone(c, req.Zone)
		if z == nil {
			return
		}
		mem, cpu, pids := z.MemoryMax, z.CPUMax, z.PidsMax
		if req.HasMem {
			mem = req.MemoryMax
		}
		if req.HasCPU {
			cpu = req.CPUMax
		}
		if req.HasPids {
			pids = req.PidsMax
		}
		if err := d.zones.SetLimits(z.Name, mem, cpu, pids); err != nil {
			writeJSON(c, apiResponse{OK: false, Error: err.Error()})
			return
		}
		if cgEnabled {
			if err := cgApply(z.Name, mem, cpu, pids); err != nil {
				writeJSON(c, apiResponse{OK: false, Error: "cgroup apply: " + err.Error()})
				return
			}
		}
		writeJSON(c, apiResponse{OK: true, Limits: []zoneLimits{{Name: z.Name, ID: z.ID, IP: z.IP(),
			MemoryMax: z.MemoryMax, CPUMax: z.CPUMax, PidsMax: z.PidsMax, LastOOM: d.lastOOM(z), Stats: d.zoneStats(z)}}})
	case "add":
		z, err := d.addZone(req.Zone)
		if err != nil {
			writeJSON(c, apiResponse{OK: false, Error: err.Error()})
			return
		}
		mem, cpu, pids := z.MemoryMax, z.CPUMax, z.PidsMax
		if req.HasMem {
			mem = req.MemoryMax
		}
		if req.HasCPU {
			cpu = req.CPUMax
		}
		if req.HasPids {
			pids = req.PidsMax
		}
		if req.HasMem || req.HasCPU || req.HasPids {
			_ = d.zones.SetLimits(z.Name, mem, cpu, pids)
			if cgEnabled {
				if err := cgApply(z.Name, mem, cpu, pids); err != nil {
					writeJSON(c, apiResponse{OK: false, Error: "cgroup apply: " + err.Error()})
					return
				}
			}
		}
		writeJSON(c, apiResponse{OK: true, Count: z.ID, IP: z.IP()})
	case "del":
		if err := d.deleteZone(req.Zone, req.KeepFiles); err != nil {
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
		z := d.requireZone(c, req.Zone)
		if z != nil {
			writeJSON(c, d.svcList(z))
		}
	case "svc_add":
		z := d.requireZone(c, req.Zone)
		if z != nil {
			writeJSON(c, d.svcAdd(z, req.Name, req.Cmd))
		}
	case "svc_del":
		z := d.requireZone(c, req.Zone)
		if z != nil {
			writeJSON(c, d.svcDel(z, req.Name))
		}
	case "svc_ctl":
		z := d.requireZone(c, req.Zone)
		if z != nil {
			writeJSON(c, d.svcCtl(z, req.Name, req.Action))
		}
	case "svc_logs":
		z := d.requireZone(c, req.Zone)
		if z != nil {
			writeJSON(c, d.svcLogs(z, req.Name, req.Lines))
		}
	default:
		writeJSON(c, apiResponse{OK: false, Error: "unknown op"})
	}
}

func (d *Daemon) apiExec(c net.Conn, req *apiRequest) {
	z := d.requireZone(c, req.Zone)
	if z == nil {
		return
	}
	cwd := req.Cwd
	if cwd == "" {
		cwd = z.Dir()
	}
	var out, errb strings.Builder
	rc, err := d.execInZone(z, cwd, req.Cmd, 0, &out, &errb)
	if err != nil {
		writeJSON(c, apiResponse{OK: false, Error: err.Error()})
		return
	}
	writeJSON(c, apiResponse{OK: true, RC: rc, Stdout: out.String(), Stderr: errb.String()})
}

func (d *Daemon) apiEnter(c net.Conn, br *bufio.Reader, req *apiRequest) {
	z := d.requireZone(c, req.Zone)
	if z == nil {
		return
	}
	cmd, err := d.zoneCmd(z, z.Dir(), []string{"bash", "-l"})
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
		logf("enter zone %s: pty start: %v", z.Name, err)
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

func (d *Daemon) svcList(z *Zone) apiResponse {
	names := listZoneServices(z)
	if len(names) == 0 {
		return apiResponse{OK: true, Services: []map[string]any{}}
	}
	sd := z.SvcDir()
	argv := append([]string{"sv", "status"}, func() []string {
		var p []string
		for _, x := range names {
			p = append(p, filepath.Join(sd, x))
		}
		return p
	}()...)
	var out, errb strings.Builder
	_, _ = d.execInZone(z, "", argv, 15*time.Second, &out, &errb)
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

func (d *Daemon) svcAdd(z *Zone, name string, cmd []string) apiResponse {
	if !nameRe.MatchString(name) {
		return apiResponse{OK: false, Error: "invalid service name"}
	}
	if len(cmd) == 0 {
		return apiResponse{OK: false, Error: "empty command"}
	}
	if err := createZoneDir(z); err != nil {
		return apiResponse{OK: false, Error: err.Error()}
	}
	uid := z.UID()
	dir := filepath.Join(z.SvcDir(), name)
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
	d.ensureZoneServices(z)
	runsvdir := 0
	d.mu.Lock()
	if c, ok := d.children[z.Name]; ok && c.Process != nil {
		runsvdir = c.Process.Pid
	}
	d.mu.Unlock()
	return apiResponse{OK: true, Service: name, Runsvdir: runsvdir, Path: dir}
}

func (d *Daemon) svcDel(z *Zone, name string) apiResponse {
	if !nameRe.MatchString(name) {
		return apiResponse{OK: false, Error: "invalid service name"}
	}
	dir := filepath.Join(z.SvcDir(), name)
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return apiResponse{OK: false, Error: "not found"}
	}
	_, _ = d.execInZone(z, "", []string{"sv", "-w", "3", "down", dir}, 10*time.Second, io.Discard, io.Discard)
	if err := os.RemoveAll(dir); err != nil {
		return apiResponse{OK: false, Error: err.Error()}
	}
	return apiResponse{OK: true}
}

func (d *Daemon) svcCtl(z *Zone, name, action string) apiResponse {
	if !nameRe.MatchString(name) {
		return apiResponse{OK: false, Error: "invalid service name"}
	}
	dir := filepath.Join(z.SvcDir(), name)
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return apiResponse{OK: false, Error: "not found"}
	}
	down := filepath.Join(dir, "down")
	switch action {
	case "enable", "disable":
		if action == "disable" {
			_ = os.WriteFile(down, nil, 0o644)
			_ = os.Chown(down, z.UID(), z.UID())
			_, _ = d.execInZone(z, "", []string{"sv", "-w", "3", "down", dir}, 10*time.Second, io.Discard, io.Discard)
		} else {
			_ = os.Remove(down)
			_, _ = d.execInZone(z, "", []string{"sv", "up", dir}, 10*time.Second, io.Discard, io.Discard)
		}
		return apiResponse{OK: true, Action: action}
	case "start", "stop", "restart", "status", "up", "down", "once", "term", "hup":
		var out, errb strings.Builder
		rc, _ := d.execInZone(z, "", []string{"sv", "-w", "5", action, dir}, 15*time.Second, &out, &errb)
		return apiResponse{OK: rc == 0, RC: rc, Stdout: out.String(), Stderr: errb.String()}
	default:
		return apiResponse{OK: false, Error: "unsupported action"}
	}
}

func (d *Daemon) svcLogs(z *Zone, name string, lines int) apiResponse {
	if !nameRe.MatchString(name) {
		return apiResponse{OK: false, Error: "invalid service name"}
	}
	p := filepath.Join(z.LogsDir(), name+".log")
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
	if lo, err := netlink.LinkByName("lo"); err == nil {
		_ = netlink.LinkSetUp(lo)
	}
	d := newDaemon()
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
	dnsAddr := os.Getenv("ZONE_DNS_ADDR")
	if dnsAddr == "" {
		dnsAddr = bridgeIP + ":53"
	}
	d.dns = newDNSServer(dnsAddr, getenvDefault("ZONE_DNS_UPSTREAM", dnsUpstream), bridgeIP, d.zones.Exists)
	if err := d.dns.start(); err != nil {
		logf("ERROR: dns: %v", err)
		return 1
	}
	gwAddr := os.Getenv("ZONE_GW_HTTP")
	if gwAddr == "" {
		gwAddr = bridgeIP + ":80"
	}
	d.gwHTTP = &http.Server{Addr: gwAddr, Handler: d.gatewayProxy()}
	go func() {
		if err := d.gwHTTP.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logf("ERROR: gateway http: %v", err)
		}
	}()
	cgEnabled = cgReady()
	if cgEnabled {
		// Ensure the cgroup exists (and limits are applied) for every zone loaded
		// from the registry, including ones whose cgroup dir was lost/recreated.
		okCount := 0
		for _, z := range d.zones.List() {
			if err := cgApply(z.Name, z.MemoryMax, z.CPUMax, z.PidsMax); err != nil {
				logf("WARN: zone %s: cgroup init: %v", z.Name, err)
				continue
			}
			okCount++
		}
		logf("cgroup: %d/%d zones have cgroup limits applied", okCount, d.zones.Count())
		go (&cgroupObserver{d: d}).run()
	}
	logf("started %d zones (domain .%s), dns at %s, gateway http at %s; cgroup limits=%v defaults: mem=%s cpu=%g pids=%d",
		d.zones.Count(), zoneDomain(), dnsAddr, gwAddr, cgEnabled, fmtBytes(defaultMemoryMax()), defaultCPUMax(), defaultPidsMax())

	if err := d.serveSocket(); err != nil {
		logf("ERROR: socket: %v", err)
		return 1
	}
	return 0
}
