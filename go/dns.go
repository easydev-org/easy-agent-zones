package main

import (
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/miekg/dns"
)

type dnsServer struct {
	addr     string
	upstream string
	gwIP     net.IP
	domain   string
	exists   func(string) bool
	udp      *dns.Server
	tcp      *dns.Server
}

func newDNSServer(addr, upstream, gwIP string, exists func(string) bool) *dnsServer {
	if _, _, err := net.SplitHostPort(upstream); err != nil {
		upstream = net.JoinHostPort(upstream, "53")
	}
	return &dnsServer{
		addr:     addr,
		upstream: upstream,
		gwIP:     net.ParseIP(gwIP).To4(),
		domain:   zoneDomain(),
		exists:   exists,
	}
}

// zoneForQuery returns the zone name if qname is either "<name>.<domain>",
// "<port>--<name>.<domain>", or a bare registered zone name (with optional
// "<port>--" prefix). Only registered names match: there is no zero-padding
// or hyphen alias (zone2 != zone002 != zone-002).
func (s *dnsServer) zoneForQuery(qname string) (string, bool) {
	name := strings.ToLower(strings.TrimSuffix(qname, "."))
	suffix := "." + s.domain
	check := func(label string) (string, bool) {
		zone, _, ok := parseZoneHost(label)
		if !ok || s.exists == nil || !s.exists(zone) {
			return "", false
		}
		return zone, true
	}
	if strings.HasSuffix(name, suffix) {
		label := strings.TrimSuffix(name, suffix)
		if label == "" || strings.Contains(label, ".") {
			return "", false
		}
		return check(label)
	}
	if name == s.domain {
		return "", false
	}
	if !strings.Contains(name, ".") {
		return check(name)
	}
	return "", false
}

func (s *dnsServer) handle(w dns.ResponseWriter, r *dns.Msg) {
	if len(r.Question) == 0 {
		_ = w.WriteMsg(new(dns.Msg).SetRcode(r, dns.RcodeFormatError))
		return
	}
	q := r.Question[0]
	name := strings.ToLower(strings.TrimSuffix(q.Name, "."))
	inDomain := name == s.domain || strings.HasSuffix(name, "."+s.domain)

	if _, ok := s.zoneForQuery(q.Name); ok {
		m := new(dns.Msg)
		m.SetReply(r)
		m.Authoritative = true
		m.RecursionAvailable = true
		if q.Qtype == dns.TypeA {
			m.Answer = append(m.Answer, &dns.A{
				Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
				A:   s.gwIP,
			})
		}
		_ = w.WriteMsg(m)
		return
	}
	if inDomain {
		// Unknown zone name inside the private domain: answer NXDOMAIN
		// authoritatively instead of leaking the query to the upstream DNS.
		m := new(dns.Msg)
		m.SetRcode(r, dns.RcodeNameError)
		m.Authoritative = true
		_ = w.WriteMsg(m)
		return
	}

	// Forward everything else to the upstream resolver.
	c := &dns.Client{Net: "udp", Timeout: 4 * time.Second}
	resp, _, err := c.Exchange(r, s.upstream)
	if err != nil {
		c2 := &dns.Client{Net: "tcp", Timeout: 4 * time.Second}
		resp, _, err = c2.Exchange(r, s.upstream)
	}
	if err != nil || resp == nil {
		m := new(dns.Msg)
		m.SetRcode(r, dns.RcodeServerFailure)
		_ = w.WriteMsg(m)
		return
	}
	resp.Id = r.Id
	_ = w.WriteMsg(resp)
}

func (s *dnsServer) start() error {
	mux := dns.NewServeMux()
	mux.HandleFunc(".", s.handle)

	pc, err := net.ListenPacket("udp", s.addr)
	if err != nil {
		return fmt.Errorf("dns udp listen %s: %w", s.addr, err)
	}
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		_ = pc.Close()
		return fmt.Errorf("dns tcp listen %s: %w", s.addr, err)
	}
	s.udp = &dns.Server{PacketConn: pc, Handler: mux}
	s.tcp = &dns.Server{Listener: ln, Handler: mux}
	go func() { _ = s.udp.ActivateAndServe() }()
	go func() { _ = s.tcp.ActivateAndServe() }()
	return nil
}

func (s *dnsServer) stop() {
	if s.udp != nil {
		_ = s.udp.Shutdown()
	}
	if s.tcp != nil {
		_ = s.tcp.Shutdown()
	}
}
