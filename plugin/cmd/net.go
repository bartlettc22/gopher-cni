package cmd

import (
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"syscall"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/vishvananda/netlink"
	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

const (
	// wgOverhead is the most that WireGuard adds to a packet: 40 bytes for the outer IPv6
	// header (20 for IPv4), 8 for UDP, 16 for WireGuard's header and 16 for the auth tag.
	wgOverhead = 80

	// maxPathMTU limits the MTU that is detected. The network's own MTU can be larger, for
	// example with jumbo frames, but the internet beyond it usually supports only 1500.
	maxPathMTU = 1500
)

// Sets up a Wireguard interface inside the container that sends its encrypted traffic through the
// host's network. A Wireguard interface always uses the network namespace it was created from for
// that traffic, whichever namespace the interface itself is in. This makes it independent of the
// container's original interface, which is left intact but could safely be removed if not needed.
// If mtu is 0, it is derived from the host's routes to the peers.
// Must be called from the host network namespace.
func setupWGViaHost(netNSName, wgIfaceName string, wgConfig *wgtypes.Config, wgAddrs []*netlink.Addr, protectedNets []*net.IPNet, splitTunnelCIDRs []*net.IPNet, mtu int, log *slog.Logger) error {

	// 1. Obtain handle to the destination (container) network namespace
	containerNS, err := ns.GetNS(netNSName)
	if err != nil {
		return fmt.Errorf("failed to get container network namespace: %w", err)
	}
	defer containerNS.Close()

	// The tunnel's own traffic uses the host's routes, so they determine the MTU
	if mtu == 0 {
		if mtu, err = tunnelMTU(hostPeerRoutes(wgConfig.Peers, log)); err != nil {
			return err
		}
		log.Debug("detected tunnel MTU", "mtu", mtu)
	}

	// 2. Create the link from the host network namespace, but directly in the container's.
	// It never exists on the host, so pods starting at the same time can't collide and a
	// failure leaves nothing behind there. It gets a temporary name because some kernels
	// refuse a name that is in use on the host, even though the link is not created there.
	tmpName := "gcni" + rand.Text()[:8] // at most 15 characters
	if err := netlink.LinkAdd(&netlink.Wireguard{
		LinkAttrs: netlink.LinkAttrs{
			Name:      tmpName,
			Namespace: netlink.NsFd(containerNS.Fd()),
		},
	}); err != nil {
		return fmt.Errorf("failed to add wireguard link to network namespace %q: %w", netNSName, err)
	}

	// Perform remaining operations in the destination (container) network namespace
	return containerNS.Do(func(_ ns.NetNS) error {
		// 3. Give the link its final name
		link, err := netlink.LinkByName(tmpName)
		if err != nil {
			return fmt.Errorf("failed to find wireguard link %q: %w", tmpName, err)
		}
		if err := netlink.LinkSetName(link, wgIfaceName); err != nil {
			return fmt.Errorf("failed to rename wireguard link %q to %q: %w", tmpName, wgIfaceName, err)
		}
		wgLink := &netlink.Wireguard{
			LinkAttrs: netlink.LinkAttrs{
				Name:  wgIfaceName,
				Index: link.Attrs().Index,
			},
		}

		// 4. Capture the original default route before WireGuard replaces it
		origDefault, err := defaultRoute()
		if err != nil {
			return fmt.Errorf("failed to get default route: %w", err)
		}

		// 5. Configure the WireGuard interface and set it as the default route
		if err := setupWG(wgLink, wgIfaceName, wgConfig, wgAddrs, mtu); err != nil {
			return err
		}
		if err := replaceDefaultRoute(wgLink); err != nil {
			return err
		}
		if err := blockIPv6(); err != nil {
			return err
		}
		if err := addProtectedRoutes(wgLink, protectedNets); err != nil {
			return err
		}

		// 6. Policy route: replies to connections that arrived on eth0 go back out eth0.
		if err := addEth0ReturnRoute(origDefault); err != nil {
			return err
		}

		if err := addSplitTunnelRoutes(origDefault, splitTunnelCIDRs); err != nil {
			return err
		}

		// 7. Nothing else may leave through eth0. This depends on the routes added above.
		return blockEth0Bypass(origDefault.LinkIndex)
	})
}

// Sets up a Wireguard interface directly inside the container network namespace.
// This creates a Wireguard interface that routes through the container's original interface.
// The original interface must be left intact for connectivity.
// If mtu is 0, it is derived from the container's original default route.
func setupWGViaContainer(netNSName, wgIfaceName string, wgConfig *wgtypes.Config, wgAddrs []*netlink.Addr, protectedNets []*net.IPNet, splitTunnelCIDRs []*net.IPNet, mtu int, log *slog.Logger) error {

	// 1. Obtain handle to the destination (container) network namespace
	containerNS, err := ns.GetNS(netNSName)
	if err != nil {
		return fmt.Errorf("failed to get container network namespace: %w", err)
	}
	defer containerNS.Close()

	// Perform all operations in the destination (container) network namespace
	return containerNS.Do(func(_ ns.NetNS) error {

		// 2. Add the wireguard link (interface) to the container network namespace
		wgLink := &netlink.Wireguard{
			LinkAttrs: netlink.LinkAttrs{
				Name: wgIfaceName,
			},
		}
		if err := netlink.LinkAdd(wgLink); err != nil {
			return fmt.Errorf("failed to add wireguard link to container network namespace: %v", err)
		}

		// 3. Add routes for peer endpoints through the current default interface
		// This ensure tunnel traffic can exit the container
		defaultRoute, err := defaultRoute()
		if err != nil {
			return fmt.Errorf("failed to get default route: %w", err)
		}
		routes, err := peerEndpointRoutes(wgConfig.Peers, defaultRoute, log)
		if err != nil {
			return err
		}
		for _, route := range routes {
			log.Debug("adding peer route", "peer", route.Dst.IP.String())
			if err := netlink.RouteAdd(route); err != nil {
				return fmt.Errorf("failed to add route for peer %q: %v", route.Dst.IP.String(), err)
			}
		}

		if mtu == 0 {
			if mtu, err = tunnelMTU([]netlink.Route{*defaultRoute}); err != nil {
				return err
			}
			log.Debug("detected tunnel MTU", "mtu", mtu)
		}

		// 4. Configure the WireGuard interface and set it as the default route
		if err := setupWG(wgLink, wgIfaceName, wgConfig, wgAddrs, mtu); err != nil {
			return err
		}
		if err := replaceDefaultRoute(wgLink); err != nil {
			return err
		}
		if err := blockIPv6(); err != nil {
			return err
		}
		if err := addProtectedRoutes(wgLink, protectedNets); err != nil {
			return err
		}

		// 5. Policy route: replies to connections that arrived on eth0 go back out eth0.
		if err := addEth0ReturnRoute(defaultRoute); err != nil {
			return err
		}

		if err := addSplitTunnelRoutes(defaultRoute, splitTunnelCIDRs); err != nil {
			return err
		}

		// 6. Nothing else may leave through eth0. This depends on the routes added above.
		return blockEth0Bypass(defaultRoute.LinkIndex)
	})
}

// peerEndpointRoutes returns a /32 host route via the original default route for
// each peer endpoint, so that tunnel traffic can leave the pod once the default
// route points at the WireGuard interface. Peers without an endpoint are skipped:
// they are valid in WireGuard (the peer connects in to us) and need no route.
// IPv6 endpoints are rejected because only IPv4 is supported.
func peerEndpointRoutes(peers []wgtypes.PeerConfig, defaultRoute *netlink.Route, log *slog.Logger) ([]*netlink.Route, error) {
	var routes []*netlink.Route
	for _, peer := range peers {
		if peer.Endpoint == nil || peer.Endpoint.IP == nil {
			log.Debug("peer has no endpoint; skipping peer route", "peer", peer.PublicKey.String())
			continue
		}
		ip := peer.Endpoint.IP.To4()
		if ip == nil {
			return nil, fmt.Errorf("peer %s has IPv6 endpoint %s; only IPv4 endpoints are supported", peer.PublicKey.String(), peer.Endpoint.IP)
		}
		routes = append(routes, &netlink.Route{
			LinkIndex: defaultRoute.LinkIndex,
			Dst:       &net.IPNet{IP: ip, Mask: net.CIDRMask(32, 32)},
			Gw:        defaultRoute.Gw,
			MTU:       defaultRoute.MTU,
		})
	}
	return routes, nil
}

// hostPeerRoutes returns the route to each peer endpoint from the current network
// namespace. Peers without an endpoint, or that can't be reached at the moment, are
// skipped: neither prevents the tunnel from being set up.
func hostPeerRoutes(peers []wgtypes.PeerConfig, log *slog.Logger) []netlink.Route {
	var routes []netlink.Route
	for _, peer := range peers {
		if peer.Endpoint == nil || peer.Endpoint.IP == nil {
			continue
		}
		found, err := netlink.RouteGet(peer.Endpoint.IP)
		if err != nil {
			log.Debug("no route to peer; ignoring it for the tunnel MTU", "peer", peer.Endpoint.IP.String(), "error", err)
			continue
		}
		routes = append(routes, found...)
	}
	return routes
}

// tunnelMTU returns the largest MTU for the tunnel with which its encrypted packets fit
// all the given routes. Some CNIs, such as Cilium, set the MTU of the pod network on the
// route instead of the interface. Must be called from the routes' network namespace.
func tunnelMTU(routes []netlink.Route) (int, error) {
	mtu := maxPathMTU
	for _, r := range routes {
		link, err := netlink.LinkByIndex(r.LinkIndex)
		if err != nil {
			return 0, fmt.Errorf("failed to get link (index %d) to detect the tunnel MTU: %w", r.LinkIndex, err)
		}
		mtu = min(mtu, link.Attrs().MTU)
		if r.MTU > 0 {
			mtu = min(mtu, r.MTU)
		}
	}
	return mtu - wgOverhead, nil
}

// setupWG configures a WireGuard interface: assigns the address, loads keys/peers,
// sets the MTU, and brings the link up. Route management is left to the caller.
// Must be called from within the target network namespace.
func setupWG(wgLink *netlink.Wireguard, wgIfaceName string, wgConfig *wgtypes.Config, wgAddrs []*netlink.Addr, mtu int) error {

	// 1. Assign all IPv4 addresses to the wireguard interface
	for _, addr := range wgAddrs {
		if err := netlink.AddrAdd(wgLink, addr); err != nil {
			return fmt.Errorf("failed to add addr %q: %v", addr.String(), err)
		}
	}

	// 2. Configure WireGuard specifics (keys, peers, etc.)
	client, err := wgctrl.New()
	if err != nil {
		return fmt.Errorf("failed to create wgctrl client: %v", err)
	}
	defer client.Close()

	if err := client.ConfigureDevice(wgIfaceName, *wgConfig); err != nil {
		return fmt.Errorf("failed to configure wireguard interface%q: %v", wgIfaceName, err)
	}

	// 3. Set MTU before bringing the interface up.
	if err := netlink.LinkSetMTU(wgLink, mtu); err != nil {
		return fmt.Errorf("failed to set MTU %d on wireguard interface: %w", mtu, err)
	}

	// 4. Bring the interface up
	if err := netlink.LinkSetUp(wgLink); err != nil {
		return fmt.Errorf("failed to set link up: %v", err)
	}

	return nil
}

func replaceDefaultRoute(wgLink *netlink.Wireguard) error {
	_, defaultDst, err := net.ParseCIDR("0.0.0.0/0")
	if err != nil {
		return fmt.Errorf("failed to parse default route CIDR: %v", err)
	}
	if err := netlink.RouteReplace(&netlink.Route{
		LinkIndex: wgLink.Attrs().Index,
		Dst:       defaultDst,
		Scope:     netlink.SCOPE_LINK,
	}); err != nil {
		return fmt.Errorf("failed to replace default route: %v", err)
	}
	return nil
}

// blockIPv6 stops the pod's IPv6 traffic from bypassing the tunnel, which only carries
// IPv4. It replaces the IPv6 default routes with one that rejects traffic. More specific
// routes, such as the pod's own subnet, are kept, as they are for IPv4.
//
// It does this even if the pod has no IPv6 address, because it could still get one and a
// default route later, from a router advertisement. The metric makes this route win then.
//
// The route is of type unreachable rather than blackhole, because connections over a
// blackhole route fail with "invalid argument", which applications may not expect.
func blockIPv6() error {
	defaultDst := &net.IPNet{IP: net.IPv6zero, Mask: net.CIDRMask(0, 128)}

	// The original routes would still be used by sockets that are bound to an interface
	for {
		err := netlink.RouteDel(&netlink.Route{Dst: defaultDst})
		if errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.ENOENT) {
			break // none left; which error this is depends on the kernel version
		}
		if errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.EAFNOSUPPORT) {
			return nil // the kernel has no IPv6
		}
		if err != nil {
			return fmt.Errorf("failed to delete IPv6 default route: %w", err)
		}
	}

	if err := netlink.RouteAdd(&netlink.Route{
		Dst:      defaultDst,
		Type:     syscall.RTN_UNREACHABLE,
		Priority: 1,
	}); err != nil {
		return fmt.Errorf("failed to add unreachable IPv6 default route: %w", err)
	}
	return nil
}

// addProtectedRoutes installs explicit routes for WireGuard addresses and DNS servers
// via the WireGuard interface, ensuring they are not captured by any split-tunnel routes.
// A route that already exists on the WireGuard interface is kept: the kernel adds one
// for the subnet of each interface address with a prefix shorter than /32.
func addProtectedRoutes(wgLink *netlink.Wireguard, nets []*net.IPNet) error {
	for _, n := range nets {
		err := netlink.RouteAdd(&netlink.Route{
			LinkIndex: wgLink.Attrs().Index,
			Dst:       n,
			Scope:     netlink.SCOPE_LINK,
		})
		if errors.Is(err, syscall.EEXIST) {
			existing, listErr := netlink.RouteListFiltered(netlink.FAMILY_V4,
				&netlink.Route{LinkIndex: wgLink.Attrs().Index, Dst: n}, netlink.RT_FILTER_OIF|netlink.RT_FILTER_DST)
			if listErr != nil {
				return fmt.Errorf("failed to list routes for %s: %w", n, listErr)
			}
			if len(existing) > 0 {
				continue
			}
		}
		if err != nil {
			return fmt.Errorf("failed to add protected route for %s: %w", n, err)
		}
	}
	return nil
}

func addSplitTunnelRoutes(origDefault *netlink.Route, cidrs []*net.IPNet) error {
	for _, cidr := range cidrs {
		if err := netlink.RouteAdd(&netlink.Route{
			LinkIndex: origDefault.LinkIndex,
			Dst:       cidr,
			Gw:        origDefault.Gw,
			MTU:       origDefault.MTU,
		}); err != nil {
			return fmt.Errorf("failed to add split-tunnel route for %s: %v", cidr, err)
		}
	}
	return nil
}

func defaultRoute() (*netlink.Route, error) {
	routes, err := netlink.RouteList(nil, netlink.FAMILY_V4)
	if err != nil {
		return nil, fmt.Errorf("failed to get default route: %w", err)
	}
	for _, r := range routes {
		if r.Dst == nil || r.Dst.String() == "0.0.0.0/0" {
			return &r, nil
		}
	}
	return nil, fmt.Errorf("no default route found")
}
