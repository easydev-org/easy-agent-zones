# easy-agent-zones
#
# 100 个互相隔离的 "zone"（文件 / 网络 / nix 包 / 常驻服务），由单 pod 内一个
# zone-daemon 管理。基于 nixos/nix 镜像，工具全部由 nix 提供（不依赖 apt）。
#
# 结构：
#   runsvdir (PID 1)
#     ├── keepalive             sleep infinity
#     ├── nix-daemon            nix-daemon --daemon（共享 /nix/store，各 zone 独立 profile）
#     ├── sandbox-caddy         Host *.sandbox.<domain> -> 网关 10.200.0.1:80
#     └── zone-network          zone-holder.sh -> userns+netns holder -> zone-daemon.py
#                                 ├── br0 10.200.0.1/16 + gateway caddy (:80)
#                                 ├── 100 × netns keeper (unshare -n) + veth eN 10.200.N.2/16
#                                 ├── dnsmasq 10.200.0.1:53（*.zonelocal -> 10.200.0.1）
#                                 └── 每 zone 一个 runsvdir（仅当 service/ 下有服务）
#
# 隔离：
#   - 文件：uid 1..100（外层 20001..20100）+ Landlock（读全放行，写只允许 /home/zoneNNN）
#   - 网络：独立 netns；iptables 只允许访问网关 10.200.0.1，禁止直连其他 zone IP
#   - 包管理：nix profile 装在各自 $HOME，/nix/store 共享只读
#   - 服务：每 zone runsvdir -P /home/zoneNNN/service
#
# 构建：
#   podman build -t easy-agent-zones:latest -f Containerfile .
#   （或 buildah / kaniko；构建期默认走 XXXXX 代理，可用 --build-arg 覆盖）
#
# 运行要求（见 deploy/sandbox-dev.yaml）：
#   - capabilities: NET_ADMIN, NET_RAW
#   - 可选：runtimeClassName: nvidia、squat.ai/kvm、squat.ai/tun
#   - 持久化：PVC 挂 /nix、/root、/etc/service、/home（subPath 共享同一块 PVC）

FROM nixos/nix:latest

ARG http_proxy=http://proxy.example:7890
ARG https_proxy=http://proxy.example:7890
ENV http_proxy=${http_proxy} \
    https_proxy=${https_proxy} \
    no_proxy=localhost,127.0.0.1,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,.svc,.svc.cluster.local \
    NIX_CONFIG="experimental-features = nix-command flakes"

# nix 用户配置：USTC 镜像 + nixpkgs 26.11 稳定版
RUN mkdir -p /root/.config/nix && \
    printf 'experimental-features = nix-command flakes\nsubstituters = https://mirrors.ustc.edu.cn/nix-channels/store https://cache.nixos.org\ntrusted-public-keys = cache.nixos.org-1:6NCHdD59X431o0gWypbMrAURkbJ16ZPMQFGspcDShjY=\n' > /root/.config/nix/nix.conf && \
    printf '{\n  "flakes": [\n    {\n      "from": {"type": "indirect", "id": "nixpkgs"},\n      "to": {"type": "tarball", "url": "https://mirrors.ustc.edu.cn/nix-channels/nixpkgs-26.11/nixexprs.tar.zst"}\n    }\n  ],\n  "version": 2\n}\n' > /root/.config/nix/registry.json

# 最小工具集：只装 zone 基础设施需要的（其余开发工具由 zone 内用户用 nix 自己装）
#   runit      runsvdir / runsv / sv
#   python3    zone-daemon.py / zonectl / clean-restart.py
#   util-linux unshare / nsenter
#   iproute2   ip（bridge / veth / netns）
#   iptables   zone 间隔离规则 + SNAT
#   dnsmasq    *.zonelocal 解析
#   caddy      pod 内转发 + 网关
RUN set -e; \
    export PATH=/nix/var/nix/profiles/default/bin:$PATH; \
    P=/nix/var/nix/profiles/zones; \
    nix profile add --no-warn-dirty --profile "$P" --priority 10 nixpkgs#runit; \
    prio=11; \
    for pkg in python3 util-linux iproute2 iptables dnsmasq caddy; do \
      nix profile add --no-warn-dirty --profile "$P" --priority $prio "nixpkgs#$pkg" || exit 1; \
      prio=$((prio + 1)); \
    done; \
    ls -la /nix/var/nix/profiles/zones/bin/runsvdir \
           /nix/var/nix/profiles/zones/bin/caddy \
           /nix/var/nix/profiles/zones/bin/unshare \
           /nix/var/nix/profiles/zones/bin/nsenter \
           /nix/var/nix/profiles/zones/bin/ip \
           /nix/var/nix/profiles/zones/bin/iptables \
           /nix/var/nix/profiles/zones/bin/dnsmasq \
           /nix/var/nix/profiles/zones/bin/python3

# 让默认 profile 的 PATH 包含 zones profile 的 bin（用 .profile / entrypoint 加）
RUN printf 'export PATH="/nix/var/nix/profiles/zones/bin:$PATH"\n' > /root/.zones-path.sh

# zone 基础设施种子（运行期 entrypoint 会同步到 PVC /root/zones 和 /etc/service）
COPY files/zone-daemon.py    /opt/zones/zone-daemon.py
COPY files/zone-holder.sh    /opt/zones/zone-holder.sh
COPY files/zonectl           /opt/zones/zonectl
COPY files/zone-exec.c       /opt/zones/zone-exec.c
COPY files/clean-restart.py  /opt/zones/clean-restart.py
COPY files/clean-restart.sh  /opt/zones/clean-restart.sh
COPY files/caddy/Caddyfile         /opt/zones/caddy/Caddyfile
COPY files/caddy/gateway.Caddyfile /opt/zones/caddy/gateway.Caddyfile
COPY files/service/          /opt/zones/service/
COPY files/entrypoint.sh     /usr/local/bin/entrypoint.sh

# 编译 zone-exec：gcc 只在构建期临时用（nix shell），不留在 profile
RUN set -e; \
    export PATH=/nix/var/nix/profiles/zones/bin:/nix/var/nix/profiles/default/bin:$PATH; \
    nix shell nixpkgs#gcc -c sh -c 'gcc -O2 -o /opt/zones/zone-exec /opt/zones/zone-exec.c'; \
    chmod +x /opt/zones/zone-exec /opt/zones/zone-daemon.py /opt/zones/zone-holder.sh \
             /opt/zones/zonectl /opt/zones/clean-restart.py /opt/zones/clean-restart.sh \
             /opt/zones/service/*/run /usr/local/bin/entrypoint.sh

# 构建期代理去掉（运行期按需在 shell 里 export）
ENV http_proxy= https_proxy=

WORKDIR /root
ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
