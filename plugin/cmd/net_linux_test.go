package cmd

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"runtime"
	"sync"
	"syscall"
	"testing"

	"github.com/bartlettc22/gopher-cni/internal/wireguard"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

// enterNewNetNS moves the test into a new network namespace until it ends. It
// skips the test without the privileges to create one.
func enterNewNetNS(t *testing.T) {
	t.Helper()
	runtime.LockOSThread()
	orig, err := netns.Get()
	require.NoError(t, err)
	created, err := netns.New()
	if errors.Is(err, syscall.EPERM) {
		_ = orig.Close()
		runtime.UnlockOSThread()
		t.Skip("needs privileges to create a network namespace")
	}
	require.NoError(t, err)
	t.Cleanup(func() {
		// If this fails, the thread stays locked and is discarded with the test.
		if err := netns.Set(orig); err != nil {
			t.Errorf("failed to restore network namespace: %v", err)
			return
		}
		_ = created.Close()
		_ = orig.Close()
		runtime.UnlockOSThread()
	})
}

// newPodNetNS returns a network namespace with an eth0 and a default route, as the
// primary CNI would leave it. The current namespace is unchanged.
func newPodNetNS(t *testing.T) netns.NsHandle {
	t.Helper()
	host, err := netns.Get()
	require.NoError(t, err)
	defer host.Close()
	pod, err := netns.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pod.Close() })
	defer func() { require.NoError(t, netns.Set(host)) }()

	eth0 := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: "eth0"}, PeerName: "peer0"}
	require.NoError(t, netlink.LinkAdd(eth0))
	addr, err := netlink.ParseAddr("10.42.0.2/24")
	require.NoError(t, err)
	require.NoError(t, netlink.AddrAdd(eth0, addr))
	require.NoError(t, netlink.LinkSetUp(eth0))
	require.NoError(t, netlink.RouteAdd(&netlink.Route{LinkIndex: eth0.Attrs().Index, Gw: net.IPv4(10, 42, 0, 1)}))
	return pod
}

// Pods that start at the same time must not interfere with each other, nor with an
// interface of the same name on the host, as earlier versions could leave behind.
func TestSetupWGViaHost_Concurrent(t *testing.T) {
	enterNewNetNS(t)
	host, err := netns.Get()
	require.NoError(t, err)
	defer host.Close()
	if err := netlink.LinkAdd(&netlink.Wireguard{LinkAttrs: netlink.LinkAttrs{Name: "gcni0"}}); errors.Is(err, syscall.EOPNOTSUPP) {
		t.Skip("kernel has no WireGuard support")
	} else {
		require.NoError(t, err)
	}

	linkNames := func() (names []string) {
		links, err := netlink.LinkList()
		require.NoError(t, err)
		for _, link := range links {
			names = append(names, link.Attrs().Name)
		}
		return names
	}
	before := linkNames()

	const pods, basePort = 10, 51900
	podNS := make([]netns.NsHandle, pods)
	for i := range podNS {
		podNS[i] = newPodNetNS(t)
	}
	key, err := wgtypes.GeneratePrivateKey()
	require.NoError(t, err)

	errs := make([]error, pods)
	var wg sync.WaitGroup
	for i := range podNS {
		wg.Go(func() {
			// Never unlocked, so that the thread is discarded instead of being reused.
			runtime.LockOSThread()
			if errs[i] = netns.Set(host); errs[i] != nil {
				return
			}
			port := basePort + i
			addr := &netlink.Addr{IPNet: &net.IPNet{IP: net.IPv4(10, 0, 0, 2), Mask: net.CIDRMask(32, 32)}}
			errs[i] = setupWGViaHost(fmt.Sprintf("/proc/self/fd/%d", podNS[i]), "gcni0",
				&wgtypes.Config{PrivateKey: &key, ListenPort: &port}, []*netlink.Addr{addr}, nil, nil, 0, slog.New(slog.DiscardHandler))
		})
	}
	wg.Wait()

	// The tunnels' own traffic must use the host's network, so their sockets are there.
	hostSockets, err := os.ReadFile("/proc/thread-self/net/udp")
	require.NoError(t, err)
	for i := range podNS {
		require.NoError(t, errs[i], "pod %d", i)
		assert.Contains(t, string(hostSockets), fmt.Sprintf(":%04X ", basePort+i), "pod %d's WireGuard socket must be on the host", i)

		handle, err := netlink.NewHandleAt(podNS[i])
		require.NoError(t, err)
		link, err := handle.LinkByName("gcni0")
		require.NoError(t, err, "pod %d", i)
		routes, err := handle.RouteGet(net.IPv4(203, 0, 113, 7))
		require.NoError(t, err)
		assert.Equal(t, link.Attrs().Index, routes[0].LinkIndex, "pod %d's traffic must use the tunnel", i)
		handle.Close()
	}
	assert.Equal(t, before, linkNames(), "nothing must be left on the host")
}

// Traffic into the tunnel must use the configured host address as its source,
// whatever the prefix length.
func TestSetupWG_SourceAddress(t *testing.T) {
	key, err := wgtypes.GeneratePrivateKey()
	require.NoError(t, err)

	for _, tt := range []struct{ name, address string }{
		{"host address", "10.0.0.2/32"},
		{"subnet address", "10.0.0.2/24"},
		{"two addresses in one subnet", "10.0.0.2/24, 10.0.0.3/24"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			enterNewNetNS(t)
			cfg, err := wireguard.ParseConfig([]byte("[Interface]\nPrivateKey = " + key.String() +
				"\nAddress = " + tt.address + "\nDNS = 10.0.0.1\n"))
			require.NoError(t, err)
			var addrs []*netlink.Addr
			for _, a := range cfg.Addresses {
				addr, err := netlink.ParseAddr(a.String())
				require.NoError(t, err)
				addrs = append(addrs, addr)
			}

			link := &netlink.Wireguard{LinkAttrs: netlink.LinkAttrs{Name: "wgtest0"}}
			if err := netlink.LinkAdd(link); errors.Is(err, syscall.EOPNOTSUPP) {
				t.Skip("kernel has no WireGuard support")
			} else {
				require.NoError(t, err)
			}
			require.NoError(t, setupWG(link, "wgtest0", cfg.WGConfig, addrs, 1420))
			require.NoError(t, replaceDefaultRoute(link))
			require.NoError(t, addProtectedRoutes(link, cfg.ProtectedNets()))

			for _, dst := range []string{"10.0.0.1", "10.0.0.50", "203.0.113.7"} {
				routes, err := netlink.RouteGet(net.ParseIP(dst))
				require.NoError(t, err)
				require.NotEmpty(t, routes)
				assert.Equal(t, "10.0.0.2", routes[0].Src.String(), "source address for %s", dst)
				assert.Equal(t, link.Attrs().Index, routes[0].LinkIndex)
			}
		})
	}
}

// A protected route must not displace the route to a peer endpoint, which would
// send the tunnel's own traffic into the tunnel.
func TestAddProtectedRoutes_ConflictOnOtherInterface(t *testing.T) {
	enterNewNetNS(t)
	other := &netlink.Wireguard{LinkAttrs: netlink.LinkAttrs{Name: "other0"}}
	link := &netlink.Wireguard{LinkAttrs: netlink.LinkAttrs{Name: "wgtest0"}}
	for _, l := range []*netlink.Wireguard{other, link} {
		if err := netlink.LinkAdd(l); errors.Is(err, syscall.EOPNOTSUPP) {
			t.Skip("kernel has no WireGuard support")
		} else {
			require.NoError(t, err)
		}
		require.NoError(t, netlink.LinkSetUp(l))
	}
	dst := &net.IPNet{IP: net.IPv4(198, 51, 100, 1), Mask: net.CIDRMask(32, 32)}
	require.NoError(t, netlink.RouteAdd(&netlink.Route{LinkIndex: other.Attrs().Index, Dst: dst, Scope: netlink.SCOPE_LINK}))

	require.ErrorIs(t, addProtectedRoutes(link, []*net.IPNet{dst}), syscall.EEXIST)
}

// IPv6 traffic must not leave the pod outside the tunnel.
func TestBlockIPv6(t *testing.T) {
	outside := net.ParseIP("2001:db8:ffff::1")
	defaultVia := func(eth0 netlink.Link, gw string, metric int) *netlink.Route {
		return &netlink.Route{LinkIndex: eth0.Attrs().Index, Gw: net.ParseIP(gw), Priority: metric,
			Dst: &net.IPNet{IP: net.IPv6zero, Mask: net.CIDRMask(0, 128)}}
	}
	// setup returns an eth0, with an IPv6 address unless address is empty
	setup := func(t *testing.T, address string) netlink.Link {
		enterNewNetNS(t)
		eth0 := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: "eth0"}, PeerName: "peer0"}
		require.NoError(t, netlink.LinkAdd(eth0))
		if address != "" {
			addr, err := netlink.ParseAddr(address)
			require.NoError(t, err)
			addr.Flags = syscall.IFA_F_NODAD
			require.NoError(t, netlink.AddrAdd(eth0, addr))
		}
		peer, err := netlink.LinkByName("peer0")
		require.NoError(t, err)
		require.NoError(t, netlink.LinkSetUp(peer))
		require.NoError(t, netlink.LinkSetUp(eth0))
		return eth0
	}
	requireBlocked := func(t *testing.T) {
		t.Helper()
		_, err := netlink.RouteGet(outside)
		require.ErrorIs(t, err, syscall.EHOSTUNREACH)
	}

	t.Run("replaces all default routes", func(t *testing.T) {
		eth0 := setup(t, "2001:db8::2/64")
		require.NoError(t, netlink.RouteAdd(defaultVia(eth0, "2001:db8::1", 1024)))
		require.NoError(t, netlink.RouteAdd(defaultVia(eth0, "2001:db8::3", 512)))
		_, err := netlink.RouteGet(outside)
		require.NoError(t, err, "must be reachable before")

		require.NoError(t, blockIPv6())

		requireBlocked(t)
		_, err = netlink.RouteGetWithOptions(outside, &netlink.RouteGetOptions{Oif: "eth0"})
		require.Error(t, err, "must be blocked for sockets bound to eth0")
		routes, err := netlink.RouteGet(net.ParseIP("2001:db8::5"))
		require.NoError(t, err, "the pod's own subnet must stay reachable")
		assert.Equal(t, eth0.Attrs().Index, routes[0].LinkIndex)
	})

	t.Run("no address yet", func(t *testing.T) {
		eth0 := setup(t, "")
		require.NoError(t, blockIPv6())
		requireBlocked(t)

		// The pod gets an address and a default route later
		addr, err := netlink.ParseAddr("2001:db8::2/64")
		require.NoError(t, err)
		addr.Flags = syscall.IFA_F_NODAD
		require.NoError(t, netlink.AddrAdd(eth0, addr))
		require.NoError(t, netlink.RouteAdd(defaultVia(eth0, "2001:db8::1", 1024)))
		requireBlocked(t)
	})

	t.Run("IPv6 disabled by sysctl", func(t *testing.T) {
		enterNewNetNS(t)
		if err := os.WriteFile("/proc/sys/net/ipv6/conf/all/disable_ipv6", []byte("1"), 0o644); err != nil {
			t.Skipf("cannot disable IPv6: %v", err)
		}
		require.NoError(t, blockIPv6())
	})
}

// The tunnel's encrypted packets must fit the network that carries them: the pod's in
// pod-origin mode, and the host's in host-origin mode.
func TestTunnelMTU(t *testing.T) {
	const smallMTU, smallerMTU = 1450, 1400
	type network struct{ link, route int } // a route MTU of 0 means that it has none
	for _, tt := range []struct {
		name       string
		pod, host  network
		configured int
		noRoute    bool // the host has no route to the peer
		wantPod    int
		wantHost   int
	}{
		{name: "standard", pod: network{link: 1500}, host: network{link: 1500}, wantPod: 1420, wantHost: 1420},
		{name: "overlay network", pod: network{link: smallMTU}, host: network{link: 1500}, wantPod: 1370, wantHost: 1420},
		{name: "small host network", pod: network{link: smallerMTU}, host: network{link: smallMTU}, wantPod: 1320, wantHost: 1370},
		{name: "MTU on the route", pod: network{1500, smallMTU}, host: network{1500, smallerMTU}, wantPod: 1370, wantHost: 1320},
		{name: "jumbo frames", pod: network{link: 8950}, host: network{link: 9000}, wantPod: 1420, wantHost: 1420},
		{name: "configured", pod: network{link: smallMTU}, host: network{link: smallMTU}, configured: 1280, wantPod: 1280, wantHost: 1280},
		{name: "configured above detected", pod: network{link: 9000}, host: network{link: 9000}, configured: 8920, wantPod: 8920, wantHost: 8920},
		{name: "unreachable peer", pod: network{link: 1500}, host: network{link: smallMTU}, noRoute: true, wantPod: 1420, wantHost: 1420},
	} {
		for mode, setup := range map[string]struct {
			run  func(string, string, *wgtypes.Config, []*netlink.Addr, []*net.IPNet, []*net.IPNet, int, *slog.Logger) error
			want int
		}{
			"pod-origin":  {setupWGViaContainer, tt.wantPod},
			"host-origin": {setupWGViaHost, tt.wantHost},
		} {
			t.Run(tt.name+" "+mode, func(t *testing.T) {
				enterNewNetNS(t)
				pod := newPodNetNS(t)
				podNet, err := netlink.NewHandleAt(pod)
				require.NoError(t, err)
				defer podNet.Close()
				eth0, err := podNet.LinkByName("eth0")
				require.NoError(t, err)
				require.NoError(t, podNet.LinkSetMTU(eth0, tt.pod.link))
				require.NoError(t, podNet.RouteReplace(&netlink.Route{LinkIndex: eth0.Attrs().Index, Gw: net.IPv4(10, 42, 0, 1), MTU: tt.pod.route}))

				uplink := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "uplink0", MTU: tt.host.link}}
				require.NoError(t, netlink.LinkAdd(uplink))
				require.NoError(t, netlink.AddrAdd(uplink, &netlink.Addr{IPNet: &net.IPNet{IP: net.IPv4(172, 16, 0, 2), Mask: net.CIDRMask(24, 32)}}))
				require.NoError(t, netlink.LinkSetUp(uplink))
				if !tt.noRoute {
					require.NoError(t, netlink.RouteAdd(&netlink.Route{LinkIndex: uplink.Attrs().Index, Gw: net.IPv4(172, 16, 0, 1), MTU: tt.host.route}))
				}

				key, err := wgtypes.GeneratePrivateKey()
				require.NoError(t, err)
				split := &net.IPNet{IP: net.IPv4(192, 0, 2, 0), Mask: net.CIDRMask(24, 32)}
				addr := &netlink.Addr{IPNet: &net.IPNet{IP: net.IPv4(10, 0, 0, 2), Mask: net.CIDRMask(32, 32)}}
				err = setup.run(fmt.Sprintf("/proc/self/fd/%d", pod), "gcni0", &wgtypes.Config{PrivateKey: &key, Peers: []wgtypes.PeerConfig{
					{PublicKey: key.PublicKey(), Endpoint: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 1), Port: 51820}},
				}}, []*netlink.Addr{addr}, nil, []*net.IPNet{split}, tt.configured, slog.New(slog.DiscardHandler))
				if errors.Is(err, syscall.EOPNOTSUPP) {
					t.Skip("kernel has no WireGuard support")
				}
				require.NoError(t, err)

				link, err := podNet.LinkByName("gcni0")
				require.NoError(t, err)
				assert.Equal(t, setup.want, link.Attrs().MTU)

				// Traffic that still uses eth0 must keep to the original route's MTU
				routes, err := podNet.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{LinkIndex: eth0.Attrs().Index}, netlink.RT_FILTER_OIF|netlink.RT_FILTER_TABLE)
				require.NoError(t, err)
				returnRoutes, err := podNet.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: eth0ReturnTable}, netlink.RT_FILTER_TABLE)
				require.NoError(t, err)
				require.Len(t, returnRoutes, 1)
				viaGateway := 0
				for _, r := range append(routes, returnRoutes...) {
					if r.Gw != nil {
						viaGateway++
						assert.Equal(t, tt.pod.route, r.MTU, "MTU of route %s", r)
					}
				}
				assert.GreaterOrEqual(t, viaGateway, 2, "the split-tunnel and return routes")
			})
		}
	}
}
