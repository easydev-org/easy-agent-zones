# easy-agent-zones

在**单个 sandbox pod** 内提供 100 个互相隔离的「zone」（`/home/zone001` … `/home/zone100`），
每个 zone 拥有：

- **独立文件边界**：只能写自己的 `/home/zoneNNN`，可读其他 zone（只读）；由 **Landlock** + uid 强制
- **独立网络**：独立 netns（127.0.0.1 只访问自己、端口互不冲突），**不能直连其他 zone IP**，
  只能通过 `*.zonelocal` 域名经网关（10.200.0.1:80）访问
- **常驻服务**：每个 zone 一个 `runsvdir -P /home/zoneNNN/service`，进程退出自动重启
- **独立 nix profile**：`nix profile add` 装到各自 `$HOME`，`/nix/store` 共享只读
- **基础镜像只装 zone 基础设施所需**（runit / python3 / util-linux / iproute2 / iptables / dnsmasq / caddy），
  开发工具（qemu、gcc、git 等）由 zone 内用户按需 `nix profile add`
- **常驻服务**：每个 zone 一个 `runsvdir -P /home/zoneNNN/service`，进程退出自动重启

## 架构

```
runsvdir (PID 1)
├── keepalive            sleep infinity
├── nix-daemon           nix-daemon --daemon
├── sandbox-caddy        按 Host 把 *.sandbox.<domain> 转发到网关 10.200.0.1:80
└── zone-network         zone-holder.sh → userns+netns holder → zone-daemon.py
                            ├── br0 10.200.0.1/16 + gateway caddy (:80)
                            ├── 100 × netns keeper (unshare -n) + veth eN 10.200.N.2/16
                            ├── dnsmasq 10.200.0.1:53 (*.zonelocal → 10.200.0.1)
                            └── 每 zone 一个 runsvdir（仅当 service/ 下有服务）
```

### 网络访问规则

| 从 zone 内访问 | 结果 |
|---|---|
| `127.0.0.1:<port>` | 自己 zone 的服务（loopback 独立） |
| `10.200.0.1:53` | 网关 DNS（`zoneNNN.zonelocal` → `10.200.0.1`） |
| `10.200.0.1:80` + `Host: 8080--zone002.zonelocal` | 经网关访问 zone-002 的 8080 |
| 直连 `10.200.2.2:8080`（其他 zone IP） | ❌ 被 iptables REJECT |
| 访问 `172.18.x.x` / 外网 | 经 uplink + NAT 出网 |

## 构建

```bash
podman build -t easy-agent-zones:latest -f Containerfile .
# 或
buildah bud -t easy-agent-zones:latest -f Containerfile .
# 构建期代理可覆盖：
podman build --build-arg http_proxy=http://proxy.example:7890 \
             --build-arg https_proxy=http://proxy.example:7890 \
             -t easy-agent-zones:latest -f Containerfile .
```

## 运行（k8s）

见 `deploy/sandbox-dev.yaml`：一个 PVC（subPath 挂 `/nix`、`/root`、`/etc/service`、`/home`）+ 一个 pod。
首次启动时 `seed-nix` initContainer 把镜像里的 `/nix` 拷到 PVC（否则 `entrypoint.sh` 会在 PVC 空时补 `/root/zones` 等种子）。

要点：
- `capabilities: add [NET_ADMIN, NET_RAW]`（建 bridge/veth/iptables）
- 可选 `runtimeClassName: nvidia`、`squat.ai/kvm`、`squat.ai/tun`
- 域名入口：
  - `infra/caddy`：`*.sandbox.example.com` → `dev.sandbox.svc.cluster.local:80`（Host 保留）
  - `infra/wg-edge`：`*.sandbox.example.org` → `dev.sandbox.svc.cluster.local:80`
  - pod 内 `sandbox-caddy`：`<port>--zoneNNN.sandbox.<...>` → 网关 `10.200.0.1:80`，Host 重写为 `<port>--zoneNNN.zonelocal`

## 使用

```bash
# 状态
zonectl status
# 进入 zone（PTY 交互 shell，cwd=/home/zone001，uid=1，独立 netns，Landlock 生效）
zonectl enter 1
# 非交互执行
zonectl exec 1 -- bash -lc 'ls /home; cat /home/zone002/.bashrc'
# 常驻服务
zonectl svc add 2 web -- python3 /home/zone002/srv.py
zonectl svc ls 2
zonectl svc logs 2 web
zonectl svc restart|stop|start|enable|disable 2 web
zonectl svc del 2 web
# 重启 zone 网络（清理 + 重建）
/root/zones/bin/clean-restart.py
```

### 目录布局（PVC）

```
/home/zoneNNN/            ← zone 真实目录（属主外层 20000+N）
├── .bashrc .profile
├── tmp/                  TMPDIR（Landlock 下 /tmp 不可写）
├── logs/                 服务日志
├── service/<name>/run    runit 服务脚本（runsvdir 自动发现）
└── .nix-profile -> .local/state/nix/profiles/profile

/root/zones/
├── bin/                  zone-daemon.py zone-holder.sh zonectl zone-exec clean-restart.py
├── caddy/                Caddyfile（pod 内） gateway.Caddyfile（网关）
├── run/                  pid / sock / log
└── dns/                  dnsmasq.conf
```

## 文件说明

| 文件 | 作用 |
|---|---|
| `files/zone-exec.c` | C 工具：进入 zone netns → 降权 uid → 保留 `CAP_NET_BIND_SERVICE`（ambient）→ Landlock（读全放行，写只允许 zone 目录）→ chdir → exec |
| `files/zone-daemon.py` | 运行在 holder userns+netns：建 br0/uplink/100 netns/dnsmasq/gateway caddy，Unix socket 提供 exec/enter/svc_* 命令 |
| `files/zone-holder.sh` | runit 服务入口：起 userns+netns holder，建 uplink veth 并移入，配 pod SNAT，把 `/etc/resolv.conf` 指向网关 |
| `files/zonectl` | 客户端：ping/status/add/exec/enter/svc |
| `files/caddy/Caddyfile` | pod 内 caddy：`*.sandbox.<domain>` → 网关（Host 重写为 `*.zonelocal`），`opencode.*` → 127.0.0.1:4096 |
| `files/caddy/gateway.Caddyfile` | 网关 caddy（10.200.0.1:80）：`<port>--zoneNNN.zonelocal` → `10.200.N.2:<port>` |
| `files/clean-restart.py` | 精确清理 zone 进程（按 argv）并重启 zone-network |

## 说明 / 已知限制

- 100 个 zone 的 netns keeper 常驻（每个 `unshare -n` + `sleep infinity`，约 2 个进程/zone）
- 每个有服务的 zone 额外一个 `runsvdir` + 每服务一个 `runsv`
- zone 内 `/tmp` 不可写（Landlock），必须用 `$HOME/tmp`（已设 `TMPDIR`）
- 网关只能通过域名访问（`*.zonelocal`）；zone 之间不能直连 IP
- 需要容器有 `NET_ADMIN`/`NET_RAW` 能力（无 SYS_ADMIN 也可以，Landlock 不需要特权）
