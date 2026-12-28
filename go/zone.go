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

const zoneInfoName = "ZONEINFO.zone.md"
const zoneReadmeName = "README.md"
const zoneDevelopName = "DEVELOP.md"

// zoneInfoText is shared by every zone through a symlink, so the content is
// always identical and stored once. It is read-only inside zones: only the
// zone-daemon administrator (root on the zone-daemon server) may edit it.
const zoneInfoText = `# Zone 信息

这是一个隔离的 Zone 工作区。你的所有项目文件、配置、日志和常驻服务都应放在当前 HOME 目录中。

- $HOME/ZONEINFO.md：本文件，Zone 的环境与使用信息（只读，由 zone-daemon 管理员维护；Zone 内不可写，也无法通过控制面 tools 修改）。
- $HOME/README.md：当前 Zone 的用户使用说明（可读写，供使用者阅读和维护）。
- $HOME/DEVELOP.md：写给维护者、开发者的开发指南（可读写）。

## 1. 目录

- $HOME：当前 Zone 的根目录，形如 /home/<zone>。
- $HOME/tmp：临时目录，TMPDIR 指向这里。
- $HOME/service：常驻服务目录，由 runit 管理。
- $HOME/logs：服务和进程日志目录。
- $HOME/bin：个人可执行文件目录，已在 PATH 中。
- $HOME/ZONEINFO.md：本说明文件（只读，禁止修改；通过控制面 tools 无法写入）。
- $HOME/README.md：用户使用说明（可读写）。
- $HOME/DEVELOP.md：写给维护者、开发者的开发指南（可读写）。

不要把重要文件写到 $HOME 之外。Zone 只能写入自己的 $HOME。

## 2. 文件权限与隔离

- 每个 Zone 使用独立 UID，并由 Landlock 限制文件写入范围。
- 整个系统文件树通常可读、可执行，但只有当前 Zone 的 $HOME 允许写入。
- /dev 允许读写，用于常规设备访问。
- /tmp 可以读取其中权限允许的文件，但不能写入；临时文件请放在 $HOME/tmp。
- 其他 Zone 的文件可能可读，但不属于你，不要修改或依赖其内部布局。
- 进程环境已设置 HOME、TMPDIR、ZONE_NAME、ZONE_DOMAIN、ZONE_FQDN 等变量。
- 需要持久保存的内容必须放在 $HOME 内。

## 3. 网络与访问其他 Zone

- 每个 Zone 有独立的网络命名空间，Zone 之间不能通过 IP 直接互连。
- 当前 Zone 的域名由环境变量 ZONE_FQDN 提供，私有域名后缀由环境变量 ZONE_DOMAIN 提供。
- 访问其他 Zone 的服务时使用 http://<port>--<zone>.<ZONE_DOMAIN>（默认后缀下即 http://<port>--<zone>.zonelocal）。
- 例如：在当前 Zone 的 8080 端口启动服务后，可以用 http://8080--<当前zone>.<ZONE_DOMAIN> 访问。
- 网关根据请求的域名转发到对应 Zone，请使用域名而不是硬编码 IP。
- 监听服务时建议绑定 0.0.0.0，不要只绑定 127.0.0.1，否则网关无法访问。
- 环境变量 no_proxy 已包含 localhost、私有网段、.svc、.svc.cluster.local 以及当前 ZONE_DOMAIN，访问本地服务不会走代理。
- 不会预置 http_proxy / https_proxy；zone 内直接联网的命令（如 curl、wget）如需代理，请在命令中动态指定，例如 https_proxy=http://proxy:7890 <command>。

## 4. 常驻服务

Zone 内已提供 runsvdir、runsv、sv 等 runit 工具，不需要自行安装。

添加服务：

    mkdir -p "$HOME/service/my-service"
    cat > "$HOME/service/my-service/run" <<'EOF'
    #!/bin/sh
    cd "$HOME"
    exec <你的命令>
    EOF
    chmod +x "$HOME/service/my-service/run"

要点：

- 每个服务使用 $HOME/service/<name>/run 作为启动脚本，且必须可执行。
- 服务进程退出后由 runit 自动重启。
- 日志建议写入 $HOME/logs/<name>.log。
- 有服务时，Zone 的 runsvdir 会按需启动并管理该目录下的服务。
- 可用 sv status <dir>、sv start <dir>、sv stop <dir>、sv restart <dir> 管理服务。
- 如需长期禁用某个服务，可在服务目录创建 down 文件。

## 5. apt 与安装软件

- Pod 的根用户态（Ubuntu 26.04）在 PVC 上持久化，所有 Zone 共享同一份 /usr、/var/lib/dpkg 和 /var/lib/apt。
- 任意 Zone 通过 apt-get / apt 安装的包，所有 Zone 都能直接使用；卸载同理（共享状态）。
- Zone 不能直接写系统目录，apt-get / apt / apt-cache 已由系统包装为共享的 pod apt 服务；安装由 root 侧执行，使用部署级代理配置，不需要在 Zone 内设置代理。

在当前 Zone 内安装包：

    apt-get update
    apt-get install -y <package>

查看 / 卸载：

    apt list --installed
    apt-get remove <package>

要点：

- 只允许安装 Ubuntu 仓库中的包名；不支持本地 .deb、URL、路径参数，也不支持 -o/-c 等选项。
- 安装后的命令位于 /usr/bin 等系统目录，已在 PATH 中。
- 不要直接修改 /usr、/var/lib/dpkg 等系统目录；所有安装/卸载请通过 apt-get / apt。
- Zone 内直接联网的命令不预置代理；如需代理请在命令中动态指定。apt 的下载由共享 apt 服务处理，不使用 Zone 的代理环境变量。

## 6. 资源限制

- 每个 Zone 受 cgroup v2 限制，包括内存、CPU 和 PID 数量。
- 这些限制由部署方配置，可能随时调整。
- 运行重型任务前请考虑当前 Zone 的资源上限。
- 当前部署可能不提供磁盘配额，但不要滥用共享磁盘空间。
- 内存或 CPU 达到限制时，进程可能变慢或被终止。

## 7. 工具链与环境

- PATH 包含 $HOME/bin、系统工具目录（/opt/zones/bin、/usr/local/bin、/usr/bin 等）。
- TMPDIR=$HOME/tmp。
- 需要额外命令行工具时，可用 apt-get install 安装到共享 pod，或把可执行文件放入 $HOME/bin。
- 不要直接修改共享的 /usr、/var/lib/dpkg、/var/lib/apt。
- .bashrc 只保留基础环境变量（PATH、TMPDIR、no_proxy），不会预置代理。
- 不要尝试访问控制 socket、其他 Zone 的私有数据或宿主机控制面；控制面 socket 仅 root 可访问。

## 8. 快速检查

    pwd
    echo "$HOME"
    echo "$ZONE_NAME"
    echo "$ZONE_FQDN"
    echo "$TMPDIR"
    ls -la "$HOME"

遇到权限、网络或服务问题时，先检查：

1. 文件是否写入 $HOME；
2. 服务是否监听 0.0.0.0；
3. 是否通过正确的 Zone 域名访问；
4. 是否触发了内存、CPU 或 PID 限制；
5. 服务日志是否在 $HOME/logs 中。
`

const zoneReadmeText = `# README.md

这是当前 Zone 的用户使用说明（可读写）。你可以在这里记录当前 Zone 的项目、常用命令和使用方式。

- Zone 的环境、权限、网络、常驻服务、apt、资源限制和工具链信息见 ZONEINFO.md（只读，由 zone-daemon 管理员维护，禁止修改）。
- 维护者/开发者指南见 DEVELOP.md（可读写）。
- 不要把重要文件写到 $HOME 之外；Zone 只能写入自己的 $HOME。
`

const zoneDevelopText = `# DEVELOP.md

这是当前 Zone 的开发者/维护者指南（类似 AGENTS.md），写给维护者和开发者，可读可写。

- 在这里记录你的仓库约定、常用命令、测试方法、架构说明和注意事项。
- README.md 写给使用者（使用说明），DEVELOP.md 写给维护者/开发者（开发指南），ZONEINFO.md 是只读的 Zone 环境信息（由 zone-daemon 管理员维护，禁止修改）。
- 每个 Git 仓库也应同时维护两份说明：README.md 写给使用者（使用指导），DEVELOP.md 写给维护者/开发者（开发指南）。
- 修改项目时请同步更新对应的 README.md 与 DEVELOP.md。
`

func ensureZoneInfo(z *Zone) error {
	shared := filepath.Join(zonesRoot, zoneInfoName)
	if err := os.MkdirAll(zonesRoot, 0o755); err != nil {
		return err
	}
	// Remove the legacy shared README source; README.md is now a writable per-zone file.
	_ = os.Remove(filepath.Join(zonesRoot, "README.zone.md"))
	if _, err := os.Stat(shared); os.IsNotExist(err) {
		if err := os.WriteFile(shared, []byte(zoneInfoText), 0o444); err != nil {
			return err
		}
	}
	if err := os.Chmod(shared, 0o444); err != nil {
		return err
	}
	link := filepath.Join(z.Dir(), "ZONEINFO.md")
	if fi, err := os.Lstat(link); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			if target, err := os.Readlink(link); err == nil && target == shared {
				return nil
			}
		}
		if fi.IsDir() {
			return fmt.Errorf("zone %s: %s is a directory", z.Name, link)
		}
		_ = os.Remove(link)
	}
	if err := os.Symlink(shared, link); err != nil {
		return err
	}
	_ = os.Lchown(link, 0, 0)
	return nil
}

func ensureZoneReadme(z *Zone) error {
	readme := filepath.Join(z.Dir(), zoneReadmeName)
	fi, err := os.Lstat(readme)
	if err == nil {
		// Migrate the old shared read-only README symlink to a writable per-zone README.
		if fi.Mode()&os.ModeSymlink == 0 {
			if fi.IsDir() {
				return fmt.Errorf("zone %s: %s is a directory", z.Name, readme)
			}
			return nil
		}
		_ = os.Remove(readme)
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.WriteFile(readme, []byte(zoneReadmeText), 0o644); err != nil {
		return err
	}
	_ = os.Chown(readme, z.UID(), z.UID())
	return nil
}

func ensureZoneDevelop(z *Zone) error {
	develop := filepath.Join(z.Dir(), zoneDevelopName)
	if _, err := os.Stat(develop); err == nil {
		return nil
	}
	if err := os.WriteFile(develop, []byte(zoneDevelopText), 0o644); err != nil {
		return err
	}
	_ = os.Chown(develop, z.UID(), z.UID())
	return nil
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
		if err := os.WriteFile(bashrc, []byte(defaultZoneBashrc()), 0o644); err != nil {
			return err
		}
		_ = os.Chown(bashrc, uid, uid)
	}
	if err := ensureZoneInfo(z); err != nil {
		return err
	}
	if err := ensureZoneReadme(z); err != nil {
		return err
	}
	return ensureZoneDevelop(z)
}

func defaultZoneBashrc() string {
	return "export PATH=\"$HOME/bin:" + zoneEnvPath + "\"\n" +
		"export TMPDIR=\"$HOME/tmp\"\n" +
		"export no_proxy=\"" + defaultNoProxy + "," + zoneDomain() + "\"\n"
}

func zoneEnv(z *Zone) []string {
	dir := z.Dir()
	domain := zoneDomain()
	env := []string{
		"HOME=" + dir,
		"PATH=" + zoneLocalPath(dir),
		"TERM=" + getenvDefault("TERM", "xterm-256color"),
		"TMPDIR=" + filepath.Join(dir, "tmp"),
		"ZONE_NAME=" + z.Name,
		"ZONE_DOMAIN=" + domain,
		"ZONE_FQDN=" + z.Name + "." + domain,
		fmt.Sprintf("ZONE_MEMORY_MAX=%d", z.MemoryMax),
		fmt.Sprintf("ZONE_CPU_MAX=%g", z.CPUMax),
		fmt.Sprintf("ZONE_PIDS_MAX=%d", z.PidsMax),
		"no_proxy=" + defaultNoProxy + "," + domain,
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
