package webhook

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A terminating webhook must keep serving for a while, because the API server can
// still be routed to it, and then stop.
func TestServerRun_DrainsBeforeShutdown(t *testing.T) {
	certPath, keyPath := testCertPaths(t)
	writeTestCert(t, certPath, keyPath, 1, time.Now().Add(90*24*time.Hour))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())

	server := NewServer(&WebhookConfig{Port: port, TLSCertPath: certPath, TLSKeyPath: keyPath})
	server.drainDelay = time.Second
	// Every request makes a new connection, as only those are refused.
	client := &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
	}}
	get := func() error {
		resp, err := client.Get(fmt.Sprintf("https://127.0.0.1:%d/ready", port))
		if err != nil {
			return err
		}
		return resp.Body.Close()
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan bool, 1)
	go func() { stopped <- server.Run(ctx) == nil }()
	require.Eventually(t, func() bool { return get() == nil }, 5*time.Second, 10*time.Millisecond)

	cancel()
	time.Sleep(200 * time.Millisecond)
	assert.NoError(t, get(), "must keep serving while draining")

	select {
	case ok := <-stopped:
		assert.True(t, ok, "must shut down without an error")
	case <-time.After(5 * time.Second):
		t.Fatal("server did not stop")
	}
	assert.Error(t, get(), "must not serve after shutdown")
}
