package metrics

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/bartlettc22/gopher-cni/internal/udslog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The exporter must serve the installer's metrics, fail while the installer is down, and
// recover once it is back, on a new socket at the same path.
func TestExporter(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "log.sock")
	exporter := NewExporter(socket, slog.New(slog.DiscardHandler))
	scrape := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		exporter.ServeHTTP(w, httptest.NewRequest(http.MethodGet, Path, nil))
		return w
	}
	assert.Equal(t, http.StatusBadGateway, scrape().Code, "before the installer has started")

	for range 2 {
		registry := NewRegistry()
		plugin := NewPlugin(registry)
		plugin.Observe(udslog.Operation{Command: "ADD", Outcome: udslog.OutcomeConfigured})
		server := udslog.NewUDSLogger()
		server.Handle("GET "+Path, Handler(registry))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			server.StartUDSLogServer(ctx, socket)
		}()

		require.Eventually(t, func() bool { return scrape().Code == http.StatusOK }, 5*time.Second, 10*time.Millisecond)
		assert.Contains(t, scrape().Body.String(),
			`gopher_cni_plugin_operation_duration_seconds_count{command="ADD",outcome="configured"} 1`)

		cancel()
		<-stopped
		assert.Equal(t, http.StatusBadGateway, scrape().Code, "after the installer has stopped")
	}
}
