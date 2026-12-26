# easy-agent-zones
#
# 100 个互相隔离的 "zone"（文件 / 网络 / nix 包 / 常驻服务），由单 pod 内一个
# Go 二进制 zone-daemon 管理（all-in-one：网络、DNS、HTTP 网关/前置代理、exec、
# 服务管理都在同一进程里实现，不再需要 python/dnsmasq/caddy/iptables 等）。
#
# 结构：
#   runsvdir (PID 1)
#     ├── keepalive         sleep infinity
#     ├── nix-daemon        nix-daemon --daemon（共享 /nix/store，各 zone 独立 profile）
#     └── zone-network      zone-daemon up 100
#                             ├── parent（pod netns）：uplink veth、SNAT、pod :80 代理、resolv.conf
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
#   - 包管理：nix profile 装在各自 $HOME，/nix/store 共享只读
#
# 构建：
#   podman build -t easy-agent-zones:latest -f Containerfile .
#   （或 buildah / kaniko；如构建环境需要 HTTP 代理，用 --build-arg http_proxy=... 传入）
#
# 运行要求（见 deploy/sandbox-dev.yaml）：
#   - capabilities: NET_ADMIN, NET_RAW
#   - 可选：runtimeClassName: nvidia、squat.ai/kvm、squat.ai/tun
#   - 持久化：PVC 挂 /nix、/root、/etc/service、/home（subPath 共享同一块 PVC）

FROM nixos/nix:latest

ARG http_proxy=
ARG https_proxy=
ARG no_proxy=localhost,127.0.0.1,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,.svc,.svc.cluster.local
ENV http_proxy=${http_proxy} \
    https_proxy=${https_proxy} \
    no_proxy=${no_proxy} \
    NIX_CONFIG="experimental-features = nix-command flakes"

# nix 用户配置：USTC 镜像 + nixpkgs 26.11 稳定版
RUN mkdir -p /root/.config/nix && \
    printf 'experimental-features = nix-command flakes\nsubstituters = https://mirrors.ustc.edu.cn/nix-channels/store https://cache.nixos.org\ntrusted-public-keys = cache.nixos.org-1:6NCHdD59X431o0gWypbMrAURkbJ16ZPMQFGspcDShjY=\n' > /root/.config/nix/nix.conf && \
    printf '{\n  "flakes": [\n    {\n      "from": {"type": "indirect", "id": "nixpkgs"},\n      "to": {"type": "tarball", "url": "https://mirrors.ustc.edu.cn/nix-channels/nixpkgs-26.11/nixexprs.tar.zst"}\n    }\n  ],\n  "version": 2\n}\n' > /root/.config/nix/registry.json

# 运行期只保留 zone 基础设施需要的工具：
#   runit      runsvdir / runsv / sv（PID 1 + 每 zone 服务管理）
# 其余能力（bridge/veth、nftables、DNS、两个 HTTP 代理、exec/Landlock、控制接口）
# 全部由 Go 二进制 zone-daemon 内置实现。
RUN set -e; \
    export PATH=/nix/var/nix/profiles/default/bin:$PATH; \
    P=/nix/var/nix/profiles/zones; \
    nix profile add --no-warn-dirty --profile "$P" --priority 10 nixpkgs#runit; \
    ls -la /nix/var/nix/profiles/zones/bin/runsvdir \
           /nix/var/nix/profiles/zones/bin/runsv

# ---- 编译 Go 版 zone-daemon（go 只在构建期临时使用，不进入运行期 profile）----
COPY go/ /build/go/
RUN set -e; \
    export PATH=/nix/var/nix/profiles/default/bin:$PATH; \
    nix shell nixpkgs#go -c sh -c 'cd /build/go && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /opt/zones/zone-daemon .'; \
    chmod +x /opt/zones/zone-daemon; \
    ls -la /opt/zones/zone-daemon

# ---- runit 服务定义与启动脚本 ----
COPY files/service/ /opt/zones/service/
COPY files/entrypoint.sh /usr/local/bin/entrypoint.sh
RUN chmod +x /opt/zones/service/*/run /usr/local/bin/entrypoint.sh

# 构建期代理去掉（运行期按需在 shell 里 export）
ENV http_proxy= https_proxy=

WORKDIR /root
ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
