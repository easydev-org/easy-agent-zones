package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func main() {
	args := os.Args[1:]
	// Helper modes start inside a zone (or a namespace only) and must not load
	// the deployment's config.env: anything set there would leak into the zone
	// process environment.
	if len(args) == 0 || (args[0] != "__mknetns" && args[0] != "__zone-exec" && args[0] != "__fshelper" && args[0] != "__apt-client") {
		// Load deployment-specific configuration (domain suffixes, proxy, ...).
		// Default location on the PVC; override with ZONE_CONFIG.
		loadConfigFile(envOr("ZONE_CONFIG", filepath.Join("/root", "zones", "config.env")))
	}
	if len(args) > 0 {
		switch args[0] {
		case "__mknetns":
			mknetnsHelper()
			return
		case "__zone-exec":
			os.Exit(zoneExecMain(args[1:]))
		case "__fshelper":
			os.Exit(fsHelperMain())
		case "__apt-client":
			os.Exit(aptClientMain(args[1:]))
		case "__holder":
			count := defaultZones
			if len(args) > 1 {
				if n, err := strconv.Atoi(args[1]); err == nil {
					count = n
				}
			}
			os.Exit(holderMain(count))
		}
	}
	os.Exit(ctlMain(args))
}

// ctlMain is the single entry point replacing zone-holder.sh, zonectl and
// clean-restart.py. It runs as the runit service "zone-network".
func ctlMain(args []string) int {
	if len(args) == 0 {
		return runSupervisor(defaultZones)
	}
	switch args[0] {
	case "up", "run":
		count := defaultZones
		if len(args) > 1 {
			if n, err := strconv.Atoi(args[1]); err == nil {
				count = n
			}
		}
		return runSupervisor(count)
	case "restart":
		return cmdRestart()
	default:
		return ctlClient(args)
	}
}

// runSupervisor (parent process, pod netns): launches the holder in a userns +
// netns, moves the uplink veth into it, configures pod netns NAT/resolv.conf and
// serves the in-pod HTTP front door. If the holder exits, the process exits so
// runit restarts the service.
func runSupervisor(count int) int {
	exe, err := os.Executable()
	if err != nil {
		logf("executable: %v", err)
		return 1
	}
	_ = os.MkdirAll(runDir, 0o755)
	_ = os.MkdirAll(filepath.Join(zonesRoot, "dns"), 0o755)

	// Clean up stale uplink and leftover zone processes from an earlier
	// lifecycle (old holder userns used the same host uid range).
	if old, err := netlink.LinkByName(uplinkPod); err == nil {
		_ = netlink.LinkDel(old)
	}
	killZoneProcesses(uidMapCount)
	_ = os.Remove(filepath.Join(runDir, "holder.pid"))

	// Prepare cgroup v2 (real per-zone limits). Needs CAP_SYS_ADMIN and an
	// unconfined seccomp/AppArmor profile; if unavailable, limits are disabled.
	startAptServer()
	cgRealReady = cgroupSetup()
	startCgroupServer()
	procHideSetup()

	// Resolve the pod's egress interface for SNAT, and cap the zone/uplink MTU to
	// the pod's egress MTU so large TLS packets are not dropped on the path.
	wan := detectWanIface()
	if mtu := effectiveMTU(wan); mtu != zoneMTU {
		zoneMTU = mtu
		_ = os.Setenv("ZONE_MTU", strconv.Itoa(mtu))
	}

	// Start holder: re-exec ourselves in a new user + net namespace.
	cmd := exec.Command(exe, "__holder", strconv.Itoa(count))
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = append(os.Environ(), fmt.Sprintf("ZONE_COUNT=%d", count))
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: unix.CLONE_NEWUSER | unix.CLONE_NEWNET,
		UidMappings: []syscall.SysProcIDMap{
			{ContainerID: 0, HostID: 0, Size: 1},
			{ContainerID: 1, HostID: uidMapBase, Size: uidMapCount},
		},
		GidMappings: []syscall.SysProcIDMap{
			{ContainerID: 0, HostID: 0, Size: 1},
			{ContainerID: 1, HostID: uidMapBase, Size: uidMapCount},
		},
		GidMappingsEnableSetgroups: true,
		Pdeathsig:                  syscall.SIGKILL,
	}
	if err := cmd.Start(); err != nil {
		logf("start holder: %v", err)
		return 1
	}
	logf("holder pid=%d", cmd.Process.Pid)
	_ = os.WriteFile(filepath.Join(runDir, "holder.pid"), []byte(strconv.Itoa(cmd.Process.Pid)+"\n"), 0o644)

	// Create uplink veth in the pod netns, then move the holder side into the
	// holder netns (by PID, which is allowed cross-userns from the parent).
	la := netlink.NewLinkAttrs()
	la.Name = uplinkPod
	up := &netlink.Veth{LinkAttrs: la, PeerName: uplinkHolder}
	if err := netlink.LinkAdd(up); err != nil {
		logf("uplink veth: %v", err)
		_ = cmd.Process.Kill()
		return 1
	}
	podLink, err := netlink.LinkByName(uplinkPod)
	if err != nil {
		logf("uplink up-pod: %v", err)
		return 1
	}
	if zoneMTU > 0 {
		if err := netlink.LinkSetMTU(podLink, zoneMTU); err != nil {
			logf("WARN: uplink up-pod mtu %d: %v", zoneMTU, err)
		}
	}
	podAddr, _ := netlink.ParseAddr(uplinkPodIP + "/" + uplinkMask)
	if err := netlink.AddrAdd(podLink, podAddr); err != nil && !isExist(err) {
		logf("uplink addr: %v", err)
	}
	_ = netlink.LinkSetUp(podLink)
	holderLink, err := netlink.LinkByName(uplinkHolder)
	if err != nil {
		logf("uplink up-holder: %v", err)
		return 1
	}
	if err := netlink.LinkSetNsPid(holderLink, cmd.Process.Pid); err != nil {
		logf("move uplink into holder netns: %v", err)
		_ = cmd.Process.Kill()
		return 1
	}
	logf("uplink moved into holder netns")

	// Pod netns SNAT + forwarding for the zone networks.
	if err := nftPodSNAT(wan); err != nil {
		logf("WARN: pod SNAT: %v", err)
	}
	logf("pod netns SNAT via %s configured", wan)

	// Wait for the control socket, then add pod routes and point resolv.conf at
	// the gateway DNS.
	go func() {
		for i := 0; i < 900; i++ {
			if _, err := os.Stat(sockPath); err == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		for i := 0; i < 100; i++ {
			if err := netlink.RouteReplace(&netlink.Route{
				Dst:       mustCIDR(zoneSubnet + ".0.0/16"),
				Gw:        net.ParseIP(uplinkIP),
				LinkIndex: podLink.Attrs().Index,
			}); err == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if resolvPath != "-" {
			writeResolvConf()
			logf("resolv.conf -> %s", bridgeIP)
		}
	}()

	// In-pod HTTP front door (old sandbox-caddy).
	gwTarget := bridgeIP + ":80"
	if gwAddr := os.Getenv("ZONE_GW_HTTP"); gwAddr != "" {
		gwTarget = gwAddr
	}
	if podHTTPAddr != "-" {
		podHTTP := &http.Server{Addr: podHTTPAddr, Handler: podProxy(gwTarget, envOr("ZONE_OPENCODE_UPSTREAM", "127.0.0.1:4096"))}
		go func() {
			if err := podHTTP.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				logf("ERROR: pod http: %v", err)
			}
		}()
	}

	// Pod-network listener for zone-daemon's HTTP API (procs/fs/events). The
	// holder serves it on the zone bridge (10.200.0.1:8080); this forwards it
	// so a zonecode control plane in another pod can reach it via a Service.
	if podAPI := envOr("ZONE_DAEMON_POD_HTTP", ":8080"); podAPI != "-" {
		apiProxy := newReverseProxy(bridgeIP + ":8080")
		podAPIHTTP := &http.Server{Addr: podAPI, Handler: apiProxy}
		go func() {
			if err := podAPIHTTP.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				logf("ERROR: pod zone-daemon api: %v", err)
			}
		}()
		logf("zone-daemon api proxied on pod %s -> %s:8080", podAPI, bridgeIP)
	}

	// Forward signals and wait for the holder.
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sigCh
		_ = cmd.Process.Kill()
	}()
	err = cmd.Wait()
	killZoneProcesses(uidMapCount)
	_ = os.Remove(filepath.Join(runDir, "holder.pid"))
	if err != nil {
		logf("holder exited: %v", err)
		return 1
	}
	logf("holder exited cleanly")
	return 0
}

// effectiveMTU is the smaller of the configured zone MTU and the egress link's
// MTU, falling back to the configured value when the link cannot be read.
func effectiveMTU(wan string) int {
	mtu := zoneMTU
	if mtu <= 0 {
		mtu = 1500
	}
	if l, err := netlink.LinkByName(wan); err == nil && l.Attrs().MTU > 0 && l.Attrs().MTU < mtu {
		mtu = l.Attrs().MTU
	}
	return mtu
}

func detectWanIface() string {
	if routes, err := netlink.RouteGet(net.ParseIP(dnsUpstream)); err == nil && len(routes) > 0 {
		if l, err := netlink.LinkByIndex(routes[0].LinkIndex); err == nil {
			return l.Attrs().Name
		}
	}
	return "eth0"
}

func writeResolvConf() {
	content := "search sandbox.svc.cluster.local svc.cluster.local cluster.local\n" +
		"nameserver " + bridgeIP + "\n" +
		"options ndots:5\n"
	_ = os.WriteFile(resolvPath, []byte(content), 0o644)
}
