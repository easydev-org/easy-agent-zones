#!/bin/sh
# zone-holder: pod 启动时运行。创建 userns+netns holder，并在其中启动 zone-daemon。
# 同时在 pod netns 里创建 uplink veth，并把它移入 holder netns，让 zone 能出网/访问集群 DNS。
export PATH=/root/.nix-profile/bin:/nix/var/nix/profiles/zones/bin:/nix/var/nix/profiles/default/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
ZONES_ROOT=/root/zones
RUN_DIR=$ZONES_ROOT/run
BIN_DIR=$ZONES_ROOT/bin
COUNT=${1:-100}
HOLDER_PIDFILE=$RUN_DIR/holder.pid
UPLINK_POD=up-pod
UPLINK_HOLDER=up-holder
POD_UPLINK_IP=10.201.0.254
BRIDGE_MASK=16

log() { echo "[zone-holder] $*"; }

mkdir -p "$RUN_DIR" "$ZONES_ROOT/dns"

# 扫描 /proc 找正在运行的 zone-daemon.py（不依赖 pid 文件，避免被清理后误判）
find_daemon() {
  for p in /proc/[0-9]*; do
    cmd=$(tr '\0' ' ' < "$p/cmdline" 2>/dev/null) || continue
    case "$cmd" in *"zone-daemon.py"*) echo "${p#/proc/}"; return;; esac
  done
}

# 幂等：如果已有 zone-daemon 在跑，直接等待退出
EXIST=$(find_daemon)
if [ -n "$EXIST" ]; then
  log "zone-daemon already running pid=$EXIST; waiting"
  echo "$EXIST" > "$HOLDER_PIDFILE"
  while [ -n "$(find_daemon)" ]; do sleep 5; done
  exit 1
fi
# 清理上一次容器生命周期遗留的 pid 文件（容器重启后 PID 会复用，必须清掉）
rm -f "$RUN_DIR"/holder.pid "$RUN_DIR"/dnsmasq.pid "$RUN_DIR"/zone.sock 2>/dev/null

# 清理旧的 uplink
ip link del "$UPLINK_POD" 2>/dev/null || true

# 启动 holder（userns + netns），在里面等 uplink 出现后启动 daemon
nohup unshare --user \
  --map-users=0:0:1 --map-users=1:20001:100 \
  --map-groups=0:0:1 --map-groups=1:20001:100 \
  --net --fork -- sh -c '
    echo $$ > "'"$HOLDER_PIDFILE"'"
    # 等 uplink 设备被 pod root 移入
    i=0
    while ! ip link show up-holder >/dev/null 2>&1 && [ $i -lt 100 ]; do sleep 0.1; i=$((i+1)); done
    exec python3 "'"$BIN_DIR"'/zone-daemon.py" "'"$COUNT"'"
  ' > "$RUN_DIR/holder.log" 2>&1 &

# 等 holder 起来（holder.pid 里是 sh 子进程 pid；daemon 是 exec 后的同 pid，但 unshare --fork 下 sh 是子进程）
i=0
while [ ! -s "$HOLDER_PIDFILE" ] && [ $i -lt 100 ]; do sleep 0.1; i=$((i+1)); done
HP=$(cat "$HOLDER_PIDFILE" 2>/dev/null)
if [ -z "$HP" ]; then log "holder failed to start"; exit 1; fi
log "holder pid=$HP"

# 建 uplink veth：up-pod 留 pod netns，up-holder 移入 holder netns
ip link add "$UPLINK_POD" type veth peer name "$UPLINK_HOLDER" || { log "veth create failed"; exit 1; }
ip addr add "$POD_UPLINK_IP/$BRIDGE_MASK" dev "$UPLINK_POD"
ip link set "$UPLINK_POD" up
ip link set "$UPLINK_HOLDER" netns "$HP" || { log "move uplink failed"; exit 1; }
log "uplink moved into holder netns"

# pod netns 里做 SNAT，让 10.200.0.0/16 能通过 eth0 出去
WAN=""
for tok in $(ip route get 172.18.0.10 2>/dev/null); do
  if [ "$prev" = "dev" ]; then WAN="$tok"; break; fi
  prev="$tok"
done
[ -z "$WAN" ] && WAN=eth0
iptables -t nat -C POSTROUTING -s 10.201.0.0/16 -o "$WAN" -j MASQUERADE 2>/dev/null || \
  iptables -t nat -A POSTROUTING -s 10.201.0.0/16 -o "$WAN" -j MASQUERADE
iptables -C FORWARD -s 10.201.0.0/16 -j ACCEPT 2>/dev/null || iptables -A FORWARD -s 10.201.0.0/16 -j ACCEPT
iptables -C FORWARD -d 10.201.0.0/16 -j ACCEPT 2>/dev/null || iptables -A FORWARD -d 10.201.0.0/16 -j ACCEPT
iptables -C FORWARD -s 10.200.0.0/16 -j ACCEPT 2>/dev/null || iptables -A FORWARD -s 10.200.0.0/16 -j ACCEPT
iptables -C FORWARD -d 10.200.0.0/16 -j ACCEPT 2>/dev/null || iptables -A FORWARD -d 10.200.0.0/16 -j ACCEPT
log "pod netns SNAT via $WAN configured"

# 等 daemon socket 就绪
i=0
while [ ! -S "$RUN_DIR/zone.sock" ] && [ $i -lt 600 ]; do sleep 0.1; i=$((i+1)); done
if [ -S "$RUN_DIR/zone.sock" ]; then
  log "zone-daemon socket ready"
  # 等 uplink 对端 10.201.0.2 起来后，再加 pod 到 10.200.0.0/16 的路由
  i=0
  while ! ip route replace 10.200.0.0/16 via 10.201.0.2 dev "$UPLINK_POD" 2>/dev/null && [ $i -lt 50 ]; do sleep 0.1; i=$((i+1)); done
  # 让 pod 和 zone 都用 dnsmasq（10.200.0.1）解析：zone 名 + 外部域名
  cp /etc/resolv.conf /tmp/resolv.conf.orig 2>/dev/null || true
  cat > /etc/resolv.conf <<'RESOLV'
search sandbox.svc.cluster.local svc.cluster.local cluster.local
nameserver 10.200.0.1
options ndots:5
RESOLV
  log "resolv.conf -> 10.200.0.1"
else
  log "zone-daemon socket not ready after wait; see $RUN_DIR/holder.log"
fi

# 常驻：如果 holder 退出则整体退出，让 runit 重启
wait
