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
				&wgtypes.Config{PrivateKey: &key, ListenPort: &port}, []*netlink.Addr{addr}, nil, nil, slog.New(slog.DiscardHandler))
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
			require.NoError(t, setupWG(link, "wgtest0", cfg.WGConfig, addrs))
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
