package natpmp_test

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/bartlettc22/gopher-cni/internal/natpmp"
	"github.com/bartlettc22/gopher-cni/internal/natpmp/natpmptest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testClient(addr *net.UDPAddr) *natpmp.Client {
	return &natpmp.Client{Addr: addr, InitialTimeout: 20 * time.Millisecond, Attempts: 3}
}

func TestExternalAddress(t *testing.T) {
	gw := natpmptest.NewGateway(t, net.ParseIP("203.0.113.7"), 40000)

	ip, err := testClient(gw.Addr()).ExternalAddress(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "203.0.113.7", ip.String())
}

func TestAddMapping(t *testing.T) {
	gw := natpmptest.NewGateway(t, net.ParseIP("203.0.113.7"), 40000)

	m, err := testClient(gw.Addr()).AddMapping(context.Background(), natpmp.TCP, 1, 0, 60*time.Second)
	require.NoError(t, err)
	assert.Equal(t, natpmp.TCP, m.Protocol)
	assert.Equal(t, uint16(1), m.InternalPort)
	assert.Equal(t, uint16(40000), m.ExternalPort)
	assert.Equal(t, 60*time.Second, m.Lifetime)
	assert.Equal(t, uint32(1000), m.Epoch)

	reqs := gw.Requests()
	require.Len(t, reqs, 1)
	assert.Equal(t, natpmptest.Request{Op: 2, InternalPort: 1, SuggestedExternal: 0, Lifetime: 60}, reqs[0])
}

func TestAddMappingValidatesArguments(t *testing.T) {
	c := natpmp.NewClient(net.ParseIP("127.0.0.1"))

	_, err := c.AddMapping(context.Background(), natpmp.UDP, 0, 0, time.Minute)
	assert.ErrorContains(t, err, "internal port must not be zero")

	_, err = c.AddMapping(context.Background(), natpmp.UDP, 1, 0, 0)
	assert.ErrorContains(t, err, "lifetime must be at least one second")
}

func TestDeleteMapping(t *testing.T) {
	gw := natpmptest.NewGateway(t, net.ParseIP("203.0.113.7"), 40000)

	require.NoError(t, testClient(gw.Addr()).DeleteMapping(context.Background(), natpmp.UDP, 1))
	reqs := gw.Requests()
	require.Len(t, reqs, 1)
	assert.Equal(t, natpmptest.Request{Op: 1, InternalPort: 1, SuggestedExternal: 0, Lifetime: 0}, reqs[0])
}

func TestResultCodeError(t *testing.T) {
	gw := natpmptest.NewGateway(t, net.ParseIP("203.0.113.7"), 40000)
	gw.SetResult(2)

	_, err := testClient(gw.Addr()).AddMapping(context.Background(), natpmp.UDP, 1, 0, time.Minute)
	var resultErr *natpmp.ResultError
	require.True(t, errors.As(err, &resultErr), "expected ResultError, got %v", err)
	assert.Equal(t, uint16(2), resultErr.Code)
	assert.Contains(t, err.Error(), "not authorized or refused")
}

func TestNoResponseRetriesThenFails(t *testing.T) {
	gw := natpmptest.NewGateway(t, net.ParseIP("203.0.113.7"), 40000)
	gw.SetSilent(true)

	_, err := testClient(gw.Addr()).ExternalAddress(context.Background())
	require.ErrorIs(t, err, natpmp.ErrNoResponse)
	assert.Len(t, gw.Requests(), 3, "expected one request per attempt")
}

func TestConnectionRefused(t *testing.T) {
	// Reserve a port, then close it so nothing is listening there.
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	addr := conn.LocalAddr().(*net.UDPAddr)
	require.NoError(t, conn.Close())

	_, err = testClient(addr).ExternalAddress(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not appear to support NAT-PMP")
}

func TestContextCancelled(t *testing.T) {
	gw := natpmptest.NewGateway(t, net.ParseIP("203.0.113.7"), 40000)
	gw.SetSilent(true)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := testClient(gw.Addr()).ExternalAddress(ctx)
	require.ErrorIs(t, err, context.Canceled)
}
