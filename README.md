# easy-agent-zones

在**单个 sandbox pod** 内提供 100 个互相隔离的「zone」（`/home/<name>`（默认 `zone001` … `zone100`）），
所有基础设施由一个 Go 二进制 **`zone-daemon`** 提供（all-in-one，不依赖 Python / dnsmasq / Caddy / iptables 二进制）。

每个 zone 拥有：

- **独立文件边界**：只能写自己的 `/home/<name>`，可读其他 zone（只读）；由 **Landlock** + uid 强制
- **独立网络**：独立 netns（127.0.0.1 只访问自己、端口互不冲突），**不能直连其他 zone IP**，
  只能通过 `*.<ZONE_DOMAIN>`（默认 `*.zonelocal`）域名经网关（10.200.0.1:80）访问
- **独立 nix profile**：`nix profile add` 装到各自 `$HOME`，`/nix/store` 共享只读
- **常驻服务**：每个 zone 一个 `runsvdir -P /home/<name>/service`，进程退出自动重启

## 架构

```
runsvdir (PID 1)
├── keepalive            sleep infinity
├── nix-daemon           nix-daemon --daemon
└── zone-network         zone-daemon up 100
      ├── parent（pod netns）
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
- **nix-daemon**：保留（Nix 协议需要），PID 1 仍为 runit。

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

镜像内运行期只装 `runit`；`go` 仅在构建期用 `nix shell nixpkgs#go` 编译 `zone-daemon`。
Containerfile 里不包含任何私有域名/代理地址，构建不需要代理（依赖 Go module proxy 与 nix 缓存）。

## 运行（k8s）

见 `deploy/sandbox-dev.yaml`：一个 PVC（subPath 挂 `/nix`、`/root`、`/etc/service`、`/home`）+ 一个 pod，
镜像直接使用 ghcr 上的 `ghcr.io/easydev-org/easy-agent-zones:latest`。
首次启动时 `seed-nix` initContainer 把镜像里的 `/nix` 拷到 PVC；`entrypoint.sh` 每次启动把镜像内的
`/root/zones/bin/zone-daemon` 种子同步到 PVC，并补齐 `/etc/service`（keepalive / nix-daemon / zone-network）。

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
  ZONE_PROXY=http://proxy.example:7890           # 可选：zone/nix 使用的 HTTP 代理
  ZONE_OPENCODE_UPSTREAM=127.0.0.1:4096          # opencode.sandbox.<域名> 的后端
  ```
  未配置 `ZONE_SANDBOX_DOMAINS` 时默认只识别 `*.sandbox.local` 这类占位域名。

## 使用

### zone 命名

zone 的标识是**名字**（不是编号）。名字规则：小写字母、数字、`-`，最长 63 字符，不能包含 `--`（避免与 `<port>--<zone>` 冲突）。
默认启动时会创建/接管 `zone001` … `zone100` 这 100 个名字；其它任意名字用 `zonectl add <name>` 动态创建。

内部会给每个 zone 分配一个从 1 开始的最小可用数字 **ID**，只用于：
- 外层 uid：`20000 + ID`（zone 内看到的是 uid = ID）
- 网关网段 IP：`10.200.<ID>.2`

名字是唯一标识，**不存在数字别名**：只有 `zone001` / `zone002` 这种确切注册的名字能解析和路由；
`zone1`、`zone-001`、`zone2`、`zone-002` 都不会命中。

zone 内环境变量：`ZONE_NAME=<name>`、`ZONE_DOMAIN=<domain>`、`ZONE_FQDN=<name>.<domain>`、`HOME=/home/<name>`。

### 资源软限制（内存 / CPU / 进程数）

非特权 pod 里 `/sys/fs/cgroup` 是只读挂载，无法使用 cgroup v2 的 `memory.max` / `cpu.max`。
因此在 `zone-daemon` 内实现了**软限制**（不需要额外权限，按 zone 独立 uid 统计，互不影响）：

| 限制 | 默认来源 | 实现 | 超限行为 |
|---|---|---|---|
| 内存 `ZONE_MEMORY_MAX` | `config.env` / 环境变量，默认不限 | holder 每 100ms 汇总每个 zone uid 的 RSS；`zone-daemon exec` 另用 wait4 `ru_maxrss` 检查峰值 | 效仿内核 OOM killer：**只 SIGKILL 该 zone 中 RSS 最大的那个进程**，500ms 后重新检查，若仍超限再杀下一个最大的，直到 zone 总内存回到限额以内；其它进程（shell、runsv、其它服务）不受影响。事件记录到 `/home/<zone>/logs/oom.log` 与 `last_oom.json`（含 `victim_pid` / `victim_rss_bytes`）；被杀的 `exec` 返回 137 |
| CPU `ZONE_CPU_MAX` | 默认不限（单位：核，如 `0.5` / `2`） | 每 100ms 采样 zone uid 的 utime+stime，超配额时对 zone 进程 SIGSTOP，按超出量暂停后 SIGCONT | 限制平均 CPU（不是瞬间硬限，暂停最长 2s） |
| 进程数 `ZONE_PIDS_MAX` | 默认不限 | `zone-exec` 给进程设置 `RLIMIT_NPROC`（按 uid 计数，进程和线程都算，和 cgroup pids.max 语义一致） | **只阻止创建新进程/线程**（fork/clone 返回 `EAGAIN`），不会杀已有进程；已运行的 shell、服务继续工作 |

用法：

```bash
# 创建时指定
zonectl add web --mem 16g --cpu 4 --pids 512
# 修改（运行中生效）
zonectl limits web --mem 16g --cpu 2
# 查看
zonectl limits            # 全部
zonectl limits web        # 单个
zonectl list              # 名字 / id / ip
```

### OOM 之后怎么查看（bash 可见）

被软 OOM 杀掉后，zone 内和宿主侧都能看到记录：

- **zone 内**（`zonectl enter` / `exec <zone>` 后）：
  - `cat $HOME/logs/oom.log`：每次 OOM 一行，包含时间、zone、id/uid、RSS 与限额、以及**被杀的进程**（`killing largest process <pid>:<命令行> (rss=...)`）
  - `cat $HOME/last_oom.json`：最近一次 OOM 的结构化记录（`time` / `zone` / `rss_bytes` / `limit_bytes` / `kind`：`service` 或 `exec` / `exit_code` / `victim_pid` / `victim_rss_bytes` / `victims`）
- **宿主 / 运维侧**：
  - `zonectl oomlog <zone> [lines]`：打印上次 OOM 记录 + 最近日志行
  - `zonectl limits <zone>`：限额后面附带上次 OOM 摘要与被杀进程
  - `kubectl -n sandbox logs dev -c dev`：daemon 日志里有 `[zone-daemon] ... OOM: zone ...` 行
- 注意：被杀的是**当时 RSS 最大的那个进程**；如果被杀的是某个 `exec` 本身，该 exec 返回码为 137（`128+9`）。文件属于该 zone（uid），不会影响其他 zone。

也可以全局设置默认值（`/root/zones/config.env` 或环境变量）：
`ZONE_MEMORY_MAX=16g`、`ZONE_CPU_MAX=2`、`ZONE_PIDS_MAX=512`。不设置 = 不限；
已存在的 zone 若未单独设置限制（值为 0），启动时会继承这些默认值。
**说明**：这是软限制——内存每 100ms 采样一次（两次采样间可能短暂超限；`exec` 的短命进程靠 `ru_maxrss` 峰值检查覆盖），RSS 会重复计入共享页；
被杀的 `exec` 返回码为 137。真正的内核级硬限制仍需 cgroup v2 可写（需要特权或集群侧委托）。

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
zonectl add my-app --mem 16g --cpu 2 --pids 512   # 带资源软限制
zonectl limits                   # 查看所有 zone 的软限制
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
├── tmp/                  TMPDIR（Landlock 下 /tmp 不可写）
├── logs/                 服务日志
├── service/<name>/run    runit 服务脚本（runsvdir 自动发现）
└── .nix-profile -> .local/state/nix/profiles/profile

/root/zones/
├── bin/zone-daemon       单一二进制（软链 zonectl / clean-restart）
├── config.env            部署私有配置（不入库：ZONE_DOMAIN / ZONE_SANDBOX_DOMAINS / ZONE_PROXY ...）
└── run/                  holder.pid / zone.sock / zones.json（名字↔ID 注册表）
```

## 源码结构

| 文件 | 作用 |
|---|---|
| `go/main.go` | 入口、parent 进程（holder 启动、uplink veth、SNAT、pod :80 代理、resolv.conf） |
| `go/config.go` | 配置加载（`config.env`：`ZONE_DOMAIN`、sandbox 域名、代理、opencode 上游） |
| `go/daemon.go` | holder 进程：br0/veth/netns 管理、zone 目录、服务、Unix socket API、DNS/网关启动 |
| `go/netns.go` | 无 keeper 的 netns 创建（`__mknetns` + SCM_RIGHTS fd 回传） |
| `go/exec.go` | `__zone-exec`：setns → setuid/gid → ambient CAP_NET_BIND_SERVICE → Landlock → exec |
| `go/nft.go` | nftables SNAT + FORWARD 规则（holder 与 pod netns） |
| `go/dns.go` | 内置 DNS 服务器（仅注册的 `<name>.<domain>` / `<name>` → 网关；私有域未注册 NXDOMAIN） |
| `go/proxy.go` | 内置两个 HTTP 反向代理（pod 前置 + 网关；按名字查注册表路由，拒绝 IP Host） |
| `go/limits.go` | 软限制：RSS 监控 + 整 zone OOM、CPU SIGSTOP/SIGCONT 节流、大小解析 |
| `go/client.go` | `zonectl` 客户端 + PTY enter + restart |
| `go/go.mod` / `go/go.sum` | 依赖：netlink / netns / miekg/dns / nftables / creack/pty / x/sys |
| `files/entrypoint.sh` | 容器入口：同步种子、修 `/etc/nix/nix.conf`、建 `/lib64` loader、exec runsvdir |
| `files/service/*/run` | runit 服务：keepalive / nix-daemon / zone-network |
| `Containerfile` | 构建镜像（nixos/nix + runit + 编译出的 zone-daemon） |
| `deploy/sandbox-dev.yaml` | k8s 部署参考 |
