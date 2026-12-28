#!/bin/sh
set -e
export PATH=/opt/zones/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

# 1. /root/zones（PVC 上）：同步镜像内的 zone-daemon 种子（总是覆盖，保证升级生效）
mkdir -p /root/zones/bin /root/zones/run
cp -a /opt/zones/zone-daemon /root/zones/bin/zone-daemon
chmod +x /root/zones/bin/zone-daemon
# 兼容入口：zonectl / clean-restart 都指向同一个二进制
ln -sfn zone-daemon /root/zones/bin/zonectl
ln -sfn zone-daemon /root/zones/bin/clean-restart
rm -rf /root/zones/bin/__pycache__ 2>/dev/null || true

chmod 755 /root 2>/dev/null || true

# 1b. /usr 来自 PVC 时，确保 apt 包装脚本存在（镜像种子 /opt/zones/bin）
for t in apt-get apt apt-cache; do
  if [ -x "/usr/bin/$t" ] && [ ! -e "/usr/bin/.zone-apt-wrappers" ]; then
    cp -a "/opt/zones/bin/$t" "/usr/bin/$t"
  fi
done
[ -d /usr/bin ] && touch /usr/bin/.zone-apt-wrappers 2>/dev/null || true

# 2. /etc/service（可能被 PVC 覆盖）：补齐 runit 服务定义
#    zone-network 总是覆盖（启动命令可能随版本变化）
for svc in keepalive zone-network; do
  if [ ! -x "/etc/service/$svc/run" ] || [ "$svc" = "zone-network" ]; then
    mkdir -p "/etc/service/$svc"
    cp -a "/opt/zones/service/$svc/run" "/etc/service/$svc/run"
    chmod +x "/etc/service/$svc/run"
  fi
done
# 旧服务：caddy 已并入 zone-daemon；nix-daemon 在 Ubuntu 镜像中不再需要
rm -rf /etc/service/sandbox-caddy /etc/service/nix-daemon
# 清理上次运行残留的 supervise 状态（容器重启后 pid 会复用）
rm -rf /etc/service/*/supervise 2>/dev/null || true

# 3. 动态链接缓存：PVC 上的 /usr 可能装了新库
ldconfig 2>/dev/null || true

# 4. /root/.bashrc 里补 PATH（如果还没有）
if [ -f /root/.bashrc ] && ! grep -q '/opt/zones/bin' /root/.bashrc 2>/dev/null; then
  cat >> /root/.bashrc <<'RC'
export PATH=/opt/zones/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
RC
fi

# 5. 部署配置：/root/zones/config.env 可选（ZONE_SANDBOX_DOMAINS、ZONE_PROXY 等），
#    zone-daemon 启动时读取；apt 助手也会读取其中的 ZONE_PROXY。
if [ -f /root/zones/config.env ]; then
  set -a
  # shellcheck disable=SC1090
  . /root/zones/config.env
  set +a
fi

# runsvdir lives in /usr/bin (runit package)
exec /usr/bin/runsvdir -P /etc/service
