package cmd

import (
	"cmp"
	"fmt"
	"net"
	"slices"

	"github.com/containernetworking/plugins/pkg/utils/sysctl"
	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"github.com/vishvananda/netlink"
)

const (
	// eth0ReturnTable is the routing table for replies to connections that arrived on eth0
	eth0ReturnTable = 100

	// eth0ReturnMark is set on packets that belong to those connections. It is a single
	// bit, so that marks set by other software in the pod, such as a service mesh, are kept.
	eth0ReturnMark uint32 = 0x10000000

	// nftTableName is the nftables table that sets the mark
	nftTableName = "gopher-cni"

	// ctDirectionReply is IP_CT_DIR_REPLY in the kernel
	ctDirectionReply = 1

	// arpHookInput is NF_ARP_IN in the kernel. The hooks that the nftables package defines
	// are for IP, and have other numbers.
	arpHookInput = 0

	// Offsets of the addresses in the IPv4 header, and of the target address in ARP packets
	ipv4SrcOffset   = 12
	ipv4DstOffset   = 16
	arpTargetOffset = 24
)

// addEth0ReturnRoute installs policy routing to fix asymmetric routing after the default
// route is replaced by the tunnel's. Without this, replies to connections that arrived on
// eth0 from outside its subnet are sent into the tunnel, and never arrive.
//
// It must only apply to replies. A new outbound connection can also have eth0's address as
// its source, if the application binds to it, and would leave the pod unencrypted. Only
// connection tracking can tell the two apart, so nftables marks the replies, and the
// marked packets use a routing table with the original default route.
func addEth0ReturnRoute(origDefault *netlink.Route) error {
	eth0, err := netlink.LinkByIndex(origDefault.LinkIndex)
	if err != nil {
		return fmt.Errorf("failed to get eth0 link (index %d): %w", origDefault.LinkIndex, err)
	}

	addrs, err := netlink.AddrList(eth0, netlink.FAMILY_V4)
	if err != nil {
		return fmt.Errorf("failed to list eth0 addresses: %w", err)
	}
	var ips []net.IP
	for _, addr := range addrs {
		if ip := addr.IP.To4(); ip != nil {
			ips = append(ips, ip)
		}
	}

	// Preserve Gw and Scope from the original so the route is valid whether it
	// used a gateway IP or was link-scoped (on-link), and the MTU if it had one.
	_, defaultDst, _ := net.ParseCIDR("0.0.0.0/0")
	if err := netlink.RouteAdd(&netlink.Route{
		Table:     eth0ReturnTable,
		LinkIndex: origDefault.LinkIndex,
		Dst:       defaultDst,
		Gw:        origDefault.Gw,
		Scope:     origDefault.Scope,
		MTU:       origDefault.MTU,
	}); err != nil {
		return fmt.Errorf("failed to add eth0 return route to table %d: %w", eth0ReturnTable, err)
	}

	if err := markEth0Replies(eth0.Attrs().Index, ips); err != nil {
		return fmt.Errorf("failed to add nftables rules for replies on eth0 (the kernel must support nf_tables and nf_conntrack): %w", err)
	}

	// Use the mark in the reverse path filter too. If the filter is strict, it would
	// otherwise drop packets that arrive on eth0, as the route back is through the tunnel.
	if _, err := sysctl.Sysctl("net/ipv4/conf/"+eth0.Attrs().Name+"/src_valid_mark", "1"); err != nil {
		return fmt.Errorf("failed to enable src_valid_mark on eth0: %w", err)
	}

	mask := eth0ReturnMark
	for _, ip := range ips {
		rule := netlink.NewRule()
		rule.Table = eth0ReturnTable
		rule.Src = &net.IPNet{IP: ip, Mask: net.CIDRMask(32, 32)}
		rule.Mark = eth0ReturnMark
		rule.Mask = &mask
		if err := netlink.RuleAdd(rule); err != nil {
			return fmt.Errorf("failed to add ip rule for eth0 address %s: %w", ip, err)
		}
	}

	return nil
}

// markEth0Replies adds nftables rules that set eth0ReturnMark on packets that arrive on
// eth0 for one of its addresses, and on replies from those addresses. It is equivalent to:
//
//	table ip gopher-cni {
//	  chain prerouting {
//	    type filter hook prerouting priority mangle;
//	    iif eth0 ip daddr <ip> meta mark set meta mark | 0x10000000
//	  }
//	  chain output {
//	    type route hook output priority mangle;
//	    ip saddr <ip> ct direction reply meta mark set meta mark | 0x10000000
//	  }
//	}
//	table arp gopher-cni {
//	  chain input {
//	    type filter hook input priority filter;
//	    iif eth0 arp daddr ip <ip> meta mark set meta mark | 0x10000000
//	  }
//	}
//
// The marks on arriving packets are only for the reverse path filter, which also applies
// to ARP requests: the node can send them from an address outside eth0's subnet.
// A chain of type route makes the kernel look up the route again if the mark changes.
func markEth0Replies(eth0Index int, ips []net.IP) error {
	conn, err := nftables.New()
	if err != nil {
		return err
	}
	table := conn.AddTable(&nftables.Table{Family: nftables.TableFamilyIPv4, Name: nftTableName})
	prerouting := conn.AddChain(&nftables.Chain{
		Name: "prerouting", Table: table, Type: nftables.ChainTypeFilter,
		Hooknum: nftables.ChainHookPrerouting, Priority: nftables.ChainPriorityMangle,
	})
	output := conn.AddChain(&nftables.Chain{
		Name: "output", Table: table, Type: nftables.ChainTypeRoute,
		Hooknum: nftables.ChainHookOutput, Priority: nftables.ChainPriorityMangle,
	})

	arpTable := conn.AddTable(&nftables.Table{Family: nftables.TableFamilyARP, Name: nftTableName})
	arpInput := conn.AddChain(&nftables.Chain{
		Name: "input", Table: arpTable, Type: nftables.ChainTypeFilter,
		Hooknum: nftables.ChainHookRef(arpHookInput), Priority: nftables.ChainPriorityFilter,
	})

	matchIP := func(offset uint32, ip net.IP) []expr.Any {
		return []expr.Any{
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: offset, Len: net.IPv4len},
			&expr.Cmp{Register: 1, Op: expr.CmpOpEq, Data: ip.To4()},
		}
	}
	setMark := []expr.Any{
		&expr.Meta{Key: expr.MetaKeyMARK, Register: 1},
		// mark = (mark & ^bit) ^ bit
		&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4,
			Mask: binaryutil.NativeEndian.PutUint32(^eth0ReturnMark), Xor: binaryutil.NativeEndian.PutUint32(eth0ReturnMark)},
		&expr.Meta{Key: expr.MetaKeyMARK, SourceRegister: true, Register: 1},
	}

	for _, ip := range ips {
		arriving := func(ipOffset uint32) []expr.Any {
			return slices.Concat([]expr.Any{
				&expr.Meta{Key: expr.MetaKeyIIF, Register: 1},
				&expr.Cmp{Register: 1, Op: expr.CmpOpEq, Data: binaryutil.NativeEndian.PutUint32(uint32(eth0Index))},
			}, matchIP(ipOffset, ip), setMark)
		}
		conn.AddRule(&nftables.Rule{Table: table, Chain: prerouting, Exprs: arriving(ipv4DstOffset)})
		conn.AddRule(&nftables.Rule{Table: arpTable, Chain: arpInput, Exprs: arriving(arpTargetOffset)})

		conn.AddRule(&nftables.Rule{Table: table, Chain: output, Exprs: slices.Concat(matchIP(ipv4SrcOffset, ip), []expr.Any{
			&expr.Ct{Key: expr.CtKeyDIRECTION, Register: 1},
			&expr.Cmp{Register: 1, Op: expr.CmpOpEq, Data: []byte{ctDirectionReply}},
		}, setMark)})
	}
	return conn.Flush()
}

// blockEth0Bypass stops new connections from leaving through eth0, except to destinations
// that the pod's routes send there: the WireGuard endpoint, split-tunnel CIDRs and the
// pod's own subnet. Routing alone doesn't, because if a socket is bound to eth0 and there
// is no route through it, the kernel sends the packets there anyway, as if the destination
// were on the same network. Some CNIs, such as Calico, then deliver them.
//
// It must be called after all routes have been added. It is equivalent to:
//
//	table ip gopher-cni {
//	  chain postrouting {
//	    type filter hook postrouting priority filter;
//	    oif != eth0 accept
//	    ct direction reply accept
//	    ip daddr <route> accept    # or drop, if the route is through another interface
//	    ...
//	    drop
//	  }
//	}
func blockEth0Bypass(eth0Index int) error {
	routes, err := netlink.RouteList(nil, netlink.FAMILY_V4)
	if err != nil {
		return fmt.Errorf("failed to list routes: %w", err)
	}
	routes = slices.DeleteFunc(routes, func(r netlink.Route) bool { return prefixLen(r) == 0 })
	// The most specific route wins, as in the kernel. For example, a DNS server that must be
	// reached through the tunnel can be inside a split-tunnel CIDR.
	slices.SortStableFunc(routes, func(a, b netlink.Route) int {
		return cmp.Or(cmp.Compare(prefixLen(b), prefixLen(a)), cmp.Compare(a.Priority, b.Priority))
	})

	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("failed to open nftables connection: %w", err)
	}
	table := conn.AddTable(&nftables.Table{Family: nftables.TableFamilyIPv4, Name: nftTableName})
	chain := conn.AddChain(&nftables.Chain{
		Name: "postrouting", Table: table, Type: nftables.ChainTypeFilter,
		Hooknum: nftables.ChainHookPostrouting, Priority: nftables.ChainPriorityFilter,
	})
	addRule := func(verdict expr.VerdictKind, match ...expr.Any) {
		conn.AddRule(&nftables.Rule{Table: table, Chain: chain, Exprs: append(match, &expr.Verdict{Kind: verdict})})
	}

	addRule(expr.VerdictAccept,
		&expr.Meta{Key: expr.MetaKeyOIF, Register: 1},
		&expr.Cmp{Register: 1, Op: expr.CmpOpNeq, Data: binaryutil.NativeEndian.PutUint32(uint32(eth0Index))})
	addRule(expr.VerdictAccept,
		&expr.Ct{Key: expr.CtKeyDIRECTION, Register: 1},
		&expr.Cmp{Register: 1, Op: expr.CmpOpEq, Data: []byte{ctDirectionReply}})
	for _, r := range routes {
		verdict := expr.VerdictDrop
		if r.LinkIndex == eth0Index {
			verdict = expr.VerdictAccept
		}
		addRule(verdict,
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: ipv4DstOffset, Len: net.IPv4len},
			&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: net.IPv4len,
				Mask: net.CIDRMask(prefixLen(r), 32), Xor: make([]byte, net.IPv4len)},
			&expr.Cmp{Register: 1, Op: expr.CmpOpEq, Data: r.Dst.IP.Mask(r.Dst.Mask).To4()})
	}
	addRule(expr.VerdictDrop)

	if err := conn.Flush(); err != nil {
		return fmt.Errorf("failed to add nftables rules to block new connections on eth0: %w", err)
	}
	return nil
}

// prefixLen returns the length of the route's prefix, which is 0 for a default route
func prefixLen(r netlink.Route) int {
	if r.Dst == nil {
		return 0
	}
	ones, _ := r.Dst.Mask.Size()
	return ones
}
