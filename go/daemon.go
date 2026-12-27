package main

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/vishvananda/netlink"
)

// cgEnabled is true when the holder could reach the supervisor's cgroup service
// and cgroup v2 limits are active.
var cgEnabled bool

// Daemon is the holder-side state.
type Daemon struct {
	exe      string
	br       *netlink.Bridge
	mu       sync.Mutex
	netns    map[string]*os.File
	children map[string]*exec.Cmd
	procs    map[string]*httpProc
	events   *eventHub
	zones    *zoneRegistry
	dns      *dnsServer
	gwHTTP   *http.Server
}

func newDaemon() *Daemon {
	exe, _ := os.Executable()
	d := &Daemon{
		exe:      exe,
		netns:    map[string]*os.File{},
		children: map[string]*exec.Cmd{},
		procs:    map[string]*httpProc{},
		events:   newEventHub(),
		zones:    newRegistry(),
	}
	d.zones.load()
	return d
}

// deleteZone removes a zone at runtime: kills its processes, deletes its veth,
// releases the netns fd (destroying the namespace), removes its files unless
// keepFiles is set, and unregisters the name.
func (d *Daemon) deleteZone(name string, keepFiles bool) error {
	name = strings.ToLower(name)
	z := d.zones.Get(name)
	if z == nil {
		return fmt.Errorf("zone %q not found", name)
	}
	if cgEnabled {
		cgRemove(z.Name)
	}
	d.killZoneProcs(z.Name, "zone-deleted")
	killByUID(uidMapBase + z.UID() - 1)
	d.mu.Lock()
	if cmd, ok := d.children[name]; ok {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		delete(d.children, name)
	}
	f, had := d.netns[name]
	delete(d.netns, name)
	d.mu.Unlock()
	if had && f != nil {
		_ = f.Close()
	}
	if v, err := netlink.LinkByName(fmt.Sprintf("v%d", z.ID)); err == nil {
		_ = netlink.LinkDel(v)
	}
	_ = os.Remove(filepath.Join(zonesRoot, "zone-"+name))
	if !keepFiles {
		_ = os.RemoveAll(z.Dir())
	}
	d.zones.Remove(name)
	logf("zone %s (id=%d) deleted (keepFiles=%v)", name, z.ID, keepFiles)
	return nil
}

// ---------- holder entry ----------

func holderMain(count int) int {
	if lo, err := netlink.LinkByName("lo"); err == nil {
		_ = netlink.LinkSetUp(lo)
	}
	d := newDaemon()
	var uplinkReady bool
	for i := 0; i < 300; i++ {
		if _, err := netlink.LinkByName(uplinkHolder); err == nil {
			uplinkReady = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !uplinkReady {
		logf("ERROR: uplink %s did not appear", uplinkHolder)
		return 1
	}
	// First boot (empty registry) seeds the default zone001..zoneNNN zones;
	// afterwards zones.json is authoritative and only registered zones start.
	var err error
	if d.zones.Count() == 0 {
		err = d.startAll(count)
	} else {
		err = d.startRegistered()
	}
	if err != nil {
		logf("ERROR: start zones: %v", err)
		return 1
	}
	dnsAddr := os.Getenv("ZONE_DNS_ADDR")
	if dnsAddr == "" {
		dnsAddr = bridgeIP + ":53"
	}
	d.dns = newDNSServer(dnsAddr, getenvDefault("ZONE_DNS_UPSTREAM", dnsUpstream), bridgeIP, d.zones.Exists)
	if err := d.dns.start(); err != nil {
		logf("ERROR: dns: %v", err)
		return 1
	}
	gwAddr := os.Getenv("ZONE_GW_HTTP")
	if gwAddr == "" {
		gwAddr = bridgeIP + ":80"
	}
	d.gwHTTP = &http.Server{Addr: gwAddr, Handler: d.gatewayProxy()}
	go func() {
		if err := d.gwHTTP.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logf("ERROR: gateway http: %v", err)
		}
	}()
	d.events.reconcile()
	d.events.emit(ProcEvent{Zone: "", Type: "daemon.started"})
	if loadZoneDaemonConfig().HTTP != "-" {
		d.startHTTPAPI()
	}
	cgEnabled = cgReady()
	if cgEnabled {
		// Ensure the cgroup exists (and limits are applied) for every zone loaded
		// from the registry, including ones whose cgroup dir was lost/recreated.
		okCount := 0
		for _, z := range d.zones.List() {
			if err := cgApply(z.Name, z.MemoryMax, z.CPUMax, z.PidsMax); err != nil {
				logf("WARN: zone %s: cgroup init: %v", z.Name, err)
				continue
			}
			okCount++
		}
		logf("cgroup: %d/%d zones have cgroup limits applied", okCount, d.zones.Count())
		go (&cgroupObserver{d: d}).run()
	}
	logf("started %d zones (domain .%s), dns at %s, gateway http at %s; cgroup limits=%v defaults: mem=%s cpu=%g pids=%d",
		d.zones.Count(), zoneDomain(), dnsAddr, gwAddr, cgEnabled, fmtBytes(defaultMemoryMax()), defaultCPUMax(), defaultPidsMax())

	if err := d.serveSocket(); err != nil {
		logf("ERROR: socket: %v", err)
		return 1
	}
	return 0
}
