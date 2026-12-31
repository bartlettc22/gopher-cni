package wireguard

import (
	"net"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

type Config struct {
	WGConfig  *wgtypes.Config
	Addresses []*net.IPNet // all IPv4 addresses from the [Interface] Address field, with their host part
	DNS       []net.IP     // IPv4 DNS servers from the [Interface] DNS field
	MTU       int          // from the [Interface] MTU field, or 0 if it is not set
}

// ProtectedNets returns the networks that must route via the WireGuard interface
// regardless of split-tunnel config: the subnet of each interface address plus a /32 host
// route for each IPv4 DNS server.
func (c *Config) ProtectedNets() []*net.IPNet {
	nets := make([]*net.IPNet, 0, len(c.Addresses)+len(c.DNS))
	for _, addr := range c.Addresses {
		nets = append(nets, &net.IPNet{IP: addr.IP.Mask(addr.Mask), Mask: addr.Mask})
	}
	for _, ip := range c.DNS {
		if ip.To4() != nil {
			nets = append(nets, &net.IPNet{IP: ip, Mask: net.CIDRMask(32, 32)})
		}
	}
	return nets
}
