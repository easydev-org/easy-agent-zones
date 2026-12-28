# easy-agent-zones

在**单个 sandbox pod** 内提供 100 个互相隔离的「zone」（`/home/<name>`（默认 `zone001` … `zone100`）），
所有基础设施由一个 Go 二进制 **`zone-daemon`** 提供（all-in-one，不依赖 Python / dnsmasq / Caddy / iptables 二进制）。

每个 zone 拥有：

- **独立文件边界**：只能写自己的 `/home/<name>`，可读其他 zone（只读）；由 **Landlock** + uid 强制
- **独立网络**：独立 netns（127.0.0.1 只访问自己、端口互不冲突），**不能直连其他 zone IP**，
  只能通过 `*.<ZONE_DOMAIN>`（默认 `*.zonelocal`）域名经网关（10.200.0.1:80）访问
- **共享 pod apt**：所有 zone 共享 pod 的 Ubuntu 26.04 根用户态，`apt-get install` 装的包在 PVC 上持久化且所有 zone 可用
- **常驻服务**：每个 zone 一个 `runsvdir -P /home/<name>/service`，进程退出自动重启

## 架构

```
runsvdir (PID 1)
├── keepalive            sleep infinity
└── zone-network         zone-daemon up 100
      ├── parent（pod netns）
      │     ├── 启动 root 侧 apt 助手（/run/zone-apt.sock，zone 通过它共享 pod apt）
      │     ├── 建 up-pod/up-holder veth，把 up-holder 移入 holder netns
      │     ├── nftables SNAT + FORWARD（10.200/16, 10.201/16）
      │     ├── 路由 10.200.0.0/16 via 10.201.0.2
      │     ├── HTTP :80（原 pod caddy：*.sandbox.* → 网关，Host 重写为 *.<ZONE_DOMAIN>；opencode.* → 127.0.0.1:4096）
      │     └── /etc/resolv.conf → 10.200.0.1
      └── holder（用自己 re-exec 进 userns + netns）
            ├── br0 10.200.0.1/16、uplink up-holder 10.201.0.2/16 + 默认路由
            ├── 100 × netns（fd 持有，**没有 keeper 进程**）+ veth eN 10.200.N.2/16
            ├── bridge port isolation（vN isolated on）：zone 之间 L2 不通，到网关仍通
            ├── DNS :53（仅注册的 <name>.<ZONE_DOMAIN> → 10.200.0.1；其他转发 172.18.0.10）
            ├── 网关 HTTP 10.200.0.1:80（<port>--<name>.<ZONE_DOMAIN> → <ID 对应 IP>:<port>）
            ├── 每 zone runsvdir（仅当 service/ 下有服务）
            └── Unix socket /root/zones/run/zone.sock（JSON API）
```

### 网络访问规则

| 从 zone 内访问 | 结果 |
|---|---|
| `127.0.0.1:<port>` | 自己 zone 的服务（loopback 独立） |
| `10.200.0.1:53` | 网关 DNS（`<name>.<ZONE_DOMAIN>` → `10.200.0.1`） |
| `10.200.0.1:80` + `Host: 8080--web.zonelocal` | 经网关访问 zone `web` 的 8080 |
| `http://8080--web.zonelocal` | 等价写法：在 zone 本地 8080 端口开启服务后，通过 `<port>--<zonename>.zonelocal` 经网关访问 |
| `10.200.0.1:80` + `Host: 10.200.0.1` 等 IP 字面量 | ❌ 403（禁止以 IP 访问网关，必须用 zone 域名） |
| 直连 `10.200.2.2:8080`（其他 zone IP） | ❌ bridge port isolation 阻断 |
| 访问 `172.18.x.x` / 外网 | 经 uplink + SNAT 出网 |

## zone-daemon（Go，all-in-one）

单个静态二进制，按子命令/环境工作：

| 入口 | 说明 |
|---|---|
| `zone-daemon up [count]` | runit 服务入口（原 `zone-holder.sh`）：parent 进程，管理 holder 生命周期 |
| `zone-daemon __holder N` | 内部：holder 进程（userns+netns），建网络/DNS/网关/zone |
| `zone-daemon __zone-exec ...` | 内部：进入 zone netns → 降权 → ambient CAP_NET_BIND_SERVICE → Landlock → exec |
| `zone-daemon __mknetns` | 内部：在 CLONE_NEWNET 中把 netns fd 发回 holder 后退出（无 keeper） |
| `zone-daemon <ctl...>` | 客户端（原 `zonectl`）：ping / status / add / del / start / exec / enter / svc / restart |
| `zone-daemon restart` | 杀掉 holder，由 runit 自动重启并清理旧 zone 进程 |

### 相对旧实现（Python + shell + C + dnsmasq + caddy + iptables）的变化

- **进程数**：每个 zone 不再有 `unshare -n sleep infinity` keeper 进程（原来 ~200 个进程 → 0），
  网络命名空间由 holder 持有的 fd 保持存活。
- **隔离**：用 bridge port isolation 替代 zone 内 iptables 规则（零每 zone 规则）。
- **SNAT**：用 `github.com/google/nftables` 通过 netlink 写入，不再需要 iptables 二进制。
- **DNS**：内置 UDP/TCP DNS 服务器（`miekg/dns`），不再需要 dnsmasq。
- **HTTP**：内置两个 `httputil.ReverseProxy`（pod 前置 :80 + 网关 10.200.0.1:80），不再需要 caddy。
- **exec**：原 C 程序 `zone-exec` 合并为同一二进制的内部子命令，不再需要 gcc 构建期编译 C。
- **服务**：仍使用 runit（每 zone 一个 runsvdir，由 holder 在 zone 内 exec），不重写 supervisor。
- **apt 共享**：不再需要 nix-daemon；supervisor（root）提供 apt 助手，zone 内 `apt-get`/`apt` 转发给它执行，装到 pod 共享的 Ubuntu 根用户态。PID 1 仍为 runit。

## 构建

镜像由 **GitHub Actions** 上用 Docker 构建并发布到 ghcr（`.github/workflows/image.yml`）：

```
ghcr.io/easydev-org/easy-agent-zones:latest
ghcr.io/easydev-org/easy-agent-zones:<git-sha>
```

推送到 `main`（改动 `Containerfile` / `go/` / `files/` / workflow）或手动触发 `workflow_dispatch` 即自动构建发布。
本地也可以直接构建：

```bash
podman build -t easy-agent-zones:latest -f Containerfile .
```

镜像基于 `ubuntu:26.04`，运行期装 `runit`、`ripgrep` 等；`go` 只在构建期编译 `zone-daemon`。
Containerfile 里不包含任何私有域名/代理地址，构建不需要代理（依赖 Go module proxy 与 Ubuntu 源）。

## 运行（k8s）

见 `deploy/sandbox-dev.yaml`：一个 PVC（subPath 挂 `/usr/*`、`/var/lib/dpkg`、`/var/lib/apt`、`/var/cache/apt`、`/etc/apt`、`/etc/alternatives`、`/root`、`/etc/service`、`/home`）+ 一个 pod，
镜像直接使用 ghcr 上的 `ghcr.io/easydev-org/easy-agent-zones:latest`。
首次启动时 `seed-ubuntu` initContainer 把镜像里的 Ubuntu 用户态和 apt 状态拷到 PVC；`entrypoint.sh` 每次启动把镜像内的
`/root/zones/bin/zone-daemon` 种子同步到 PVC，并补齐 `/etc/service`（keepalive / zone-network）。

要点：
- `capabilities: add [NET_ADMIN, NET_RAW]`（建 bridge/veth、写 nftables）
- 可选 `runtimeClassName: nvidia`、`squat.ai/kvm`、`squat.ai/tun`
- 域名入口：外部网关把 `*.<zone>.sandbox.<你的域名>` 转发到本 pod 的 :80 即可；
  pod 内 `zone-daemon` 把 `<port>--<name>.sandbox.<域名>` / `<name>.sandbox.<域名>` 重写为
  `<port>--<name>.<ZONE_DOMAIN>` / `<name>.<ZONE_DOMAIN>` 并转发到网关 `10.200.0.1:80`。
- **环境相关配置不写死在仓库里**，通过 PVC 上的 `/root/zones/config.env`（或环境变量）注入：
  ```sh
  # /root/zones/config.env
  ZONE_DOMAIN=zonelocal                          # zone 私有域名（默认 zonelocal；勿用 *.local）
  ZONE_SANDBOX_DOMAINS=example.com,example.org   # 允许的 sandbox 公网域名后缀
  ZONE_PROXY=http://proxy.example:7890           # 可选：仅供共享 apt 助手使用，不会注入 zone
  ZONE_OPENCODE_UPSTREAM=127.0.0.1:4096          # opencode.sandbox.<域名> 的后端
  ```
  未配置 `ZONE_SANDBOX_DOMAINS` 时默认只识别 `*.sandbox.local` 这类占位域名。

## 使用

### zone 命名

zone 的标识是**名字**（不是编号）。名字规则：小写字母、数字、`-`，最长 63 字符，不能包含 `--`（避免与 `<port>--<zone>` 冲突）。
**启动时强制要求 `/root/zones/run/zones.json` 存在且合法**（缺失、JSON 非法或条目非法时 zone-daemon 拒绝启动，不会自动创建 `zone001…zone100`，也不会接管 `/home` 下残留的目录）；`zones.json` 是唯一的 zone 注册表，其它名字用 `zonectl add <name>` 动态创建，`zonectl del <name> [--keep-files]` 删除并持久化。

内部会给每个 zone 分配一个从 1 开始的最小可用数字 **ID**，只用于：
- 外层 uid：`20000 + ID`（zone 内看到的是 uid = ID）
- 网关网段 IP：`10.200.<ID>.2`

名字是唯一标识，**不存在数字别名**：只有 `zone001` / `zone002` 这种确切注册的名字能解析和路由；
`zone1`、`zone-001`、`zone2`、`zone-002` 都不会命中。

zone 内环境变量：`ZONE_NAME=<name>`、`ZONE_DOMAIN=<domain>`、`ZONE_FQDN=<name>.<domain>`、`HOME=/home/<name>`。

访问其他 zone 的服务时使用 `<port>--<zone>.<ZONE_DOMAIN>`（默认 `<port>--<zone>.zonelocal`）；例如本 zone 在 8080 端口启动服务后，可用 `http://8080--<zonename>.zonelocal` 访问。`.bashrc` 只保留 `PATH`、`TMPDIR` 和不走代理的 `no_proxy`（包含当前 zone 域名后缀），不预置 `http_proxy`/`https_proxy`，需要代理时在命令中动态指定。

### 资源限制（内存 / CPU / 进程数，cgroup v2 真实限制）

每个 zone 对应一个 cgroup v2 子 cgroup：`/sys/fs/cgroup/zones/<name>`，由内核强制执行：

| 限制 | cgroup 文件 | 行为 |
|---|---|---|
| 内存 `ZONE_MEMORY_MAX`（默认 16g） | `memory.max` | 超过时内核 OOM killer 只杀该 cgroup 内的进程（不影响其他 zone）；`memory.events` 记录 `oom_kill` |
| CPU `ZONE_CPU_MAX`（默认 4，单位核） | `cpu.max`（`<cores*100000> 100000`） | CFS 带宽硬限，超配额被 throttle |
| 任务数 `ZONE_PIDS_MAX`（默认 8192，进程+线程） | `pids.max` | 达到上限时该 cgroup 内 fork/clone 返回 `EAGAIN`，不会杀已有进程 |

- **动态调整立即生效**（不需要重启 zone）：
  ```bash
  zonectl limits web --mem 32g --cpu 8 --pids 4096
  zonectl add web --mem 16g --cpu 4 --pids 8192
  zonectl limits web          # 显示限制 + 当前用量/峰值/oom_kill 次数
  ```
  修改直接写对应 cgroup 文件，内核立即应用；daemon 重启后按注册表重新写入。
- **实现方式**：supervisor（parent，pod 的 userns 内）启动时把 `/sys/fs/cgroup` remount rw、
  把 root cgroup 中的进程迁到 `/sys/fs/cgroup/init`、开启 `+memory +cpu +pids` 并建 `zones/`；
  holder 在 userns 内无法写 cgroupfs，所以通过 Unix socket `/root/zones/run/cgroup.sock` 请求
  supervisor 代为创建/调整 cgroup；`__zone-exec` 启动时请求把进程加入该 zone 的 cgroup 后再降权 exec，
  因此 runsvdir / runsv / 服务 / exec 全部在 zone cgroup 内。
- **前提**：pod 需要 `SYS_ADMIN`（以及 seccomp/AppArmor unconfined）才能操作 cgroup v2 子 cgroup。
  **当前 `sandbox` 命名空间的 `sandbox-pod-security` 策略禁止 `SYS_ADMIN`**（会拒绝创建 pod），
  所以开发/验证先放在 `default` 命名空间（无该策略）：给容器加 `SYS_ADMIN`、pod 级
  `seccompProfile/appArmorProfile: Unconfined` 即可，daemon 启动日志会打印
  `cgroup: v2 ready ... cgroup limits=true`；若环境不允许，daemon 自动检测并降级为
  `cgroup limits=false`（仅显示配置值，不生效）。待 `sandbox` 策略放开后把 pod 移回即可，代码不用改。
- 查看 OOM：

  - zone 内：`cat $HOME/logs/oom.log`、`cat $HOME/last_oom.json`（`kind=cgroup`，含 `oom_kill_count`、`memory_peak`）
  - 运维侧：`zonectl oomlog <zone> [lines]`、`zonectl limits <zone>`（附 `current/peak/cpu/pids/oom_kills`）、
    `kubectl -n sandbox logs dev -c dev`（`[zone-daemon] ... OOM: cgroup zone ...`）

### 只读 shell（Plan 模式）

`POST /v1/zones/{zone}/procs` 和 socket `exec` 支持 `readOnly: true`（或 JSON 字段 `readonly: true`）。只读进程仍以 zone UID 运行、进入 zone netns 和 cgroup，但 Landlock 只授予整个文件树的读/执行权限，不授予 zone 目录任何写权限（仅 `/dev/null`、`/dev/zero` 等标准字符设备可写）；同时用 seccomp 阻止 `connect`、`chmod`/`chown`/`utime`/xattr、`kill`/`ptrace`、`io_uring` 等 Landlock 未覆盖的修改类系统调用。`python`、`grep`、`rg`、`cat`、`git status`/`diff` 等只读工具可以正常运行，任何文件创建/写入/删除/截断/权限修改或对外连接都会返回 `EPERM`/`EACCES`。

file 模式下，输出文件由 zone-daemon 在 zone 内创建（属主为 zone UID）后以已打开 fd 交给进程，避免只读进程自己写文件；同时设置 `PYTHONDONTWRITEBYTECODE=1`。landlock/seccomp 限制对子进程自动继承。

### 在 zone 内用 apt 安装软件

所有 zone 共享 pod 的 Ubuntu 26.04 根用户态（`/usr`、`/var/lib/dpkg`、`/var/lib/apt`、`/var/cache/apt`、`/etc/apt`、`/etc/alternatives` 都在 PVC 上）。任意 zone 里直接执行 `apt-get` / `apt` 即可安装包，装完后所有 zone 都能使用；pod 重启后已装的包不丢失：

```sh
apt-get update
apt-get install -y <package>
apt list --installed
apt-get remove <package>
```

说明：

- Zone 进程以非特权 uid 运行并被 Landlock 限制为只能写自己的 `$HOME`，所以 `apt-get` / `apt` / `apt-cache` 由 `/opt/zones/bin` 下的包装脚本转发给 supervisor（root）上的共享 apt 助手（Unix socket `/run/zone-apt.sock`）。
- 助手串行执行，使用部署级代理配置（`/root/zones/config.env` 的 `ZONE_PROXY`），不需要在 zone 内设置代理。
- 只允许 Ubuntu 仓库中的包名；不支持本地 `.deb`、URL、路径参数，也不支持 `-o`/`-c`/`--pre-invoke` 等可执行任意命令的选项。
- 安装后的命令位于 `/usr/bin` 等系统目录，已在 `PATH` 中。
- 不要直接修改共享的 `/usr`、`/var/lib/dpkg`、`/var/lib/apt`；所有安装/卸载请通过 `apt-get` / `apt`。
- zone 内直接访问公网的命令（如 `curl`、`wget`）不预置 `http_proxy` / `https_proxy`；需要代理时请在命令中动态指定。
- 每个 zone 的 `.bashrc` 只保留基础变量（`PATH`、`TMPDIR`、`no_proxy`），不预置代理。

### zone 域名

默认域名是 **`.zonelocal`**（可通过 `ZONE_DOMAIN` 环境变量/`config.env` 修改，例如 `internal`）。
选它是因为它不在 IANA 根区中、公网 DNS 不会解析，不会与真实域名冲突；
**不建议**用 `.zones.local` 这类以 `.local` 结尾的名字（`local` 保留给 mDNS，RFC 6762，很多解析器会拦截）。
私有域名下未注册的名字由内置 DNS 直接返回 NXDOMAIN，不会转发到上游。

### 常用命令

```bash
# 状态、列出所有 zone（name / id / ip）
zonectl status
zonectl list
# 动态增加 / 删除 zone（无需重启，也不需要重建其他 zone）
zonectl add web                  # 新建名为 web 的 zone（分配下一个空闲 id）
zonectl add my-app --mem 16g --cpu 2 --pids 512   # 带 cgroup 资源限制
zonectl limits                   # 查看所有 zone 的资源限制
zonectl limits web --mem 16g     # 修改限制
zonectl del web                  # 删除 web（杀进程 + 删 veth/netns + 删目录 + 注销名字）
zonectl del web --keep-files     # 只删除运行时（netns/veth/进程），保留 /home/web
# 进入 zone（PTY 交互 shell，cwd=/home/<name>，独立 netns，Landlock 生效）
zonectl enter web
# 非交互执行
zonectl exec web -- sh -c 'ls /home; echo $ZONE_FQDN'
# 常驻服务
zonectl svc add web http -- python3 -m http.server 80
zonectl svc ls web
zonectl svc logs web http
zonectl svc restart|stop|start|enable|disable web http
zonectl svc del web http
# 重启 zone 网络（清理由 supervisor 自动完成）
zone-daemon restart
```

### 目录布局（PVC）

```
/home/<name>/             ← zone 真实目录（属主外层 20000+ID）
├── .bashrc .profile
├── ZONEINFO.md           只读环境信息（symlink → /root/zones/ZONEINFO.zone.md，仅管理员在 daemon 侧修改）
├── README.md             可写的用户使用说明
├── DEVELOP.md            可写的维护者/开发者指南
├── tmp/                  TMPDIR（Landlock 下 /tmp 不可写）
├── logs/                 服务日志
├── service/<name>/run    runit 服务脚本（runsvdir 自动发现）

/root/zones/
├── bin/zone-daemon       单一二进制（软链 zonectl / clean-restart）
├── config.env            部署私有配置（不入库：ZONE_DOMAIN / ZONE_SANDBOX_DOMAINS / ZONE_PROXY ...）
├── ZONEINFO.zone.md      所有 zone 共享的只读环境信息源（仅 root 管理员可修改）
└── run/                  holder.pid / zone.sock / zones.json（名字↔ID 注册表）
```

## 源码结构

| 文件 | 作用 |
|---|---|
| `go/main.go` | 入口、parent 进程（holder 启动、uplink veth、SNAT、pod :80 代理、resolv.conf） |
| `go/config.go` | 全局配置常量/默认值 + `config.env` 加载（`ZONE_DOMAIN`、sandbox 域名、代理、opencode 上游） |
| `go/daemon.go` | `Daemon` 状态、`deleteZone`、holder 入口（启动网络/cgroup/DNS/网关/socket） |
| `go/zone.go` | `Zone` 模型、`zoneRegistry`（名字↔ID 持久化）、zone 目录创建、`addZone`/`startAll` |
| `go/net.go` | holder 网络（br0 / uplink / nftables SNAT）与每 zone netns/veth 配置 |
| `go/zoneexec.go` | 以 `__zone-exec` 方式拉起 zone 进程：`zoneEnv`/`zoneCmd`/`execInZone`、按 uid 清理/杀进程 |
| `go/apt.go` | root 侧共享 apt 助手（`/run/zone-apt.sock`）与 zone 侧 `__apt-client` |
| `go/exec.go` | `__zone-exec` 内部实现：加入 cgroup → setns → setuid/gid → ambient CAP_NET_BIND_SERVICE → Landlock → exec |
| `go/netns.go` | 无 keeper 的 netns 创建（`__mknetns` + SCM_RIGHTS fd 回传） |
| `go/nft.go` | nftables SNAT + FORWARD 规则（holder 与 pod netns，按网段唯一表名） |
| `go/dns.go` | 内置 DNS 服务器（仅注册的 `<name>.<domain>` / `<name>` → 网关；私有域未注册 NXDOMAIN） |
| `go/proxy.go` | 内置两个 HTTP 反向代理（pod 前置 + 网关；按名字查注册表路由，拒绝 IP Host） |
| `go/cgroup.go` | cgroup v2 初始化、per-zone cgroup 创建/限额（memory.max/cpu.max/pids.max）/统计/OOM 观察、`/proc hidepid=2` |
| `go/cgsock.go` | holder ↔ supervisor 的 cgroup RPC（Unix socket，root-only） |
| `go/api.go` | 控制 socket：请求/响应类型、`handleClient`、exec/enter 处理 |
| `go/apiwire.go` | 控制 socket 请求结构（zone 管理 op）与信号名辅助 |
| `go/zonecodeconfig.go` | 读取 `~/.config/zonecode/zonecode.jsonc` 的 `zone_daemon` 段 |
| `go/httpproc.go` | zone-daemon HTTP API：进程表、启动/信号/stdin/wait、SSE 输出流 |
| `go/httpevents.go` | 进程事件日志（`/root/zones/run/events/<zone>.jsonl`）、订阅与重启对账 |
| `go/fshelper.go` | `__fshelper`：在 zone 内（uid + Landlock）执行文件操作 |
| `go/svc.go` | 常驻服务：runsvdir 启动、`svc list/add/del/ctl/logs` |
| `go/client.go` | `zonectl` 客户端 + PTY enter + restart |
| `go/util.go` | 共享小工具：大小解析/格式化、默认限额、OOM 事件记录 |
| `go/go.mod` / `go/go.sum` | 依赖：netlink / netns / miekg/dns / nftables / creack/pty / x/sys |
| `files/entrypoint.sh` | 容器入口：同步种子、清理旧服务、ldconfig、exec runsvdir |
| `files/service/*/run` | runit 服务：keepalive / zone-network |
| `Containerfile` | 构建镜像（ubuntu:26.04 + runit + ripgrep + 编译出的 zone-daemon） |
| `deploy/sandbox-dev.yaml` | k8s 部署参考 |


## zonecode 集成（zone-daemon HTTP API）

zone-daemon 直接通过 HTTP 服务所有 zone（单进程、单 URL），不需要在每个 zone 里跑 agent。
zonecode 只配置 `~/.config/zonecode/zonecode.jsonc` 的 `zone_daemon`：

```jsonc
{
  "zone_daemon": {
    "url": "http://10.200.0.1:8080",   // 控制面可访问的 daemon 地址
    "token": "..."                      // 与 daemon 侧配置一致
  }
}
```

daemon 侧在同一文件的 `zone_daemon` 里配置监听地址和 token：

```jsonc
{
  "zone_daemon": {
    "http": "10.200.0.1:8080",   // "-" 关闭；缺省 10.200.0.1:8080
    "token": "auto"              // "auto"=首次生成 /root/zones/run/http.token；"off"=不校验；或固定 token
  }
}
```

### 事件模型

每个 zone 进程都是 daemon 的子进程（`__zone-exec`：netns + uid + Landlock + cgroup），所以
`start / killed / exit / failed` 由 daemon 直接产生，写入 `/root/zones/run/events/<zone>.jsonl`
（带单调 `seq`），同时推给 SSE 订阅者。daemon 重启时会扫日志补写 `proc.killed(daemon-restart)`
和 `proc.exit(SIGKILL)`，客户端带 `Last-Event-ID` 重连即可补齐。

### 与控制面分离部署

zonecode 控制面可以放在其他命名空间/其他 pod，只通过 zone-daemon 的 HTTP API 通信：

- zone-daemon 在 pod 网络监听 `:8080`（`ZONE_DAEMON_POD_HTTP`，默认 `:8080`，`-` 关闭），转发到 holder 的 `10.200.0.1:8080`。
- `sandbox` 命名空间创建 `Service zone-daemon`（`deploy/zone-daemon-service.yaml`，8080 -> dev pod 8080）。
- 注意 `sandbox` 命名空间的 `sandbox-default-deny-ingress` NetworkPolicy 默认拒绝其他命名空间访问；需要放行 `develop` 到 dev pod 8080 的 Ingress（见 `deploy/allow-develop-zone-daemon.yaml`）。
- `develop` 命名空间部署 `zonecode`（`deploy/zonecode-control.yaml`），`/root/.config/zonecode/zonecode.jsonc` 指向 `http://zone-daemon.sandbox.svc.cluster.local:8080` + token；不再需要跑在 sandbox pod 里。

### HTTP 接口（`Authorization: Bearer <token>`）

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/v1/info` | daemon 版本、zone 数 |
| GET | `/v1/zones` | zone 列表 |
| GET | `/v1/zones/{zone}` | zone info（home/limits/ip） |
| POST | `/v1/zones/{zone}/fs` | 文件操作（`__fshelper` 在 zone 内执行） |
| POST | `/v1/zones/{zone}/procs` | 启动进程：`{argv, cwd, env, mode:"stream"\|"file", outputFile?, stdin?, detach?}` |
| GET | `/v1/zones/{zone}/procs` | 运行中进程 |
| GET | `/v1/procs/{id}` | 进程状态 |
| GET | `/v1/procs/{id}/output?from=` | **SSE 输出流**（`output` / `exit` 事件，断点续传） |
| GET | `/v1/procs/{id}/wait` | 阻塞到退出 |
| POST | `/v1/procs/{id}/signal` | 发信号（记录 `proc.killed` 事件；可带 `forceKillAfter`） |
| POST | `/v1/procs/{id}/stdin` | 写 stdin（base64；`eof:true` 关闭） |
| GET | `/v1/events?zone=&proc=&since=` | **SSE 生命周期事件流**（回放 + 实时，支持 `Last-Event-ID`） |

zonecode 侧用 `GET /v1/events` 的常驻订阅接收后台进程完成事件（`proc.exit`），不再轮询。
