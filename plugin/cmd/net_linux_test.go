package cmd

import (
	"errors"
	"net"
	"runtime"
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
