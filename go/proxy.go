package main

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var (
	// 8080--zone-002.zonelocal
	gwPortRe = regexp.MustCompile(`^(?P<p>[0-9]+)--zone-?0*(?P<z>[0-9]+)\.zonelocal(?::[0-9]+)?$`)
	// zone-002.zonelocal
	gwZoneRe = regexp.MustCompile(`^zone-?0*(?P<z>[0-9]+)\.zonelocal(?::[0-9]+)?$`)
)

// podHostPatterns builds the Host regexps for the configurable public sandbox
// domains: <port>--zoneNNN.sandbox.<suffix> and zoneNNN.sandbox.<suffix>.
func podHostPatterns() (portRe, zoneRe *regexp.Regexp) {
	var suffixes []string
	for _, d := range sandboxDomainSuffixes() {
		suffixes = append(suffixes, regexp.QuoteMeta(d))
	}
	alt := strings.Join(suffixes, "|")
	portRe = regexp.MustCompile(`^(?P<p>[0-9]+)--zone-?0*(?P<z>[0-9]+)\.sandbox\.(?:` + alt + `)(?::[0-9]+)?$`)
	zoneRe = regexp.MustCompile(`^zone-?0*(?P<z>[0-9]+)\.sandbox\.(?:` + alt + `)(?::[0-9]+)?$`)
	return
}

// hostOnly strips an optional :port from a Host header value.
func hostOnly(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return strings.Trim(host, "[]")
}

// isIPHost reports whether a Host header is a bare IP literal (IPv4 or IPv6)
// rather than a DNS name. Requests addressed to the gateway by IP are refused:
// zones may only reach other zones through *.zonelocal host names.
func isIPHost(host string) bool {
	if host == "" {
		return true
	}
	return net.ParseIP(hostOnly(host)) != nil
}

func isOpencodeHost(host string) bool {
	host = strings.ToLower(host)
	if i := strings.LastIndex(host, ":"); i >= 0 {
		host = host[:i]
	}
	for _, d := range sandboxDomainSuffixes() {
		if host == "opencode.sandbox."+strings.ToLower(d) {
			return true
		}
	}
	return false
}

// newReverseProxy builds a streaming-friendly reverse proxy to target (host:port).
// It does not rewrite the request Host; callers can mutate r.Host beforehand.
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

// podProxy is the in-pod HTTP front door (old sandbox-caddy). It rewrites
// *.sandbox.<domain> hosts to *.zonelocal and forwards to the gateway
// (10.200.0.1:80), and forwards opencode.sandbox.<domain> to the opencode upstream.
func podProxy(gateway, opencode string) http.Handler {
	gw := newReverseProxy(gateway)
	oc := newReverseProxy(opencode)
	portRe, zoneRe := podHostPatterns()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if isIPHost(host) {
			http.Error(w, "Forbidden: IP access is not allowed; use a *.zonelocal host name", http.StatusForbidden)
			return
		}
		if m := portRe.FindStringSubmatch(host); m != nil {
			r.Host = m[1] + "--zone" + m[2] + ".zonelocal"
			gw.ServeHTTP(w, r)
			return
		}
		if m := zoneRe.FindStringSubmatch(host); m != nil {
			r.Host = "zone" + m[1] + ".zonelocal"
			gw.ServeHTTP(w, r)
			return
		}
		if isOpencodeHost(host) {
			oc.ServeHTTP(w, r)
			return
		}
		http.Error(w, "Not Found", http.StatusNotFound)
	})
}

// gatewayProxy is the zone network gateway HTTP server (old gateway-caddy).
// It listens on 10.200.0.1:80 inside the holder netns and routes by Host to
// 10.200.<z>.2:<port>.
func gatewayProxy() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if isIPHost(host) {
			http.Error(w, "Forbidden: IP access is not allowed; use <port>--zoneNNN.zonelocal or zoneNNN.zonelocal", http.StatusForbidden)
			return
		}
		if m := gwPortRe.FindStringSubmatch(host); m != nil {
			newReverseProxy(fmt.Sprintf("%s.%s.2:%s", zoneSubnet, m[2], m[1])).ServeHTTP(w, r)
			return
		}
		if m := gwZoneRe.FindStringSubmatch(host); m != nil {
			newReverseProxy(fmt.Sprintf("%s.%s.2:80", zoneSubnet, m[1])).ServeHTTP(w, r)
			return
		}
		http.Error(w, "Not Found", http.StatusNotFound)
	})
}
