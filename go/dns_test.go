package main

import "testing"

func TestZoneForQueryPortPrefix(t *testing.T) {
	zones := map[string]bool{"tal": true, "zone001": true}
	s := &dnsServer{domain: "zonelocal", exists: func(name string) bool { return zones[name] }}

	cases := []struct {
		qname string
		zone  string
		ok    bool
	}{
		{"tal.zonelocal.", "tal", true},
		{"8080--tal.zonelocal.", "tal", true},
		{"tal", "tal", true},
		{"8080--tal", "tal", true},
		{"zone001.zonelocal.", "zone001", true},
		{"443--zone001.zonelocal.", "zone001", true},
		{"unknown.zonelocal.", "", false},
		{"8080--unknown.zonelocal.", "", false},
		{"notaport--tal.zonelocal.", "", false},
		{"zonelocal.", "", false},
		{"tal.example.com.", "", false},
	}
	for _, tc := range cases {
		zone, ok := s.zoneForQuery(tc.qname)
		if zone != tc.zone || ok != tc.ok {
			t.Errorf("zoneForQuery(%q) = (%q, %v), want (%q, %v)", tc.qname, zone, ok, tc.zone, tc.ok)
		}
	}
}
