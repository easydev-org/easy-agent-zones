# easy-agent-zones
#
# 100 个互相隔离的 "zone"（文件 / 网络 / 共享 Ubuntu 包 / 常驻服务），由单 pod
# 内一个 Go 二进制 zone-daemon 管理（all-in-one：网络、DNS、HTTP 网关/前置代理、
# exec、服务管理都在同一进程里实现）。
#
# 结构：
#   runsvdir (PID 1)
#     ├── keepalive         sleep infinity
#     └── zone-network      zone-daemon up 100
#                             ├── parent（pod netns）：apt 共享助手、uplink veth、SNAT、
#                             │   pod :80 代理、:8080 API、resolv.conf
#                             └── holder（userns+netns，re-exec 自己）
#                                   ├── br0 10.200.0.1/16 + 网关 HTTP :80 + DNS :53
#                                   ├── 100 × netns（fd 持有，无 keeper 进程）+ veth eN 10.200.N.2/16
#                                   ├── bridge port isolation（zone 间不能直连，只能经网关）
#                                   ├── 每 zone runsvdir（仅当 service/ 下有服务）
#                                   └── Unix socket /root/zones/run/zone.sock
#
# 隔离：
#   - 文件：uid 1..100（外层 20001..20100）+ Landlock（读全放行，写只允许 /home/zoneNNN）
#   - 网络：独立 netns；bridge port isolation 禁止 zone 间直连，只能经 *.zonelocal 域名走网关
#   - 包管理：所有 zone 共享 pod 的 Ubuntu 26.04 根用户态（/usr、/var/lib/dpkg 等在 PVC 上），
#     通过 root 侧 apt 助手执行 apt-get/apt
#
# 构建：
#   podman build -t easy-agent-zones:latest -f Containerfile .
#   CI 上由 GitHub Actions（.github/workflows/image.yml）自动构建并推送到
#   ghcr.io/easydev-org/easy-agent-zones:latest
#
# 运行要求（见 deploy/sandbox-dev.yaml）：
#   - capabilities: NET_ADMIN, NET_RAW
#   - 可选：runtimeClassName: nvidia、squat.ai/kvm、squat.ai/tun
#   - 持久化：PVC 挂 /usr、/var/lib/dpkg、/var/lib/apt、/var/cache/apt、/etc/apt、
#     /etc/alternatives、/etc/ssl、/root、/etc/service、/home（subPath 共享同一块 PVC）

# ---- build zone-daemon (Go, static) ----
FROM golang:1.26 AS build
WORKDIR /build/go
COPY go/ ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/zone-daemon . \
    && chmod +x /out/zone-daemon

# ---- runtime: Ubuntu 26.04 ----
FROM ubuntu:26.04

ENV DEBIAN_FRONTEND=noninteractive LANG=C.UTF-8

# 运行期只保留 zone 基础设施需要的工具：
#   runit      runsvdir / runsv / sv（PID 1 + 每 zone 服务管理）
#   ripgrep    所有 zone 共享的 rg（grep/glob/fs.find）
#   apt/dpkg   pod 共享的 Ubuntu 包管理（通过 root 侧 apt 助手执行）
#   GL/Vulkan  通用 GLVND + Mesa 用户态库/驱动（无显卡时提供软件渲染；
#              有 NVIDIA 设备时由 NVIDIA runtime 注入 libEGL_nvidia/libGLX_nvidia
#              和 ICD，与这里的 GLVND 分发层配合使用）
RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        ca-certificates \
        runit \
        ripgrep \
        bash \
        coreutils \
        procps \
        iproute2 \
        libegl1 \
        libegl-mesa0 \
        libgles2 \
        libgl1 \
        libgl1-mesa-dri \
        libglx0 \
        libglx-mesa0 \
        libvulkan1 \
        mesa-vulkan-drivers \
        mesa-utils \
        vulkan-tools \
    && rm -rf /var/lib/apt/lists/* \
    && ls -la /usr/bin/runsvdir /usr/bin/runsv /usr/bin/sv /usr/bin/rg

# Default apt sources (Ubuntu 26.04); seed.sh copies them to the PVC on first boot.
COPY files/apt/ubuntu.sources /etc/apt/sources.list.d/ubuntu.sources
RUN rm -f /etc/apt/sources.list

# 编译好的 zone-daemon（go 只在构建期使用，不进入运行期）
COPY --from=build /out/zone-daemon /opt/zones/zone-daemon
RUN chmod +x /opt/zones/zone-daemon

# apt 包装脚本：zone 内调用时转发给 root 侧共享 apt 助手
COPY files/bin/apt-get /opt/zones/bin/apt-get
COPY files/bin/apt /opt/zones/bin/apt
COPY files/bin/apt-cache /opt/zones/bin/apt-cache
RUN chmod +x /opt/zones/bin/apt-get /opt/zones/bin/apt /opt/zones/bin/apt-cache

# ---- runit 服务定义与启动脚本 ----
COPY files/service/ /opt/zones/service/
COPY files/entrypoint.sh /opt/zones/entrypoint.sh
RUN chmod +x /opt/zones/service/*/run /opt/zones/entrypoint.sh

WORKDIR /root
ENTRYPOINT ["/opt/zones/entrypoint.sh"]
