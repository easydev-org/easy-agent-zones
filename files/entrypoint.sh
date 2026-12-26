#!/bin/sh
set -e
export PATH=/root/.nix-profile/bin:/nix/var/nix/profiles/zones/bin:/nix/var/nix/profiles/default/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

# 1. /root/zones（PVC 上）：同步镜像内的 zone-daemon 种子（总是覆盖，保证升级生效）
mkdir -p /root/zones/bin /root/zones/run
cp -a /opt/zones/zone-daemon /root/zones/bin/zone-daemon
chmod +x /root/zones/bin/zone-daemon
# 兼容入口：zonectl / clean-restart 都指向同一个二进制
ln -sfn zone-daemon /root/zones/bin/zonectl
ln -sfn zone-daemon /root/zones/bin/clean-restart
rm -rf /root/zones/bin/__pycache__ 2>/dev/null || true

chmod 755 /root 2>/dev/null || true

# 2. /etc/service（可能被 PVC 覆盖）：补齐 runit 服务定义
#    zone-network 总是覆盖（启动命令可能随版本变化）；sandbox-caddy 已并入 zone-daemon
for svc in keepalive nix-daemon zone-network; do
  if [ ! -x "/etc/service/$svc/run" ] || [ "$svc" = "zone-network" ]; then
    mkdir -p "/etc/service/$svc"
    cp -a "/opt/zones/service/$svc/run" "/etc/service/$svc/run"
    chmod +x "/etc/service/$svc/run"
  fi
done
# 旧的独立 caddy 服务：HTTP 代理已内置进 zone-daemon，删掉避免端口冲突
if [ -d /etc/service/sandbox-caddy ]; then
  rm -rf /etc/service/sandbox-caddy
fi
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

# 5. /root/.bashrc 里补 PATH（如果还没有）
if [ -f /root/.bashrc ] && ! grep -q 'nix-profile/bin' /root/.bashrc 2>/dev/null; then
  cat >> /root/.bashrc <<'RC'
export PATH=/nix/var/nix/profiles/zones/bin:/nix/var/nix/profiles/default/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
export LD_LIBRARY_PATH="/usr/lib/x86_64-linux-gnu${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}"
RC
fi

# 6. 部署配置：/root/zones/config.env 可选（ZONE_SANDBOX_DOMAINS、ZONE_PROXY 等），
#    zone-daemon 启动时读取；nginx/nix-daemon 代理也可从该文件导入。
if [ -f /root/zones/config.env ]; then
  set -a
  # shellcheck disable=SC1090
  . /root/zones/config.env
  set +a
fi

# runsvdir lives in the zones profile (runit) or the default profile (older images)
if [ -x /nix/var/nix/profiles/zones/bin/runsvdir ]; then
  exec /nix/var/nix/profiles/zones/bin/runsvdir -P /etc/service
fi
exec /nix/var/nix/profiles/default/bin/runsvdir -P /etc/service
