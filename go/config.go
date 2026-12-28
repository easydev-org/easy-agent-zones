package main

import (
	"bufio"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const (
	defaultZones = 100
	maxZones     = 1000
)

var (
	bridgeName   = envOr("ZONE_BRIDGE", "br0")
	bridgeIP     = envOr("ZONE_BRIDGE_IP", "10.200.0.1")
	bridgeMask   = envOr("ZONE_BRIDGE_MASK", "16")
	zoneSubnet   = envOr("ZONE_SUBNET", "10.200")
	uplinkHolder = envOr("ZONE_UPLINK_HOLDER", "up-holder")
	uplinkPod    = envOr("ZONE_UPLINK_POD", "up-pod")
	uplinkIP     = envOr("ZONE_UPLINK_IP", "10.201.0.2")
	uplinkPodIP  = envOr("ZONE_UPLINK_POD_IP", "10.201.0.254")
	uplinkMask   = envOr("ZONE_UPLINK_MASK", "16")
	uplinkNet    = envOr("ZONE_UPLINK_NET", "10.201")
	dnsUpstream  = envOr("ZONE_DNS_UPSTREAM", "172.18.0.10")

	uidMapBase  = envInt("ZONE_UIDMAP_BASE", 20001)
	uidMapCount = envInt("ZONE_UIDMAP_COUNT", maxZones)
	homeRoot    = envOr("ZONE_HOME_ROOT", "/home")
	zonesRoot   = envOr("ZONE_ROOT", "/root/zones")
	runDir      = filepath.Join(zonesRoot, "run")
	sockPath    = envOr("ZONE_SOCK", filepath.Join(zonesRoot, "run", "zone.sock"))
	podHTTPAddr = envOr("ZONE_HTTP_ADDR", ":80")
	resolvPath  = envOr("ZONE_RESOLV", "/etc/resolv.conf")
	nameRe      = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]*$`)
	zoneEnvPath = "/nix/var/nix/profiles/zones/bin:/nix/var/nix/profiles/default/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
)

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func envInt(k string, d int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return d
}

func logf(format string, a ...any) {
	fmt.Printf("[zone-daemon] "+format+"\n", a...)
}

const defaultNoProxy = "localhost,127.0.0.1,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,.svc,.svc.cluster.local"

// zoneLocalPath is the PATH inside a zone: the zone's own nix profile and
// per-user bin first, then the shared system profiles installed in /nix/store.
func zoneLocalPath(dir string) string {
	return filepath.Join(dir, ".nix-profile", "bin") + ":" + filepath.Join(dir, "bin") + ":" + zoneEnvPath
}

func getenvDefault(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

// ---------- zone registry ----------

func loadConfigFile(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		if k == "" {
			continue
		}
		if _, exists := os.LookupEnv(k); !exists {
			_ = os.Setenv(k, v)
		}
	}
}

// sandboxDomainSuffixes returns the configured public domain suffixes for the
// sandbox routes (ZONE_SANDBOX_DOMAINS, comma separated).
func sandboxDomainSuffixes() []string {
	raw := os.Getenv("ZONE_SANDBOX_DOMAINS")
	if strings.TrimSpace(raw) == "" {
		raw = "sandbox.local"
	}
	var out []string
	for _, s := range strings.Split(raw, ",") {
		s = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s), "."))
		if s != "" {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		out = []string{"sandbox.local"}
	}
	return out
}

func validateProxyURL(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid proxy URL %q", raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
		return nil
	default:
		return fmt.Errorf("unsupported proxy URL scheme %q", u.Scheme)
	}
}

// zoneDomain returns the private DNS domain used for zone names (default
// "zonelocal"): a single-label top-level name not delegated in the IANA root
// zone, so it cannot collide with public domains. Do not use ".local" (mDNS).
func zoneDomain() string {
	d := strings.ToLower(strings.Trim(os.Getenv("ZONE_DOMAIN"), " ."))
	if d == "" {
		d = "zonelocal"
	}
	return d
}
