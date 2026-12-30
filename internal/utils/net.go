package utils

import (
	"fmt"
	"net"
	"strings"
)

// ParseIPOrCIDRList parses a comma-separated list of IP addresses and CIDR
// blocks. Plain IP addresses are returned as /32 (IPv4) or /128 (IPv6) host
// routes. Returns an error if any token is neither a valid IP nor a valid CIDR.
func ParseIPOrCIDRList(raw string) ([]*net.IPNet, error) {
	nets, err := ParseIPPrefixList(raw)
	if err != nil {
		return nil, err
	}
	for _, n := range nets {
		n.IP = n.IP.Mask(n.Mask)
	}
	return nets, nil
}

// ParseIPPrefixList is like ParseIPOrCIDRList, but keeps the host part of each
// address: 10.0.0.2/24 stays 10.0.0.2/24 instead of becoming 10.0.0.0/24. Use it
// for addresses that are assigned to an interface.
func ParseIPPrefixList(raw string) ([]*net.IPNet, error) {
	var nets []*net.IPNet
	for _, s := range strings.Split(raw, ",") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if strings.Contains(s, "/") {
			ip, cidr, err := net.ParseCIDR(s)
			if err != nil {
				return nil, fmt.Errorf("invalid CIDR %q: %w", s, err)
			}
			nets = append(nets, &net.IPNet{IP: ip, Mask: cidr.Mask})
		} else {
			ip := net.ParseIP(s)
			if ip == nil {
				return nil, fmt.Errorf("invalid IP address %q", s)
			}
			bits := 32
			if ip.To4() == nil {
				bits = 128
			}
			nets = append(nets, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
		}
	}
	return nets, nil
}
