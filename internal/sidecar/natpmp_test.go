package sidecar

import (
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bartlettc22/gopher-cni/internal/natpmp"
	"github.com/bartlettc22/gopher-cni/internal/natpmp/natpmptest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTestRunner returns a runner for the fake gateway that requests a
// 1-second lifetime, so mappings are renewed every half second.
func newTestRunner(gw *natpmptest.Gateway, dir string) *natpmpRunner {
	client := &natpmp.Client{Addr: gw.Addr(), InitialTimeout: 20 * time.Millisecond, Attempts: 2}
	r := newNATPMPRunner(client, dir, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.lifetime = time.Second
	r.retryInterval = 50 * time.Millisecond
	return r
}

func readFile(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// startRunner runs r in the background and returns a function that stops it
// and returns its result.
func startRunner(t *testing.T, r *natpmpRunner) (stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.run(ctx) }()
	return func() error {
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(5 * time.Second):
			t.Fatal("runner did not stop")
			return nil
		}
	}
}

func TestNATPMPRunner_WritesPortsAndPublicIP(t *testing.T) {
	gw := natpmptest.NewGateway(t, net.ParseIP("203.0.113.7"), 40000)
	dir := t.TempDir()

	stop := startRunner(t, newTestRunner(gw, dir))

	require.Eventually(t, func() bool { return natpmpReady(dir) }, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, "40000", readFile(t, dir, NATPMPTCPPortFile))
	assert.Equal(t, "40000", readFile(t, dir, NATPMPUDPPortFile))
	assert.Equal(t, "203.0.113.7", readFile(t, dir, NATPMPPublicIPFile))

	require.NoError(t, stop())

	// Files are removed on shutdown. Mappings are left to expire, because a delete
	// with internal port 0 could remove another pod's mappings.
	assert.False(t, natpmpReady(dir))
	assert.Empty(t, readFile(t, dir, NATPMPPublicIPFile))
	for _, req := range gw.Requests()[1:] {
		assert.NotZero(t, req.Lifetime, "no mapping may be deleted")
	}
}

// The application listens on the port in the port files, so that is where the
// gateway must send traffic.
func TestNATPMPRunner_TrafficReachesPublishedPort(t *testing.T) {
	gw := natpmptest.NewGateway(t, net.ParseIP("203.0.113.7"), 40000)
	dir := t.TempDir()

	stop := startRunner(t, newTestRunner(gw, dir))
	defer func() { _ = stop() }()

	require.Eventually(t, func() bool { return natpmpReady(dir) }, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, readFile(t, dir, NATPMPUDPPortFile), strconv.Itoa(int(gw.ForwardsTo(1))))
	assert.Equal(t, readFile(t, dir, NATPMPTCPPortFile), strconv.Itoa(int(gw.ForwardsTo(2))))
}

func TestNATPMPRunner_RequestsAsDocumented(t *testing.T) {
	gw := natpmptest.NewGateway(t, net.ParseIP("203.0.113.7"), 40000)
	dir := t.TempDir()

	stop := startRunner(t, newTestRunner(gw, dir))
	// Wait for the first mapping and at least one renewal.
	require.Eventually(t, func() bool { return len(gw.Requests()) >= 5 }, 3*time.Second, 10*time.Millisecond)
	require.NoError(t, stop())

	reqs := gw.Requests()
	assert.Equal(t, byte(0), reqs[0].Op, "public IP is requested first")
	// The same as "natpmpc -a 1 0 udp" and "natpmpc -a 1 0 tcp", repeated.
	udp := natpmptest.Request{Op: 1, InternalPort: 0, SuggestedExternal: 1, Lifetime: 1}
	tcp := natpmptest.Request{Op: 2, InternalPort: 0, SuggestedExternal: 1, Lifetime: 1}
	assert.Equal(t, []natpmptest.Request{udp, tcp, udp, tcp}, reqs[1:5])
}

func TestNATPMPRunner_UpdatesFilesWhenPortChanges(t *testing.T) {
	gw := natpmptest.NewGateway(t, net.ParseIP("203.0.113.7"), 40000)
	dir := t.TempDir()

	stop := startRunner(t, newTestRunner(gw, dir))
	defer func() { _ = stop() }()

	require.Eventually(t, func() bool { return readFile(t, dir, NATPMPTCPPortFile) == "40000" }, 2*time.Second, 10*time.Millisecond)

	gw.SetAssignPort(41000)
	require.Eventually(t, func() bool {
		return readFile(t, dir, NATPMPTCPPortFile) == "41000" && readFile(t, dir, NATPMPUDPPortFile) == "41000"
	}, 3*time.Second, 10*time.Millisecond)
}

func TestNATPMPRunner_FailsWhenGatewayRefuses(t *testing.T) {
	gw := natpmptest.NewGateway(t, net.ParseIP("203.0.113.7"), 40000)
	gw.SetResult(2)
	dir := t.TempDir()

	err := newTestRunner(gw, dir).run(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create port mappings")
	assert.Contains(t, err.Error(), "not authorized or refused")
	assert.False(t, natpmpReady(dir))
}

func TestNATPMPRunner_FailsWhenGatewaySilent(t *testing.T) {
	gw := natpmptest.NewGateway(t, net.ParseIP("203.0.113.7"), 40000)
	gw.SetSilent(true)
	dir := t.TempDir()

	err := newTestRunner(gw, dir).run(context.Background())
	require.ErrorIs(t, err, natpmp.ErrNoResponse)
}

func TestNATPMPRunner_ExitsWhenMappingsExpire(t *testing.T) {
	gw := natpmptest.NewGateway(t, net.ParseIP("203.0.113.7"), 40000)
	dir := t.TempDir()
	r := newTestRunner(gw, dir)

	done := make(chan error, 1)
	go func() { done <- r.run(context.Background()) }()

	require.Eventually(t, func() bool { return natpmpReady(dir) }, 2*time.Second, 10*time.Millisecond)
	gw.SetSilent(true)

	select {
	case err := <-done:
		require.Error(t, err)
		assert.Contains(t, err.Error(), "port mappings expired")
	case <-time.After(5 * time.Second):
		t.Fatal("runner did not exit after the mappings expired")
	}
	assert.False(t, natpmpReady(dir), "port files must be removed once the mappings expire")
}

func TestNATPMPRunner_ClearsStaleFilesOnStart(t *testing.T) {
	gw := natpmptest.NewGateway(t, net.ParseIP("203.0.113.7"), 40000)
	gw.SetSilent(true)
	dir := t.TempDir()
	for _, name := range []string{NATPMPTCPPortFile, NATPMPUDPPortFile, NATPMPPublicIPFile} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("stale\n"), 0o644))
	}

	require.Error(t, newTestRunner(gw, dir).run(context.Background()))
	assert.False(t, natpmpReady(dir))
	assert.Empty(t, readFile(t, dir, NATPMPPublicIPFile))
}
