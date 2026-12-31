package cmd

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

const (
	testPodIP     = "10.42.0.2"
	testTunnelIP  = "10.0.0.2"
	testOutsideIP = "203.0.113.7" // a server on the internet, reachable both directly and through the tunnel
	testSplitIP   = "192.0.2.7"   // a server in a split-tunnel CIDR
	testDNSIP     = "192.0.2.53"  // in the same CIDR, but must be reached through the tunnel
)

// tunnelPod connects a pod to a WireGuard server with the plugin's own setup, and returns
// the pod's network namespace. The current namespace becomes the host, the WireGuard
// server and the internet: anything the pod sends unencrypted arrives there too.
func tunnelPod(t *testing.T, setup func(string, string, *wgtypes.Config, []*netlink.Addr, []*net.IPNet, []*net.IPNet, int, *slog.Logger) error, rpFilter string) ns.NetNS {
	t.Helper()
	enterNewNetNS(t)
	host, err := netns.Get()
	require.NoError(t, err)
	defer host.Close()

	parse := func(s string) *net.IPNet {
		ip, n, err := net.ParseCIDR(s)
		require.NoError(t, err)
		n.IP = ip
		return n
	}
	up := func(link netlink.Link, addresses ...string) {
		for _, a := range addresses {
			require.NoError(t, netlink.AddrAdd(link, &netlink.Addr{IPNet: parse(a)}))
		}
		require.NoError(t, netlink.LinkSetUp(link))
	}
	sysctls := func(rpFilter string, interfaces ...string) {
		for _, i := range interfaces {
			require.NoError(t, os.WriteFile("/proc/sys/net/ipv4/conf/"+i+"/rp_filter", []byte(rpFilter), 0o644))
		}
	}
	loUp := func() {
		lo, err := netlink.LinkByName("lo")
		require.NoError(t, err)
		require.NoError(t, netlink.LinkSetUp(lo))
	}

	podHandle, err := netns.New()
	require.NoError(t, err)
	defer podHandle.Close()
	podPath := fmt.Sprintf("/proc/self/fd/%d", podHandle)
	pod, err := ns.GetNS(podPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = pod.Close() })
	loUp()
	require.NoError(t, netns.Set(host))
	loUp()
	sysctls("0", "all", "default")

	veth := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: "veth0"}, PeerName: "eth0", PeerNamespace: netlink.NsFd(podHandle)}
	require.NoError(t, netlink.LinkAdd(veth))
	up(veth, "10.42.0.1/24")
	internet := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "internet0"}}
	require.NoError(t, netlink.LinkAdd(internet))
	up(internet, testOutsideIP+"/32", testSplitIP+"/32", testDNSIP+"/32", "198.51.100.1/32")

	serverKey, err := wgtypes.GeneratePrivateKey()
	require.NoError(t, err)
	podKey, err := wgtypes.GeneratePrivateKey()
	require.NoError(t, err)
	server := &netlink.Wireguard{LinkAttrs: netlink.LinkAttrs{Name: "server0"}}
	if err := netlink.LinkAdd(server); errors.Is(err, syscall.EOPNOTSUPP) {
		t.Skip("kernel has no WireGuard support")
	} else {
		require.NoError(t, err)
	}
	client, err := wgctrl.New()
	require.NoError(t, err)
	defer client.Close()
	port := 51820
	require.NoError(t, client.ConfigureDevice("server0", wgtypes.Config{PrivateKey: &serverKey, ListenPort: &port,
		Peers: []wgtypes.PeerConfig{{PublicKey: podKey.PublicKey(), AllowedIPs: []net.IPNet{*parse(testTunnelIP + "/32")}}}}))
	up(server, "10.0.0.1/24")

	require.NoError(t, pod.Do(func(ns.NetNS) error {
		eth0, err := netlink.LinkByName("eth0")
		require.NoError(t, err)
		sysctls(rpFilter, "all", "default", "eth0")
		up(eth0, testPodIP+"/24")
		return netlink.RouteAdd(&netlink.Route{LinkIndex: eth0.Attrs().Index, Gw: net.IPv4(10, 42, 0, 1)})
	}))
	require.NoError(t, setup(podPath, "gcni0", &wgtypes.Config{PrivateKey: &podKey, Peers: []wgtypes.PeerConfig{{
		PublicKey:  serverKey.PublicKey(),
		Endpoint:   &net.UDPAddr{IP: net.IPv4(198, 51, 100, 1), Port: port},
		AllowedIPs: []net.IPNet{*parse("0.0.0.0/0")},
	}}}, []*netlink.Addr{{IPNet: parse(testTunnelIP + "/32")}}, []*net.IPNet{parse(testDNSIP + "/32")}, []*net.IPNet{parse("192.0.2.0/24")}, 0, slog.New(slog.DiscardHandler)))
	return pod
}

// serve starts a TCP and a UDP server on ip, in the current namespace. They answer with
// the address of the client.
func serve(t *testing.T, ip string) (tcpAddress, udpAddress string) {
	t.Helper()
	listener, err := net.Listen("tcp4", ip+":0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			// Large enough to need many full-size packets
			_, _ = fmt.Fprintf(conn, "%s %s", conn.RemoteAddr().(*net.TCPAddr).IP, strings.Repeat("x", 1<<20))
			_ = conn.Close()
		}
	}()
	packets, err := net.ListenPacket("udp4", ip+":0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = packets.Close() })
	go func() {
		buf := make([]byte, 64)
		for {
			_, from, err := packets.ReadFrom(buf)
			if err != nil {
				return
			}
			_, _ = fmt.Fprintf(writerTo{packets, from}, "%s ", from.(*net.UDPAddr).IP)
		}
	}()
	return listener.Addr().String(), packets.LocalAddr().String()
}

type writerTo struct {
	net.PacketConn
	to net.Addr
}

func (w writerTo) Write(p []byte) (int, error) { return w.WriteTo(p, w.to) }

// ask connects to a server started by serve, from the current namespace, and returns the
// address that the server saw. The socket is bound to source, if it isn't empty: an IP
// address or the name of an interface.
func ask(network, source, address string) (string, error) {
	dialer := net.Dialer{Timeout: time.Second}
	if source != "" && net.ParseIP(source) == nil {
		dialer.Control = func(_, _ string, conn syscall.RawConn) error {
			var bindErr error
			err := conn.Control(func(fd uintptr) { bindErr = syscall.BindToDevice(int(fd), source) })
			return errors.Join(err, bindErr)
		}
	} else if source != "" {
		var err error
		if network == "tcp4" {
			dialer.LocalAddr, err = net.ResolveTCPAddr(network, source+":0")
		} else {
			dialer.LocalAddr, err = net.ResolveUDPAddr(network, source+":0")
		}
		if err != nil {
			return "", err
		}
	}
	conn, err := dialer.Dial(network, address)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	if network == "udp4" {
		if _, err := conn.Write([]byte("?")); err != nil {
			return "", err
		}
		buf := make([]byte, 64)
		n, err := conn.Read(buf)
		return strings.TrimSpace(string(buf[:n])), err
	}
	data, err := io.ReadAll(conn)
	if err != nil {
		return "", err
	}
	seen, body, _ := strings.Cut(string(data), " ")
	if len(body) != 1<<20 {
		return "", fmt.Errorf("received only %d bytes", len(body))
	}
	return seen, nil
}

// Only replies to connections that arrived on eth0 may leave through it. New connections
// must not, even if the application binds them to the pod's IP or to eth0.
func TestReturnRoute(t *testing.T) {
	setups := map[string]func(string, string, *wgtypes.Config, []*netlink.Addr, []*net.IPNet, []*net.IPNet, int, *slog.Logger) error{
		"pod-origin":  setupWGViaContainer,
		"host-origin": setupWGViaHost,
	}
	for mode, setup := range setups {
		for name, rpFilter := range map[string]string{"no": "0", "strict": "1"} {
			t.Run(mode+" with "+name+" reverse path filter", func(t *testing.T) {
				pod := tunnelPod(t, setup, rpFilter)
				outsideTCP, outsideUDP := serve(t, testOutsideIP)
				splitTCP, splitUDP := serve(t, testSplitIP)
				dnsTCP, dnsUDP := serve(t, testDNSIP)
				var podTCP, podUDP string
				require.NoError(t, pod.Do(func(ns.NetNS) error {
					podTCP, podUDP = serve(t, testPodIP)
					return nil
				}))
				fromPod := func(network, source, address string) (seen string, err error) {
					_ = pod.Do(func(ns.NetNS) error {
						seen, err = ask(network, source, address)
						return nil
					})
					return seen, err
				}

				// Inbound first, before the pod has sent anything: the host then has to find the
				// pod with ARP, and its request is subject to the reverse path filter too.
				for network, address := range map[string]string{"tcp4": podTCP, "udp4": podUDP} {
					// From outside eth0's subnet, so that the reply needs a default route
					seen, err := ask(network, testOutsideIP, address)
					require.NoError(t, err, "inbound %s to the pod's IP", network)
					assert.Equal(t, testOutsideIP, seen)
				}
				for _, server := range []struct{ network, address string }{
					{"tcp4", outsideTCP}, {"udp4", outsideUDP}, {"tcp4", dnsTCP}, {"udp4", dnsUDP},
				} {
					seen, err := fromPod(server.network, "", server.address)
					require.NoError(t, err, "%s to %s through the tunnel", server.network, server.address)
					assert.Equal(t, testTunnelIP, seen)

					// The WireGuard server doesn't accept the pod's IP, so these can't succeed
					// through the tunnel. If one succeeds, it bypassed the tunnel.
					for _, source := range []string{testPodIP, "eth0"} {
						seen, err = fromPod(server.network, source, server.address)
						assert.Error(t, err, "%s to %s bound to %s bypassed the tunnel; the server saw %s",
							server.network, server.address, source, seen)
					}
				}
				for network, address := range map[string]string{"tcp4": splitTCP, "udp4": splitUDP} {
					for _, source := range []string{testPodIP, "eth0"} {
						seen, err := fromPod(network, source, address)
						require.NoError(t, err, "%s to a split-tunnel CIDR, bound to %s", network, source)
						assert.Equal(t, testPodIP, seen)
					}
				}
			})
		}
	}
}
