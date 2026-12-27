package main

import (
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// zoneNameLabelRe matches a DNS label usable as a zone name. "--" is not
// allowed so that "<port>--<name>" host prefixes are unambiguous.
var zoneNameLabelRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

func validZoneName(name string) bool {
	return len(name) <= 63 && zoneNameLabelRe.MatchString(name) && !strings.Contains(name, "--")
}

// hostOnly strips an optional :port from a Host header value.
func hostOnly(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return strings.Trim(host, "[]")
}

// isIPHost reports whether a Host header is a bare IP literal (IPv4 or IPv6)
// rather than a DNS name. Requests addressed to the gateway by IP are refused.
func isIPHost(host string) bool {
	if host == "" {
		return true
	}
	return net.ParseIP(hostOnly(host)) != nil
}

// parseZoneHost parses a Host of the form "<port>--<name>" or "<name>"
// (without domain). It returns the zone name and port (80 when omitted).
func parseZoneHost(prefix string) (name string, port string, ok bool) {
	prefix = strings.ToLower(prefix)
	if i := strings.Index(prefix, "--"); i > 0 {
		p := prefix[:i]
		if isDigits(p) {
			rest := prefix[i+2:]
			if validZoneName(rest) {
				return rest, p, true
			}
			return "", "", false
		}
	}
	if validZoneName(prefix) {
		return prefix, "80", true
	}
	return "", "", false
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func newReverseProxy(target string) *httputil.ReverseProxy {
	u := &url.URL{Scheme: "http", Host: target}
	return &httputil.ReverseProxy{
		FlushInterval: -1,
		Director: func(req *http.Request) {
			req.URL.Scheme = u.Scheme
			req.URL.Host = u.Host
		},
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: (&net.Dialer{
				Timeout:   10 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			MaxIdleConns:          200,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			http.Error(w, "Bad Gateway: "+err.Error(), http.StatusBadGateway)
		},
	}
}

// podProxy is the in-pod HTTP front door. It rewrites
// <port>--<name>.sandbox.<suffix> (or <name>.sandbox.<suffix>) to
// <port>--<name>.<zoneDomain> (or <name>.<zoneDomain>) and forwards to the
// gateway; opencode.sandbox.<suffix> goes to the opencode upstream.
func podProxy(gateway, opencode string) http.Handler {
	gw := newReverseProxy(gateway)
	oc := newReverseProxy(opencode)
	agentHTTP := agentHTTPListenAddr()
	if agentHTTP == "-" {
		agentHTTP = agentHTTPAddrDefault
	}
	ag := newReverseProxy(agentHTTP)
	domain := zoneDomain()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if isIPHost(host) {
			http.Error(w, "Forbidden: IP access is not allowed; use a zone host name", http.StatusForbidden)
			return
		}
		h := strings.ToLower(hostOnly(host))
		for _, suffix := range sandboxDomainSuffixes() {
			sb := ".sandbox." + strings.ToLower(suffix)
			if h == "opencode"+sb {
				oc.ServeHTTP(w, r)
				return
			}
			if !strings.HasSuffix(h, sb) {
				continue
			}
			prefix := strings.TrimSuffix(h, sb)
			// agent.<zone>.sandbox.<suffix> -> holder's agent HTTP front door
			// (Host rewritten to agent.<zone>.<zoneDomain>).
			if zname, isAgent := strings.CutPrefix(prefix, "agent."); isAgent {
				if validZoneName(zname) {
					r.Host = "agent." + zname + "." + domain
					ag.ServeHTTP(w, r)
					return
				}
				break
			}
			name, port, ok := parseZoneHost(prefix)
			if !ok {
				break
			}
			if port == "80" {
				r.Host = name + "." + domain
			} else {
				r.Host = port + "--" + name + "." + domain
			}
			gw.ServeHTTP(w, r)
			return
		}
		http.Error(w, "Not Found", http.StatusNotFound)
	})
}

// gatewayProxy is the zone network gateway HTTP server inside the holder
// netns. It listens on 10.200.0.1:80 and routes by Host to the registered
// zone's IP:<port>. Only exact registered names match; there is no numeric
// zero-padding alias.
func (d *Daemon) gatewayProxy() http.Handler {
	domain := zoneDomain()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if isIPHost(host) {
			http.Error(w, "Forbidden: IP access is not allowed; use <port>--<zone>."+domain+" or <zone>."+domain, http.StatusForbidden)
			return
		}
		h := strings.ToLower(hostOnly(host))
		suffix := "." + domain
		if !strings.HasSuffix(h, suffix) {
			http.Error(w, "Not Found", http.StatusNotFound)
			return
		}
		name, port, ok := parseZoneHost(strings.TrimSuffix(h, suffix))
		if !ok {
			http.Error(w, "Not Found", http.StatusNotFound)
			return
		}
		z := d.zones.Get(name)
		if z == nil {
			http.Error(w, "Not Found: unknown zone", http.StatusNotFound)
			return
		}
		target := net.JoinHostPort(z.IP(), port)
		newReverseProxy(target).ServeHTTP(w, r)
	})
}
