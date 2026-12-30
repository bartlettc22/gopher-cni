package metrics

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"
)

// NewExporter returns a handler that forwards scrapes to the installer on the same node,
// over its Unix socket. If the installer doesn't answer, the scrape fails with a 502.
func NewExporter(socketPath string, log *slog.Logger) http.Handler {
	// The host doesn't matter for UDS
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: "unix"})
	proxy.Transport = &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socketPath)
		},
		ResponseHeaderTimeout: 10 * time.Second,
		IdleConnTimeout:       60 * time.Second,
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
		log.Error("failed to get metrics from the installer", "error", err)
		http.Error(w, "failed to get metrics from the installer", http.StatusBadGateway)
	}
	return proxy
}
