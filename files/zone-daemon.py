#!/usr/bin/env python3
"""
zone-daemon: 运行在 holder userns(+netns) 内，管理所有 zone 的网络、DNS、执行、服务。
- 创建 br0 (10.200.0.1/16)、uplink (up-holder 10.201.0.2/16, default via 10.201.0.254)
- 为每个 zone 创建独立 netns keeper (unshare -n) + veth (eN 10.200.N.2/16)
- 运行 dnsmasq: zone-NNN -> 10.200.N.2, 其他 -> 172.18.0.10
- 每个 zone 一个 runsvdir（如果 service/ 下有服务），管理常驻服务
- 监听 /root/zones/run/zone.sock，接受 ping/status/add/start/exec/svc_* 命令
"""
import os, sys, socket, subprocess, threading, time, json, signal, array, shlex, re

ZONES_ROOT = "/root/zones"
RUN_DIR = os.path.join(ZONES_ROOT, "run")
BIN_DIR = os.path.join(ZONES_ROOT, "bin")
SOCK_PATH = os.path.join(RUN_DIR, "zone.sock")
BRIDGE = "br0"
BRIDGE_IP = "10.200.0.1"
BRIDGE_MASK = "16"
UPLINK_MASK = "16"
UPLINK_DEV = "up-holder"
UPLINK_IP = "10.201.0.2"
POD_UPLINK_IP = "10.201.0.254"
DNS_UPSTREAM = "172.18.0.10"
DEFAULT_COUNT = 100
NAME_RE = re.compile(r"^[a-z0-9][a-z0-9_.-]*$")

LOG_PREFIX = "[zone-daemon]"
CHILDREN = {}

def log(*a):
    print(LOG_PREFIX, *a, flush=True)

def zone_uid(n): return n  # inside userns: uid n -> outer 20000+n
def zone_dir(n): return f"/home/zone{n:03d}"
def zone_service_dir(n): return os.path.join(zone_dir(n), "service")
def zone_logs_dir(n): return os.path.join(zone_dir(n), "logs")
def zone_ip(n): return f"10.200.{n}.2"
def zone_pidfile(n): return f"{RUN_DIR}/zone-{n}.netns.pid"
def zone_runsvdir_pidfile(n): return f"{RUN_DIR}/zone-{n}.runsvdir.pid"

def run(cmd, check=True, capture=False):
    r = subprocess.run(cmd, capture_output=capture, text=True)
    if check and r.returncode != 0:
        raise RuntimeError(f"cmd failed: {cmd}: {r.stderr}")
    return r

def setup_bridge():
    if subprocess.run(["ip", "link", "show", BRIDGE], capture_output=True).returncode == 0:
        return
    log("creating bridge", BRIDGE)
    run(["ip", "link", "add", BRIDGE, "type", "bridge"])
    run(["ip", "addr", "add", f"{BRIDGE_IP}/{BRIDGE_MASK}", "dev", BRIDGE])
    run(["ip", "link", "set", BRIDGE, "up"])

def setup_uplink():
    if subprocess.run(["ip", "link", "show", UPLINK_DEV], capture_output=True).returncode != 0:
        log("WARN: uplink dev not found:", UPLINK_DEV)
        return
    r = subprocess.run(["ip", "addr", "show", UPLINK_DEV], capture_output=True, text=True)
    if UPLINK_IP not in r.stdout:
        run(["ip", "addr", "add", f"{UPLINK_IP}/{UPLINK_MASK}", "dev", UPLINK_DEV])
    run(["ip", "link", "set", UPLINK_DEV, "up"])
    subprocess.run(["ip", "route", "replace", "default", "via", POD_UPLINK_IP, "dev", UPLINK_DEV], capture_output=True)
    subprocess.run(["iptables", "-t", "nat", "-A", "POSTROUTING", "-s", "10.200.0.0/16",
                    "-o", UPLINK_DEV, "-j", "MASQUERADE"], capture_output=True)
    subprocess.run(["iptables", "-t", "nat", "-A", "POSTROUTING", "-s", "10.201.0.0/16",
                    "-o", UPLINK_DEV, "-j", "MASQUERADE"], capture_output=True)
    subprocess.run(["iptables", "-A", "FORWARD", "-i", BRIDGE, "-o", UPLINK_DEV, "-j", "ACCEPT"], capture_output=True)
    subprocess.run(["iptables", "-A", "FORWARD", "-i", UPLINK_DEV, "-o", BRIDGE, "-j", "ACCEPT"], capture_output=True)
    log("uplink configured:", UPLINK_DEV, UPLINK_IP, "-> default via", POD_UPLINK_IP)

def pid_is_zone_keeper(pid, n):
    try:
        os.kill(pid, 0)
        ns = os.readlink(f"/proc/{pid}/ns/net")
        self_ns = os.readlink("/proc/self/ns/net")
        if ns == self_ns:
            return False
        # 必须属于当前 holder 的 userns（旧的 keeper 属于上一个 holder userns，无法重新配置）
        us = os.readlink(f"/proc/{pid}/ns/user")
        self_us = os.readlink("/proc/self/ns/user")
        return us == self_us
    except Exception:
        return False

def find_existing_keeper(n):
    """扫描 /proc，找 cmdline 里带 zone-{n}.netns.pid 的 keeper 进程。"""
    marker = f"zone-{n}.netns.pid"
    for pid in os.listdir("/proc"):
        if not pid.isdigit():
            continue
        try:
            cmd = open(f"/proc/{pid}/cmdline", "rb").read().replace(b"\0", b" ").decode(errors="replace")
        except Exception:
            continue
        if marker in cmd:
            # 可能是 unshare 父进程或 sleep 子进程；优先选与自身 netns 不同的那个
            try:
                if (os.readlink(f"/proc/{pid}/ns/net") != os.readlink("/proc/self/ns/net")
                        and os.readlink(f"/proc/{pid}/ns/user") == os.readlink("/proc/self/ns/user")):
                    return int(pid)
            except Exception:
                pass
    return None

def ensure_zone_netns(n):
    pf = zone_pidfile(n)
    if os.path.exists(pf):
        try:
            pid = int(open(pf).read().strip())
            if pid_is_zone_keeper(pid, n):
                return pid
        except Exception:
            pass
        try: os.unlink(pf)
        except Exception: pass
    # 若已有 keeper 进程但 pidfile 丢了（例如被外部清理），直接认领
    ex = find_existing_keeper(n)
    if ex:
        with open(pf, "w") as f:
            f.write(str(ex))
        return ex
    for attempt in range(2):
        if os.path.exists(pf):
            try: os.unlink(pf)
            except Exception: pass
        p = subprocess.Popen(["unshare", "-n", "--fork", "--", "sh", "-c",
                              f"ip link set lo up; echo $$ > {pf}; exec sleep infinity"],
                             stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        for _ in range(150):
            if os.path.exists(pf) and os.path.getsize(pf) > 0:
                try:
                    return int(open(pf).read().strip())
                except Exception:
                    pass
            time.sleep(0.1)
        try: p.kill()
        except Exception: pass
        time.sleep(0.5)
    raise RuntimeError(f"zone {n} netns keeper failed")

def setup_gateway():
    """在 holder netns 里起一个 Caddy 网关（10.200.0.1:80），按 Host 转发到 zone IP。
    所有 zone 之间的访问只能通过它（zone 内 iptables 禁止直连其它 zone IP）。"""
    pidf = os.path.join(RUN_DIR, "gateway-caddy.pid")
    if os.path.exists(pidf):
        try:
            pid = int(open(pidf).read().strip())
            os.kill(pid, 0)
            cmd = open(f"/proc/{pid}/cmdline", "rb").read().replace(b"\0", b" ").decode(errors="replace")
            if "gateway.Caddyfile" in cmd:
                return pid
        except Exception:
            pass
        try: os.unlink(pidf)
        except Exception: pass
    conf = os.path.join(ZONES_ROOT, "caddy", "gateway.Caddyfile")
    if not os.path.exists(conf):
        log("WARN: gateway Caddyfile missing:", conf)
        return None
    caddy = "/root/.nix-profile/bin/caddy"
    if not os.path.exists(caddy):
        log("WARN: caddy not found:", caddy)
        return None
    logf = open(os.path.join(RUN_DIR, "gateway-caddy.log"), "ab")
    p = subprocess.Popen([caddy, "run", "--config", conf, "--adapter", "caddyfile"],
                         stdin=subprocess.DEVNULL, stdout=logf, stderr=subprocess.STDOUT,
                         start_new_session=True)
    logf.close()
    CHILDREN[p.pid] = p
    with open(pidf, "w") as f:
        f.write(str(p.pid))
    log("gateway caddy started pid=", p.pid)
    return p.pid

def setup_zone_iptables(n, kp):
    """zone 内只允许访问网关 10.200.0.1（DNS 53 + 80/443），禁止直连其它 zone IP。"""
    def ipt(args):
        subprocess.run(["nsenter", "-t", str(kp), "-n", "iptables"] + args, capture_output=True)
    # 幂等：先清 OUTPUT/INPUT
    ipt(["-F", "OUTPUT"]); ipt(["-F", "INPUT"])
    # 允许到网关的所有流量（网关是唯一允许的 zone 间通道：DNS + 80/443 代理 + 回包）
    ipt(["-A", "OUTPUT", "-d", BRIDGE_IP, "-j", "ACCEPT"])
    # 允许访问自己的 IP（本 zone 服务）
    ipt(["-A", "OUTPUT", "-d", f"{zone_ip(n)}/32", "-j", "ACCEPT"])
    # 禁止直连其他 zone 的 IP（10.200.0.0/16 内除网关和自己）
    ipt(["-A", "OUTPUT", "-d", "10.200.0.0/16", "-j", "REJECT", "--reject-with", "icmp-port-unreachable"])
    # 入向只允许来自网关、自己（以及 loopback）
    ipt(["-A", "INPUT", "-s", BRIDGE_IP, "-j", "ACCEPT"])
    ipt(["-A", "INPUT", "-s", f"{zone_ip(n)}/32", "-j", "ACCEPT"])
    ipt(["-A", "INPUT", "-s", "10.200.0.0/16", "-j", "REJECT", "--reject-with", "icmp-port-unreachable"])

def ensure_zone_net(n):
    kp = ensure_zone_netns(n)
    def ns_ip(*args):
        return subprocess.run(["nsenter", "-t", str(kp), "-n", "ip"] + list(args),
                              capture_output=True, text=True)
    r = ns_ip("link", "show", f"e{n}")
    if r.returncode != 0:
        # 清理 holder 里可能残留的 vN
        subprocess.run(["ip", "link", "del", f"v{n}"], capture_output=True)
        run(["ip", "link", "add", f"v{n}", "type", "veth", "peer", "name", f"e{n}"])
        run(["ip", "link", "set", f"v{n}", "master", BRIDGE])
        run(["ip", "link", "set", f"v{n}", "up"])
        run(["ip", "link", "set", f"e{n}", "netns", str(kp)])
        ns_ip("link", "set", f"e{n}", "up")
    else:
        ns_ip("link", "set", f"e{n}", "up")
    a = ns_ip("-o", "-4", "addr", "show", f"e{n}")
    if zone_ip(n) not in (a.stdout or ""):
        ns_ip("addr", "add", f"{zone_ip(n)}/{BRIDGE_MASK}", "dev", f"e{n}")
    rt = ns_ip("route", "show", "default")
    if BRIDGE_IP not in (rt.stdout or ""):
        ns_ip("route", "add", "default", "via", BRIDGE_IP)
    setup_zone_iptables(n, kp)
    return kp

def ensure_zone_links(n):
    """zone 真实目录在 /home/zoneNNN；/root/zones/zone-NNN 为兼容软链。
    若旧数据在 /root/zones/zone-NNN（真实目录），迁移到 /home/zoneNNN。"""
    try:
        os.makedirs("/home", exist_ok=True)
        home = f"/home/zone{n:03d}"
        compat = f"{ZONES_ROOT}/zone-{n:03d}"
        # 若 home 还是旧软链（指向 compat）-> 删除软链，把真实目录迁到 home
        if os.path.islink(home):
            os.unlink(home)
        # 迁移：compat 是真实目录 -> 把内容搬到 home，然后 compat 变软链
        if os.path.isdir(compat) and not os.path.islink(compat):
            os.makedirs(home, exist_ok=True)
            ok = True
            for name in os.listdir(compat):
                src = os.path.join(compat, name)
                dst = os.path.join(home, name)
                if os.path.lexists(dst):
                    continue
                try:
                    os.rename(src, dst)
                except Exception as e:
                    log("migrate move failed:", src, e); ok = False
            if not ok:
                log("migrate incomplete, keeping", compat)
                return
            try:
                if not os.listdir(compat):
                    os.rmdir(compat)
                    os.symlink(home, compat)
            except Exception as e:
                log("migrate rmdir failed:", e)
            return
        # compat 是软链 -> 确保指向 home
        if os.path.islink(compat):
            if os.readlink(compat) != home:
                os.unlink(compat)
                os.symlink(home, compat)
        elif not os.path.exists(compat):
            os.symlink(home, compat)
    except Exception as e:
        log("zone link failed:", n, e)

def zone_env(zone):
    return {
        "HOME": zone,
        "PATH": "/root/.nix-profile/bin:/nix/var/nix/profiles/zones/bin:/nix/var/nix/profiles/default/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
        "TERM": os.environ.get("TERM", "xterm-256color"),
        "http_proxy": "http://proxy.example:7890",
        "https_proxy": "http://proxy.example:7890",
        "no_proxy": "localhost,127.0.0.1,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,.svc,.svc.cluster.local",
        "NIX_REMOTE": "daemon",
        "TMPDIR": os.path.join(zone, "tmp"),
    }

def create_zone_dir(n):
    d = zone_dir(n)
    uid = zone_uid(n)
    os.makedirs(d, exist_ok=True)
    os.chmod(d, 0o755)
    os.chown(d, uid, uid)
    for sub, mode in (("tmp", 0o700), ("service", 0o755), ("logs", 0o755)):
        p = os.path.join(d, sub)
        os.makedirs(p, exist_ok=True)
        os.chmod(p, mode)
        os.chown(p, uid, uid)
    profile = os.path.join(d, ".profile")
    if not os.path.exists(profile):
        with open(profile, "w") as f:
            f.write('[ -f "$HOME/.bashrc" ] && . "$HOME/.bashrc"\n')
        os.chown(profile, uid, uid)
    bashrc = os.path.join(d, ".bashrc")
    if not os.path.exists(bashrc):
        with open(bashrc, "w") as f:
            f.write('export PATH="$HOME/.nix-profile/bin:$HOME/bin:/nix/var/nix/profiles/zones/bin:/nix/var/nix/profiles/default/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"\n'
                    'export http_proxy="http://proxy.example:7890"\n'
                    'export https_proxy="http://proxy.example:7890"\n'
                    'export no_proxy="localhost,127.0.0.1,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,.svc,.svc.cluster.local"\n'
                    'export NIX_REMOTE=daemon\n'
                    'export TMPDIR="$HOME/tmp"\n')
        os.chown(bashrc, uid, uid)
    ensure_zone_links(n)

# ---------- per-zone runsvdir ----------
def pid_is_zone_runsvdir(pid, n):
    try:
        os.kill(pid, 0)
        cmd = open(f"/proc/{pid}/cmdline", "rb").read().replace(b"\0", b" ").decode(errors="replace")
        if "runsvdir" not in cmd:
            return False
        ns = os.readlink(f"/proc/{pid}/ns/net")
        self_ns = os.readlink("/proc/self/ns/net")
        if ns == self_ns:
            return False
        return os.readlink(f"/proc/{pid}/ns/user") == os.readlink("/proc/self/ns/user")
    except Exception:
        return False

def list_zone_services(n):
    sd = zone_service_dir(n)
    if not os.path.isdir(sd):
        return []
    out = []
    for name in sorted(os.listdir(sd)):
        if not NAME_RE.match(name):
            continue
        p = os.path.join(sd, name)
        if os.path.isdir(p) and os.path.isfile(os.path.join(p, "run")):
            out.append(name)
    return out

def reap_children():
    for pid, p in list(CHILDREN.items()):
        if p.poll() is not None:
            del CHILDREN[pid]

def find_existing_runsvdir(n):
    marker = f"/home/zone{n:03d}/service"
    for pid in os.listdir("/proc"):
        if not pid.isdigit():
            continue
        try:
            cmd = open(f"/proc/{pid}/cmdline", "rb").read().replace(b"\0", b" ").decode(errors="replace")
        except Exception:
            continue
        if "runsvdir" in cmd and marker in cmd:
            try:
                if os.readlink(f"/proc/{pid}/ns/user") == os.readlink("/proc/self/ns/user"):
                    return int(pid)
            except Exception:
                pass
    return None

def kill_stale_runsvdirs(n):
    marker = f"/home/zone{n:03d}/service"
    self_us = None
    try: self_us = os.readlink("/proc/self/ns/user")
    except Exception: pass
    for pid in os.listdir("/proc"):
        if not pid.isdigit():
            continue
        try:
            cmd = open(f"/proc/{pid}/cmdline", "rb").read().replace(b"\0", b" ").decode(errors="replace")
        except Exception:
            continue
        if "runsvdir" in cmd and marker in cmd:
            try:
                us = os.readlink(f"/proc/{pid}/ns/user")
                if self_us and us != self_us:
                    os.kill(int(pid), 9)
                    log(f"killed stale runsvdir {pid} for zone {n}")
            except Exception:
                pass

def ensure_zone_services(n):
    pf = zone_runsvdir_pidfile(n)
    if os.path.exists(pf):
        try:
            pid = int(open(pf).read().strip())
            if pid_is_zone_runsvdir(pid, n):
                return pid
        except Exception:
            pass
        try: os.unlink(pf)
        except Exception: pass
    kill_stale_runsvdirs(n)
    ex = find_existing_runsvdir(n)
    if ex:
        with open(pf, "w") as f:
            f.write(str(ex))
        return ex
    names = list_zone_services(n)
    if not names:
        return None
    kp = ensure_zone_netns(n)
    uid = zone_uid(n)
    zone = zone_dir(n)
    sd = zone_service_dir(n)
    argv = [os.path.join(BIN_DIR, "zone-exec"),
            "--zone", zone, "--cwd", zone,
            "--uid", str(uid), "--gid", str(uid),
            "--netns", str(kp), "--", "runsvdir", "-P", sd]
    logpath = os.path.join(zone_logs_dir(n), "runsvdir.log")
    logf = open(logpath, "ab")
    p = subprocess.Popen(argv, stdin=subprocess.DEVNULL, stdout=logf, stderr=subprocess.STDOUT,
                         env=zone_env(zone), start_new_session=True)
    logf.close()
    CHILDREN[p.pid] = p
    with open(pf, "w") as f:
        f.write(str(p.pid))
    log(f"zone {n}: runsvdir started pid={p.pid} services={names}")
    return p.pid

def write_dnsmasq_conf(count):
    d = os.path.join(ZONES_ROOT, "dns")
    os.makedirs(d, exist_ok=True)
    lines = ["port=53", f"listen-address={BRIDGE_IP}", "bind-interfaces", "no-resolv", "no-hosts",
             "user=root", f"server={DNS_UPSTREAM}"]
    # 所有 zone 域名都解析到网关（zone 间只能经网关访问，不能直连 IP）
    for i in range(1, count + 1):
        lines.append(f"address=/zone{i:03d}.zonelocal/{BRIDGE_IP}")
        lines.append(f"address=/zone-{i:03d}/{BRIDGE_IP}")
    lines.append(f"address=/zonelocal/{BRIDGE_IP}")
    with open(os.path.join(d, "dnsmasq.conf"), "w") as f:
        f.write("\n".join(lines) + "\n")

def start_dnsmasq(count):
    write_dnsmasq_conf(count)
    pidf = os.path.join(RUN_DIR, "dnsmasq.pid")
    if os.path.exists(pidf):
        try:
            pid = int(open(pidf).read().strip())
            os.kill(pid, signal.SIGTERM)
            time.sleep(0.3)
        except Exception:
            pass
    r = subprocess.run(["dnsmasq", "--conf-file=" + os.path.join(ZONES_ROOT, "dns", "dnsmasq.conf"),
                        "--pid-file=" + pidf], capture_output=True, text=True)
    if r.returncode != 0:
        log("dnsmasq failed:", r.stderr.strip()[:200])

def add_zone(n):
    ensure_zone_net(n)
    create_zone_dir(n)
    ensure_zone_services(n)

# ---------- exec ----------
def do_exec(conn, msg, fds):
    n = int(msg["zone"])
    cmd = msg["cmd"]
    kp = ensure_zone_netns(n)
    create_zone_dir(n)
    uid = zone_uid(n)
    zone = zone_dir(n)
    argv = [os.path.join(BIN_DIR, "zone-exec"),
            "--zone", zone, "--cwd", msg.get("cwd", zone),
            "--uid", str(uid), "--gid", str(uid),
            "--netns", str(kp), "--"] + cmd
    p = subprocess.Popen(argv, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                         stderr=subprocess.PIPE, env=zone_env(zone))
    return p

def exec_in_zone(n, cmd, timeout=30):
    kp = ensure_zone_netns(n)
    create_zone_dir(n)
    uid = zone_uid(n)
    zone = zone_dir(n)
    argv = [os.path.join(BIN_DIR, "zone-exec"),
            "--zone", zone, "--cwd", zone,
            "--uid", str(uid), "--gid", str(uid),
            "--netns", str(kp), "--"] + cmd
    try:
        r = subprocess.run(argv, capture_output=True, text=True, timeout=timeout, env=zone_env(zone))
        return r.returncode, r.stdout, r.stderr
    except subprocess.TimeoutExpired:
        return 124, "", "timeout"

# ---------- services ----------
def svc_list(n):
    reap_children()
    names = list_zone_services(n)
    if not names:
        return {"ok": True, "services": []}
    sd = zone_service_dir(n)
    rc, out, err = exec_in_zone(n, ["sv", "status"] + [os.path.join(sd, x) for x in names])
    status_lines = [l for l in out.splitlines() if l.strip()]
    # sv status output: "run: /path: (pid N) Ns" / "down: ..." / "finish: ..."
    res = []
    for name in names:
        path = os.path.join(sd, name)
        line = next((l for l in status_lines if path in l), "")
        down = os.path.exists(os.path.join(path, "down"))
        res.append({"name": name, "down": down, "status": line})
    return {"ok": True, "services": res}

def svc_add(n, name, cmd):
    if not NAME_RE.match(name):
        return {"ok": False, "error": "invalid service name"}
    if not cmd:
        return {"ok": False, "error": "empty command"}
    create_zone_dir(n)
    uid = zone_uid(n)
    zone = zone_dir(n)
    sd = zone_service_dir(n)
    d = os.path.join(sd, name)
    os.makedirs(d, exist_ok=True)
    os.chmod(d, 0o755)
    os.chown(d, uid, uid)
    runpath = os.path.join(d, "run")
    logf = os.path.join("$HOME", "logs", name + ".log")
    content = "#!/bin/sh\ncd \"$HOME\"\nexec " + shlex.join(cmd) + " >> " + logf + " 2>&1\n"
    with open(runpath, "w") as f:
        f.write(content)
    os.chmod(runpath, 0o755)
    os.chown(runpath, uid, uid)
    pid = ensure_zone_services(n)
    return {"ok": True, "service": name, "runsvdir": pid, "path": d}

def svc_del(n, name):
    if not NAME_RE.match(name):
        return {"ok": False, "error": "invalid service name"}
    sd = zone_service_dir(n)
    d = os.path.join(sd, name)
    if not os.path.isdir(d):
        return {"ok": False, "error": "not found"}
    exec_in_zone(n, ["sv", "-w", "3", "down", d], timeout=10)
    subprocess.run(["rm", "-rf", d], capture_output=True)
    reap_children()
    return {"ok": True}

def svc_ctl(n, name, action):
    if not NAME_RE.match(name):
        return {"ok": False, "error": "invalid service name"}
    sd = zone_service_dir(n)
    d = os.path.join(sd, name)
    if not os.path.isdir(d):
        return {"ok": False, "error": "not found"}
    if action in ("enable", "disable"):
        down = os.path.join(d, "down")
        if action == "disable":
            open(down, "w").close()
            os.chown(down, zone_uid(n), zone_uid(n))
            exec_in_zone(n, ["sv", "-w", "3", "down", d], timeout=10)
        else:
            try: os.unlink(down)
            except FileNotFoundError: pass
            exec_in_zone(n, ["sv", "up", d], timeout=10)
        return {"ok": True, "action": action}
    if action not in ("start", "stop", "restart", "status", "up", "down", "once", "term", "hup"):
        return {"ok": False, "error": "unsupported action"}
    rc, out, err = exec_in_zone(n, ["sv", "-w", "5", action, d], timeout=15)
    return {"ok": rc == 0, "rc": rc, "stdout": out, "stderr": err}

def svc_logs(n, name, lines=100):
    if not NAME_RE.match(name):
        return {"ok": False, "error": "invalid service name"}
    p = os.path.join(zone_logs_dir(n), name + ".log")
    if not os.path.exists(p):
        return {"ok": False, "error": f"no log file {p}"}
    with open(p, "rb") as f:
        data = f.read()
    text = data.decode(errors="replace").splitlines()[-int(lines):]
    return {"ok": True, "lines": text}

# ---------- interactive enter (PTY) ----------
def handle_enter(conn, msg):
    import pty, select, fcntl, termios, struct
    n = int(msg["zone"])
    kp = ensure_zone_netns(n)
    create_zone_dir(n)
    uid = zone_uid(n)
    zone = zone_dir(n)
    home = f"/home/zone{n:03d}"
    argv = [os.path.join(BIN_DIR, "zone-exec"),
            "--zone", zone, "--cwd", home,
            "--uid", str(uid), "--gid", str(uid),
            "--netns", str(kp), "--", "bash", "-l"]
    master, slave = pty.openpty()
    rows = int(msg.get("rows", 24)); cols = int(msg.get("cols", 80))
    try:
        fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", rows, cols, 0, 0))
    except Exception:
        pass
    env = zone_env(zone)
    env["HOME"] = home
    p = subprocess.Popen(argv, stdin=slave, stdout=slave, stderr=slave,
                         env=env, preexec_fn=os.setsid, close_fds=True)
    os.close(slave)
    try:
        while True:
            r, _, _ = select.select([conn, master], [], [], 1.0)
            if conn in r:
                data = conn.recv(65536)
                if not data:
                    break
                try: os.write(master, data)
                except OSError: break
            if master in r:
                try: data = os.read(master, 65536)
                except OSError: break
                if not data: break
                conn.sendall(data)
            if p.poll() is not None:
                try:
                    while True:
                        data = os.read(master, 65536)
                        if not data: break
                        conn.sendall(data)
                except OSError:
                    pass
                break
    finally:
        try: os.close(master)
        except Exception: pass
        if p.poll() is None:
            try:
                p.terminate(); p.wait(timeout=2)
            except Exception:
                try: p.kill()
                except Exception: pass

# ---------- server ----------
def handle_client(conn):
    try:
        fds = array.array("i")
        cmsg_len = socket.CMSG_SPACE(3 * fds.itemsize)
        data, ancdata, flags, addr = conn.recvmsg(65536, cmsg_len)
        for cmsg_level, cmsg_type, cmsg_data in ancdata:
            if cmsg_level == socket.SOL_SOCKET and cmsg_type == socket.SCM_RIGHTS:
                fds.frombytes(cmsg_data[:len(cmsg_data) - (len(cmsg_data) % fds.itemsize)])
        msg = json.loads(data.decode())
        op = msg.get("op")
        resp = {"ok": False, "error": "unknown op"}
        if op == "ping":
            resp = {"ok": True, "pid": os.getpid()}
        elif op == "status":
            n = len([d for d in os.listdir(ZONES_ROOT) if d.startswith("zone-")])
            alive = 0
            for i in range(1, 101):
                pf = zone_pidfile(i)
                if os.path.exists(pf):
                    try:
                        pid = int(open(pf).read().strip())
                        if pid_is_zone_keeper(pid, i): alive += 1
                    except Exception: pass
            resp = {"ok": True, "zones": n, "keepers": alive}
        elif op == "add":
            add_zone(int(msg["zone"]))
            start_dnsmasq(int(msg.get("total", DEFAULT_COUNT)))
            resp = {"ok": True}
        elif op == "start":
            count = int(msg.get("count", DEFAULT_COUNT))
            setup_bridge(); setup_uplink()
            for i in range(1, count + 1):
                try: add_zone(i)
                except Exception as e: log(f"WARN: add_zone {i} failed: {e}")
            start_dnsmasq(count)
            resp = {"ok": True, "count": count}
        elif op == "debug":
            r = subprocess.run(msg.get("cmd", ["sh","-c","ip addr"]), capture_output=True, text=True)
            resp = {"ok": True, "rc": r.returncode, "stdout": r.stdout, "stderr": r.stderr}
        elif op == "enter":
            handle_enter(conn, msg)
            return
        elif op == "exec":
            p = do_exec(conn, msg, list(fds))
            out, err = p.communicate()
            resp = {"ok": True, "rc": p.returncode,
                    "stdout": out.decode(errors="replace"),
                    "stderr": err.decode(errors="replace")}
        elif op == "svc_list":
            resp = svc_list(int(msg["zone"]))
        elif op == "svc_add":
            resp = svc_add(int(msg["zone"]), msg["name"], msg["cmd"])
        elif op == "svc_del":
            resp = svc_del(int(msg["zone"]), msg["name"])
        elif op == "svc_ctl":
            resp = svc_ctl(int(msg["zone"]), msg["name"], msg["action"])
        elif op == "svc_logs":
            resp = svc_logs(int(msg["zone"]), msg["name"], int(msg.get("lines", 100)))
        conn.sendall(json.dumps(resp).encode())
    except Exception as e:
        try:
            conn.sendall(json.dumps({"ok": False, "error": str(e)}).encode())
        except Exception:
            pass
    finally:
        try: conn.close()
        except Exception: pass

def reaper():
    while True:
        time.sleep(5)
        try: reap_children()
        except Exception: pass

def main():
    os.makedirs(RUN_DIR, exist_ok=True)
    count = int(sys.argv[1]) if len(sys.argv) > 1 else DEFAULT_COUNT
    setup_bridge()
    setup_uplink()
    setup_gateway()
    # 第一轮：只建 netns + 目录（不启动服务，避免 keeper 更换后 runsvdir 留在旧 netns）
    for i in range(1, count + 1):
        try:
            ensure_zone_net(i)
            create_zone_dir(i)
        except Exception as e:
            log(f"WARN: setup zone {i} failed: {e}")
    # 第二轮：补上失败的 zone
    missing = [i for i in range(1, count + 1) if not os.path.exists(zone_pidfile(i))]
    if missing:
        log(f"retrying {len(missing)} missing zones: {missing[:20]}")
        for i in missing:
            try:
                ensure_zone_net(i)
                create_zone_dir(i)
            except Exception as e:
                log(f"WARN: retry zone {i} failed: {e}")
    # 第三轮：启动各 zone 的服务（runsvdir）
    for i in range(1, count + 1):
        try:
            ensure_zone_services(i)
        except Exception as e:
            log(f"WARN: services zone {i} failed: {e}")
    start_dnsmasq(count)
    threading.Thread(target=reaper, daemon=True).start()
    log(f"started {count} zones, dns at {BRIDGE_IP}:53")

    if os.path.exists(SOCK_PATH):
        os.unlink(SOCK_PATH)
    srv = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    srv.bind(SOCK_PATH)
    os.chmod(SOCK_PATH, 0o666)
    srv.listen(64)
    log("listening on", SOCK_PATH)
    while True:
        c, _ = srv.accept()
        threading.Thread(target=handle_client, args=(c,), daemon=True).start()

if __name__ == "__main__":
    main()
