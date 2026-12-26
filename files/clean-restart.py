#!/usr/bin/env python3
"""彻底清理 zone 相关进程（按 argv 精确匹配），然后让 runit 重启 zone-network。"""
import os, sys, time, subprocess, signal

SELF = os.getpid()
MYARGV = None
try:
    MYARGV = open(f"/proc/{SELF}/cmdline", "rb").read().split(b"\0")
except Exception:
    pass

def argv_of(pid):
    try:
        raw = open(f"/proc/{pid}/cmdline", "rb").read()
        return [x.decode(errors="replace") for x in raw.split(b"\0") if x]
    except Exception:
        return []

def is_zone_proc(argv):
    if not argv:
        return False
    a0 = os.path.basename(argv[0])
    joined = " ".join(argv)
    # 自己或同类脚本（clean-restart.py）不杀
    if any("clean-restart" in a for a in argv):
        return False
    if a0 in ("sh", "bash", "dash") and any(a.endswith("/zone-holder.sh") for a in argv):
        return True
    if a0.startswith("python") and any(a.endswith("/zone-daemon.py") for a in argv):
        return True
    if a0 == "unshare":
        # holder: unshare --user ... ; keeper: unshare -n --fork -- sh -c ...zone-*.netns.pid
        if "--user" in argv:
            return True
        if "-n" in argv and "--fork" in argv and any("netns.pid" in a for a in argv):
            return True
    if a0 == "runsvdir" and any("/home/zone" in a for a in argv):
        return True
    if a0 == "runsv":
        return True
    if a0 == "caddy" and any("gateway.Caddyfile" in a for a in argv):
        return True
    if any(a.startswith("/home/zone") for a in argv[1:] if a.startswith("/home/zone")) and a0.startswith("python"):
        return True
    if any(a.startswith("/home/zone") for a in argv[1:]):
        # zone 内服务进程
        if not any("clean-restart" in a for a in argv):
            return True
    return False

def pids():
    return [int(p) for p in os.listdir("/proc") if p.isdigit()]

def kill_all():
    me = {SELF, os.getppid()}
    for _ in range(3):
        killed = 0
        for pid in pids():
            if pid in me:
                continue
            argv = argv_of(pid)
            if is_zone_proc(argv):
                try:
                    os.kill(pid, signal.SIGKILL)
                    killed += 1
                except Exception:
                    pass
        if killed == 0:
            break
        time.sleep(0.3)

def main():
    subprocess.run(["sv", "down", "/etc/service/zone-network"], capture_output=True)
    time.sleep(0.5)
    kill_all()
    # dnsmasq for zones
    for pid in pids():
        argv = argv_of(pid)
        if argv and os.path.basename(argv[0]) == "dnsmasq" and any("--conf-file=/root/zones/dns" in a for a in argv):
            try: os.kill(pid, 9)
            except Exception: pass
    time.sleep(0.5)
    kill_all()
    subprocess.run(["ip", "link", "del", "up-pod"], capture_output=True)
    subprocess.run(["ip", "link", "del", "br0"], capture_output=True)
    for f in os.listdir("/root/zones/run"):
        if f.endswith(".pid") or f in ("zone.sock",):
            try: os.unlink(os.path.join("/root/zones/run", f))
            except Exception: pass
    subprocess.run(["sv", "up", "/etc/service/zone-network"], capture_output=True)
    for _ in range(90):
        time.sleep(0.5)
        if os.path.exists("/root/zones/run/zone.sock"):
            # 等 daemon 把 100 zone 建完（约 10-20s）
            time.sleep(12)
            break
    r = subprocess.run(["/root/zones/bin/zonectl", "status"], capture_output=True, text=True)
    print("status:", r.stdout.strip() or r.stderr.strip())
    r2 = subprocess.run(["ip", "-o", "-4", "addr", "show", "up-pod"], capture_output=True, text=True)
    print("up-pod:", r2.stdout.strip()[:120])

if __name__ == "__main__":
    main()
