package main

import (
	"bufio"
	"os"
	"strings"
)

// loadConfigFile reads simple KEY=VALUE lines (optional quotes) from path and
// sets environment variables that are not already present. It lets deployments
// keep private settings (sandbox domain suffixes, proxy URL, ...) outside the
// repository, e.g. in /root/zones/config.env on the PVC.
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
		v = strings.TrimSpace(v)
		v = strings.Trim(v, `"'`)
		if k == "" {
			continue
		}
		if _, exists := os.LookupEnv(k); !exists {
			_ = os.Setenv(k, v)
		}
	}
}

// sandboxDomainSuffixes returns the configured public domain suffixes for the
// sandbox routes, e.g. ZONE_SANDBOX_DOMAINS="example.com,example.org" matches
// <zone>.sandbox.example.com and <port>--<zone>.sandbox.example.org.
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

func proxyURL() string {
	return os.Getenv("ZONE_PROXY")
}

// zoneDomain returns the private DNS domain used for zone names (default
// "zonelocal"). It is deliberately a single-label top-level name not delegated
// in the IANA root zone, so it cannot collide with real public domains.
// Do NOT use a name ending in ".local" (reserved for mDNS, RFC 6762).
func zoneDomain() string {
	d := strings.ToLower(strings.Trim(os.Getenv("ZONE_DOMAIN"), " ."))
	if d == "" {
		d = "zonelocal"
	}
	return d
}
