#!/bin/sh
set -e
export PATH=/root/.nix-profile/bin:/nix/var/nix/profiles/zones/bin:/nix/var/nix/profiles/default/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

# 1. /root/zones（PVC 上）：缺什么补什么（种子在镜像 /opt/zones）
mkdir -p /root/zones/bin /root/zones/caddy /root/zones/run /root/zones/dns
for f in zone-daemon.py zone-holder.sh zonectl zone-exec clean-restart.py clean-restart.sh; do
  [ -e "/root/zones/bin/$f" ] || cp -a "/opt/zones/$f" "/root/zones/bin/$f"
done
for f in Caddyfile gateway.Caddyfile; do
  [ -e "/root/zones/caddy/$f" ] || cp -a "/opt/zones/caddy/$f" "/root/zones/caddy/$f"
done
chmod +x /root/zones/bin/* 2>/dev/null || true

# 2. /etc/service（可能被 PVC 覆盖）：补齐 runit 服务定义
for svc in keepalive nix-daemon zone-network sandbox-caddy; do
  if [ ! -x "/etc/service/$svc/run" ]; then
    mkdir -p "/etc/service/$svc"
    cp -a "/opt/zones/service/$svc/run" "/etc/service/$svc/run"
    chmod +x "/etc/service/$svc/run"
  fi
done
# 清理上次运行残留的 supervise 状态（容器重启后 pid 会复用）
rm -rf /etc/service/*/supervise 2>/dev/null || true

# 3. /etc/nix/nix.conf（镜像里是只读软链）：nix-daemon 需要 allowed-users 等
mkdir -p /etc/nix
if [ -L /etc/nix/nix.conf ] || [ ! -f /etc/nix/nix.conf ]; then
  rm -f /etc/nix/nix.conf
  cat > /etc/nix/nix.conf <<'CONF'
build-users-group = nixbld
sandbox = false
trusted-public-keys = cache.nixos.org-1:6NCHdD59X431o0gWypbMrAURkbJ16ZPMQFGspcDShjY=
experimental-features = nix-command flakes
substituters = https://mirrors.ustc.edu.cn/nix-channels/store https://cache.nixos.org
allowed-users = *
trusted-users = root
CONF
fi

# 4. /lib64 loader（宿主二进制如 nvidia-smi 需要）
mkdir -p /lib64
LD=$(ls /nix/store/*-glibc-*/lib/ld-linux-x86-64.so.2 2>/dev/null | head -1)
[ -n "$LD" ] && ln -sfn "$LD" /lib64/ld-linux-x86-64.so.2

# 5. /root/.bashrc 里补 PATH / 代理（如果还没有）
if [ -f /root/.bashrc ] && ! grep -q 'nix-profile/bin' /root/.bashrc 2>/dev/null; then
  cat >> /root/.bashrc <<'RC'
export PATH="$HOME/.nix-profile/bin:$HOME/bin:/nix/var/nix/profiles/zones/bin:/nix/var/nix/profiles/default/bin:$PATH"
export LD_LIBRARY_PATH="/usr/lib/x86_64-linux-gnu${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}"
export http_proxy="${http_proxy:-http://proxy.example:7890}"
export https_proxy="${https_proxy:-http://proxy.example:7890}"
export no_proxy="${no_proxy:-localhost,127.0.0.1,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,.svc,.svc.cluster.local}"
RC
fi

exec /nix/var/nix/profiles/default/bin/runsvdir -P /etc/service
