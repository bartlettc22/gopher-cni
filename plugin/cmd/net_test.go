package cmd

import (
	"io"
	"log/slog"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

func TestPeerEndpointRoutes(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	defaultRoute := &netlink.Route{LinkIndex: 2, Gw: net.ParseIP("10.244.0.1")}

	tests := []struct {
		name        string
		peers       []wgtypes.PeerConfig
		expectedDst []string
		expectedErr string
	}{
		{
			name:        "IPv4 endpoint gets a /32 route via the default gateway",
			peers:       []wgtypes.PeerConfig{{Endpoint: &net.UDPAddr{IP: net.ParseIP("1.2.3.4"), Port: 51820}}},
			expectedDst: []string{"1.2.3.4/32"},
		},
		{
			name:        "peer without an endpoint is skipped",
			peers:       []wgtypes.PeerConfig{{}},
			expectedDst: nil,
		},
		{
			name: "endpoint-less peer does not stop routes for other peers",
			peers: []wgtypes.PeerConfig{
				{},
				{Endpoint: &net.UDPAddr{IP: net.ParseIP("5.6.7.8"), Port: 51820}},
			},
			expectedDst: []string{"5.6.7.8/32"},
		},
		{
			name:        "IPv6 endpoint is rejected",
			peers:       []wgtypes.PeerConfig{{Endpoint: &net.UDPAddr{IP: net.ParseIP("2001:db8::1"), Port: 51820}}},
			expectedErr: "only IPv4 endpoints are supported",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			routes, err := peerEndpointRoutes(tt.peers, defaultRoute, log)
			if tt.expectedErr != "" {
				require.ErrorContains(t, err, tt.expectedErr)
				return
			}
			require.NoError(t, err)

			var dsts []string
			for _, r := range routes {
				assert.Equal(t, defaultRoute.LinkIndex, r.LinkIndex)
				assert.True(t, defaultRoute.Gw.Equal(r.Gw))
				dsts = append(dsts, r.Dst.String())
			}
			assert.Equal(t, tt.expectedDst, dsts)
		})
	}
}
