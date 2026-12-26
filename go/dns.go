package main

import (
	"fmt"
	"net"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"
)

// zoneNameRe matches zone names that resolve to the gateway IP:
//
//	zone001.zonelocal, zone-001.zonelocal, zone-001, anything.zonelocal, zonelocal
var zoneNameRe = regexp.MustCompile(`^(?:[a-z0-9-]+\.)*zonelocal\.?$|^zone-?0*\d+\.?$`)

type dnsServer struct {
	addr     string
	upstream string
	gwIP     net.IP
	mu       sync.Mutex
	zoneIPs  map[string]net.IP
	udp      *dns.Server
	tcp      *dns.Server
}

func newDNSServer(addr, upstream, gwIP string) *dnsServer {
	if _, _, err := net.SplitHostPort(upstream); err != nil {
		upstream = net.JoinHostPort(upstream, "53")
	}
	s := &dnsServer{
		addr:     addr,
		upstream: upstream,
		gwIP:     net.ParseIP(gwIP).To4(),
		zoneIPs:  map[string]net.IP{},
	}
	for i := 1; i <= 1000; i++ {
		ip := net.ParseIP(fmt.Sprintf("%s.%d.2", zoneSubnet, i)).To4()
		s.zoneIPs[fmt.Sprintf("zone%03d", i)] = ip
		s.zoneIPs[fmt.Sprintf("zone-%03d", i)] = ip
	}
	return s
}

func (s *dnsServer) handle(w dns.ResponseWriter, r *dns.Msg) {
	if len(r.Question) == 0 {
		_ = w.WriteMsg(new(dns.Msg).SetRcode(r, dns.RcodeFormatError))
		return
	}
	q := r.Question[0]
	name := strings.ToLower(strings.TrimSuffix(q.Name, "."))
	isZone := zoneNameRe.MatchString(q.Name)

	if isZone {
		m := new(dns.Msg)
		m.SetReply(r)
		m.Authoritative = true
		m.RecursionAvailable = true
		if q.Qtype == dns.TypeA {
			target := s.gwIP
			// If we know an exact zoneN name, still resolve to gateway: zones
			// must only reach each other through the gateway (by hostname).
			if ip, ok := s.zoneIPs[name]; ok {
				target = s.gwIP
				_ = ip
			}
			m.Answer = append(m.Answer, &dns.A{
				Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
				A:   target,
			})
		}
		_ = w.WriteMsg(m)
		return
	}

	// Forward everything else to the upstream resolver.
	c := &dns.Client{Net: "udp", Timeout: 4 * time.Second}
	resp, _, err := c.Exchange(r, s.upstream)
	if err != nil {
		// Retry over TCP once (truncated / large answers, or flaky upstream).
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
