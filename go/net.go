package main

import (
	"fmt"
	"net"
	"os"
	"strings"

	"github.com/vishvananda/netlink"
)

// ---------- holder network setup ----------

func (d *Daemon) setupBridge() error {
	if l, err := netlink.LinkByName(bridgeName); err == nil {
		b, ok := l.(*netlink.Bridge)
		if !ok {
			return fmt.Errorf("%s exists but is not a bridge", bridgeName)
		}
		d.br = b
		return nil
	}
	brAttrs := netlink.LinkAttrs{Name: bridgeName}
	if zoneMTU > 0 {
		brAttrs.MTU = zoneMTU
	}
	br := &netlink.Bridge{LinkAttrs: brAttrs}
	if err := netlink.LinkAdd(br); err != nil {
		return fmt.Errorf("add bridge: %w", err)
	}
	addr, err := netlink.ParseAddr(bridgeIP + "/" + bridgeMask)
	if err != nil {
		return err
	}
	if err := netlink.AddrAdd(br, addr); err != nil && !isExist(err) {
		return fmt.Errorf("bridge addr: %w", err)
	}
	if err := netlink.LinkSetUp(br); err != nil {
		return fmt.Errorf("bridge up: %w", err)
	}
	d.br = br
	logf("created bridge %s %s/%s", bridgeName, bridgeIP, bridgeMask)
	return nil
}

func isExist(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "file exists") || strings.Contains(err.Error(), "already exists"))
}

func (d *Daemon) setupUplink() error {
	l, err := netlink.LinkByName(uplinkHolder)
	if err != nil {
		return fmt.Errorf("uplink %s not found: %w", uplinkHolder, err)
	}
	addr, _ := netlink.ParseAddr(uplinkIP + "/" + uplinkMask)
	has := false
	addrs, _ := netlink.AddrList(l, netlink.FAMILY_V4)
	for _, a := range addrs {
		if a.IP.Equal(addr.IP) {
			has = true
		}
	}
	if !has {
		if err := netlink.AddrAdd(l, addr); err != nil && !isExist(err) {
			return fmt.Errorf("uplink addr: %w", err)
		}
	}
	if err := netlink.LinkSetUp(l); err != nil {
		return fmt.Errorf("uplink up: %w", err)
	}
	if zoneMTU > 0 {
		if err := netlink.LinkSetMTU(l, zoneMTU); err != nil {
			logf("WARN: uplink mtu %d: %v", zoneMTU, err)
		}
	}
	defaultDst := &net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)}
	rt := &netlink.Route{
		LinkIndex: l.Attrs().Index,
		Dst:       defaultDst,
		Gw:        net.ParseIP(uplinkPodIP),
	}
	if err := netlink.RouteReplace(rt); err != nil {
		return fmt.Errorf("uplink default route: %w", err)
	}
	if err := nftEnsureSNAT(zoneTableName(), uplinkHolder, []*net.IPNet{mustCIDR(zoneSubnet + ".0.0/16"), mustCIDR(uplinkNet + ".0.0/16")}); err != nil {
		return fmt.Errorf("uplink nftables: %w", err)
	}
	logf("uplink configured: %s %s -> default via %s", uplinkHolder, uplinkIP, uplinkPodIP)
	return nil
}

// ---------- zone netns ----------

func (d *Daemon) ensureZoneNetns(z *Zone) (*os.File, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if f, ok := d.netns[z.Name]; ok {
		return f, nil
	}
	f, err := createNetns()
	if err != nil {
		return nil, err
	}
	d.netns[z.Name] = f
	return f, nil
}

func (d *Daemon) setupZoneVeth(z *Zone, f *os.File) error {
	vName, eName := fmt.Sprintf("v%d", z.ID), fmt.Sprintf("e%d", z.ID)
	if old, err := netlink.LinkByName(vName); err == nil {
		_ = netlink.LinkDel(old)
	}
	la := netlink.NewLinkAttrs()
	la.Name = vName
	veth := &netlink.Veth{LinkAttrs: la, PeerName: eName}
	if err := netlink.LinkAdd(veth); err != nil {
		return fmt.Errorf("add veth %s/%s: %w", vName, eName, err)
	}
	v, err := netlink.LinkByName(vName)
	if err != nil {
		return err
	}
	e, err := netlink.LinkByName(eName)
	if err != nil {
		return err
	}
	if err := netlink.LinkSetMaster(v, d.br); err != nil {
		return fmt.Errorf("set master: %w", err)
	}
	if err := netlink.LinkSetIsolated(v, true); err != nil {
		logf("WARN: zone %s: set isolated failed: %v", z.Name, err)
	}
	if zoneMTU > 0 {
		if err := netlink.LinkSetMTU(v, zoneMTU); err != nil {
			logf("WARN: zone %s: veth mtu %d: %v", z.Name, zoneMTU, err)
		}
	}
	if err := netlink.LinkSetUp(v); err != nil {
		return fmt.Errorf("up %s: %w", vName, err)
	}
	if err := netlink.LinkSetNsFd(e, int(f.Fd())); err != nil {
		return fmt.Errorf("move %s into zone netns: %w", eName, err)
	}
	h, err := handleFor(int(f.Fd()))
	if err != nil {
		return fmt.Errorf("netlink handle for zone %s: %w", z.Name, err)
	}
	defer h.Close()
	el, err := h.LinkByName(eName)
	if err != nil {
		return fmt.Errorf("zone %s: find %s: %w", z.Name, eName, err)
	}
	if zoneMTU > 0 {
		if err := h.LinkSetMTU(el, zoneMTU); err != nil {
			logf("WARN: zone %s: peer mtu %d: %v", z.Name, zoneMTU, err)
		}
	}
	if err := h.LinkSetUp(el); err != nil {
		return fmt.Errorf("zone %s: up %s: %w", z.Name, eName, err)
	}
	addr, _ := netlink.ParseAddr(z.IP() + "/" + bridgeMask)
	if err := h.AddrAdd(el, addr); err != nil && !isExist(err) {
		return fmt.Errorf("zone %s: addr: %w", z.Name, err)
	}
	def := &netlink.Route{
		LinkIndex: el.Attrs().Index,
		Dst:       &net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)},
		Gw:        net.ParseIP(bridgeIP),
	}
	if err := h.RouteReplace(def); err != nil {
		return fmt.Errorf("zone %s: default route: %w", z.Name, err)
	}
	return nil
}

func (d *Daemon) ensureZoneNet(z *Zone) error {
	d.mu.Lock()
	_, had := d.netns[z.Name]
	d.mu.Unlock()
	f, err := d.ensureZoneNetns(z)
	if err != nil {
		return err
	}
	if had {
		if _, err := netlink.LinkByName(fmt.Sprintf("v%d", z.ID)); err == nil {
			return nil
		}
	}
	return d.setupZoneVeth(z, f)
}
