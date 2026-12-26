package main

import (
	"encoding/binary"
	"fmt"
	"net"
	"strings"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"
)

// zoneTableName returns an nftables table name unique to this zone subnet so a
// second (test) instance does not overwrite the production SNAT table in the
// pod netns.
func zoneTableName() string {
	return "zones_" + strings.ReplaceAll(zoneSubnet, ".", "_")
}

func nftIfname(name string) []byte {
	b := make([]byte, 16)
	copy(b, name)
	return b
}

// nftEnsureSNAT installs an nftables table "zones" in the current netns with:
//   - postrouting NAT chain: masquerade traffic from the zone subnet(s) leaving via oifname
//   - forward filter chain: accept in/out traffic for the zone subnet
//
// It is idempotent: an existing table with the same name is deleted first.
func nftEnsureSNAT(tableName, oifname string, srcNets []*net.IPNet) error {
	c, err := nftables.New()
	if err != nil {
		return fmt.Errorf("nftables.New: %w", err)
	}
	if tables, err := c.ListTables(); err == nil {
		for _, t := range tables {
			if t.Name == tableName && t.Family == nftables.TableFamilyIPv4 {
				c.DelTable(t)
			}
		}
	}

	table := c.AddTable(&nftables.Table{Family: nftables.TableFamilyIPv4, Name: tableName})

	post := c.AddChain(&nftables.Chain{
		Name:     "postrouting",
		Table:    table,
		Type:     nftables.ChainTypeNAT,
		Hooknum:  nftables.ChainHookPostrouting,
		Priority: nftables.ChainPriorityNATSource,
	})
	for _, n := range srcNets {
		ip4 := n.IP.To4()
		if ip4 == nil {
			continue
		}
		mask := n.Mask
		if len(mask) == net.IPv6len {
			mask = mask[12:]
		}
		c.AddRule(&nftables.Rule{
			Table: table,
			Chain: post,
			Exprs: []expr.Any{
				&expr.Meta{Key: expr.MetaKeyOIFNAME, Register: 1},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: nftIfname(oifname)},
				&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 12, Len: 4},
				&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: mask, Xor: []byte{0, 0, 0, 0}},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: ip4},
				&expr.Masq{},
			},
		})
	}

	fwd := c.AddChain(&nftables.Chain{
		Name:     "forward",
		Table:    table,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookForward,
		Priority: nftables.ChainPriorityFilter,
	})
	for _, n := range srcNets {
		ip4 := n.IP.To4()
		if ip4 == nil {
			continue
		}
		mask := n.Mask
		if len(mask) == net.IPv6len {
			mask = mask[12:]
		}
		// saddr in net -> accept
		c.AddRule(&nftables.Rule{
			Table: table,
			Chain: fwd,
			Exprs: []expr.Any{
				&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 12, Len: 4},
				&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: mask, Xor: []byte{0, 0, 0, 0}},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: ip4},
				&expr.Verdict{Kind: expr.VerdictAccept},
			},
		})
		// daddr in net -> accept
		c.AddRule(&nftables.Rule{
			Table: table,
			Chain: fwd,
			Exprs: []expr.Any{
				&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 16, Len: 4},
				&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: mask, Xor: []byte{0, 0, 0, 0}},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: ip4},
				&expr.Verdict{Kind: expr.VerdictAccept},
			},
		})
	}
	return c.Flush()
}

// nftPodSNAT installs NAT + forward rules in the pod netns so traffic coming
// from the holder userns uplink (10.201.0.0/16 and 10.200.0.0/16) can leave via
// the pod's egress interface.
func nftPodSNAT(wan string) error {
	c, err := nftables.New()
	if err != nil {
		return err
	}
	tableName := zoneTableName()
	if tables, err := c.ListTables(); err == nil {
		for _, t := range tables {
			// Remove our own table, and the legacy shared "zones" table once.
			if (t.Name == tableName || t.Name == "zones") && t.Family == nftables.TableFamilyIPv4 {
				c.DelTable(t)
			}
		}
	}
	table := c.AddTable(&nftables.Table{Family: nftables.TableFamilyIPv4, Name: tableName})
	post := c.AddChain(&nftables.Chain{
		Name: "postrouting", Table: table, Type: nftables.ChainTypeNAT,
		Hooknum: nftables.ChainHookPostrouting, Priority: nftables.ChainPriorityNATSource,
	})
	for _, cidr := range []string{zoneSubnet + ".0.0/16", uplinkNet + ".0.0/16"} {
		n := mustCIDR(cidr)
		ip4 := n.IP.To4()
		mask := n.Mask
		if len(mask) == net.IPv6len {
			mask = mask[12:]
		}
		c.AddRule(&nftables.Rule{
			Table: table, Chain: post,
			Exprs: []expr.Any{
				&expr.Meta{Key: expr.MetaKeyOIFNAME, Register: 1},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: nftIfname(wan)},
				&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 12, Len: 4},
				&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: mask, Xor: []byte{0, 0, 0, 0}},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: ip4},
				&expr.Masq{},
			},
		})
	}
	fwd := c.AddChain(&nftables.Chain{
		Name: "forward", Table: table, Type: nftables.ChainTypeFilter,
		Hooknum: nftables.ChainHookForward, Priority: nftables.ChainPriorityFilter,
	})
	for _, cidr := range []string{zoneSubnet + ".0.0/16", uplinkNet + ".0.0/16"} {
		n := mustCIDR(cidr)
		ip4 := n.IP.To4()
		mask := n.Mask
		if len(mask) == net.IPv6len {
			mask = mask[12:]
		}
		c.AddRule(&nftables.Rule{
			Table: table, Chain: fwd,
			Exprs: []expr.Any{
				&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 12, Len: 4},
				&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: mask, Xor: []byte{0, 0, 0, 0}},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: ip4},
				&expr.Verdict{Kind: expr.VerdictAccept},
			},
		})
		c.AddRule(&nftables.Rule{
			Table: table, Chain: fwd,
			Exprs: []expr.Any{
				&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 16, Len: 4},
				&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: mask, Xor: []byte{0, 0, 0, 0}},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: ip4},
				&expr.Verdict{Kind: expr.VerdictAccept},
			},
		})
	}
	return c.Flush()
}

func mustCIDR(s string) *net.IPNet {
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		panic(err)
	}
	return n
}

var _ = binary.BigEndian
var _ = unix.NFTA_CHAIN_TABLE
