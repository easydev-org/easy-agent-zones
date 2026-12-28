package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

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
	Proxy     string  `json:"proxy,omitempty"`      // optional per-zone HTTP(S) proxy URL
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

// SetProxy updates the optional per-zone HTTP proxy URL.
func (r *zoneRegistry) SetProxy(name, proxy string) error {
	name = strings.ToLower(name)
	proxy = strings.TrimSpace(proxy)
	if err := validateProxyURL(proxy); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	z, ok := r.byName[name]
	if !ok {
		return fmt.Errorf("zone %q not found", name)
	}
	z.Proxy = proxy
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

// load restores the registry from zones.json. zones.json is required: without a
// valid registry file the daemon refuses to start (no implicit zone001..zoneNNN
// seeding and no adoption of leftover /home/zoneNNN directories).
func (r *zoneRegistry) load() error {
	b, err := os.ReadFile(r.statePath)
	if err != nil {
		return fmt.Errorf("registry %s is required: %w", r.statePath, err)
	}
	var f registryFile
	if err := json.Unmarshal(b, &f); err != nil {
		return fmt.Errorf("registry %s is invalid: %w", r.statePath, err)
	}
	if f.Zones == nil {
		return fmt.Errorf("registry %s is invalid: missing zones list", r.statePath)
	}
	for _, z := range f.Zones {
		if z.ID < 1 || z.ID > maxZones || !validZoneName(z.Name) {
			return fmt.Errorf("registry %s is invalid: bad zone entry %q (id=%d)", r.statePath, z.Name, z.ID)
		}
		if r.usedIDs[z.ID] || r.byName[z.Name] != nil {
			return fmt.Errorf("registry %s is invalid: duplicate zone %q (id=%d)", r.statePath, z.Name, z.ID)
		}
		zz := z
		r.byName[zz.Name] = &zz
		r.usedIDs[zz.ID] = true
		if zz.ID >= r.nextID {
			r.nextID = zz.ID + 1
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
	return nil
}

// ---------- zone filesystem ----------

// ---------- zone filesystem ----------

func zoneBashrcPathLine() string {
	return "export PATH=\"$HOME/.nix-profile/bin:$HOME/bin:" + zoneEnvPath + "\""
}

func defaultZoneBashrc() string {
	return zoneBashrcPathLine() + "\n" +
		"export NIX_REMOTE=daemon\n" +
		"export TMPDIR=\"$HOME/tmp\"\n"
}

// migrateLegacyBashrc removes the old deployment-wide proxy block from the
// generated .bashrc. Only the exact template we used to write is migrated, so
// hand-edited files are left untouched.
func migrateLegacyBashrc(path string, uid int) {
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	if len(lines) < 3 ||
		!strings.HasPrefix(lines[0], "export PATH=\"$HOME/.nix-profile/bin:$HOME/bin:") ||
		lines[len(lines)-2] != "export NIX_REMOTE=daemon" ||
		lines[len(lines)-1] != "export TMPDIR=\"$HOME/tmp\"" {
		return
	}
	middle := lines[1 : len(lines)-2]
	if len(middle) == 0 {
		return
	}
	for _, line := range middle {
		if !(strings.HasPrefix(line, "export http_proxy=") ||
			strings.HasPrefix(line, "export https_proxy=") ||
			strings.HasPrefix(line, "export no_proxy=")) {
			return
		}
	}
	if err := os.WriteFile(path, []byte(defaultZoneBashrc()), 0o644); err == nil {
		_ = os.Chmod(path, 0o644)
		_ = os.Chown(path, uid, uid)
	}
}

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
		_ = os.Chown(p, uid, uid)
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
		if err := os.WriteFile(bashrc, []byte(defaultZoneBashrc()), 0o644); err != nil {
			return err
		}
		_ = os.Chown(bashrc, uid, uid)
	} else {
		migrateLegacyBashrc(bashrc, uid)
	}
	return nil
}

func zoneEnv(z *Zone) []string {
	dir := z.Dir()
	domain := zoneDomain()
	env := []string{
		"HOME=" + dir,
		"PATH=" + zoneLocalPath(dir),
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
	if z.Proxy != "" {
		env = append(env, "http_proxy="+z.Proxy, "https_proxy="+z.Proxy, "no_proxy="+getenvDefault("ZONE_NO_PROXY", defaultNoProxy))
	}
	return env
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

// setupZoneNet brings up the bridge and uplink network shared by all zones.
func (d *Daemon) setupZoneNet() error {
	if err := d.setupBridge(); err != nil {
		return err
	}
	return d.setupUplink()
}

// startZones sets up the given zone names and starts their services, retrying
// any zone that failed on the first pass.
func (d *Daemon) startZones(names []string) error {
	if err := d.setupZoneNet(); err != nil {
		return err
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

// startAll creates (or re-adopts) the default zones zone001..zoneNNN and starts
// their services. Names already registered are reused.
func (d *Daemon) startAll(count int) error {
	names := make([]string, 0, count)
	for i := 1; i <= count; i++ {
		names = append(names, fmt.Sprintf("zone%03d", i))
	}
	return d.startZones(names)
}

// startRegistered starts every zone already in the registry (loaded from
// zones.json) without creating any extra default zones. This is what the
// holder runs on startup, so zones deleted at runtime stay deleted.
func (d *Daemon) startRegistered() error {
	list := d.zones.List()
	names := make([]string, 0, len(list))
	for _, z := range list {
		names = append(names, z.Name)
	}
	return d.startZones(names)
}
