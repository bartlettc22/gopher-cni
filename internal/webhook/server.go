package webhook

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/bartlettc22/gopher-cni/internal/logging"
)

// drainDelay is how long the server keeps accepting requests after it is told to shut
// down. The API server can still be routed to a terminating pod until its removal from
// the Service reaches every node, and a refused connection would reject a pod.
const drainDelay = 5 * time.Second

// Server represents the webhook server
type Server struct {
	Config     *WebhookConfig
	httpServer *http.Server
	log        *logging.Logger
	drainDelay time.Duration
}

// NewServer creates a new webhook server
func NewServer(config *WebhookConfig) *Server {
	log := logging.New("component", "webhook-server")
	return &Server{
		Config:     config,
		log:        log,
		drainDelay: drainDelay,
	}
}

// Run starts the webhook server
func (s *Server) Run(ctx context.Context) *logging.Error {

	s.log.Info("starting webhook server", "port", s.Config.Port)

	s.log.Info("loading TLS configuration",
		"tls_cert", s.Config.TLSCertPath,
		"tls_key", s.Config.TLSKeyPath,
	)
	certs, err := newCertReloader(s.Config.TLSCertPath, s.Config.TLSKeyPath, slog.With("component", "webhook-certs"))
	if err != nil {
		return s.log.StructuredError("failed to load TLS config", "error", err)
	}
	certs.checkExpiry(time.Now())
	// Re-read the certificate periodically so that renewals (e.g. by cert-manager)
	// are picked up without restarting the webhook.
	go certs.watch(ctx, certReloadInterval)
	tlsConfig := newTLSConfig(certs)

	// Create HTTP server mux
	mux := http.NewServeMux()

	// Register handlers
	mutateHandler := NewMutateHandler(s.Config)
	validateHandler := NewValidateHandler(s.Config)

	mux.Handle("/mutate", mutateHandler)
	mux.Handle("/validate", validateHandler)
	mux.HandleFunc("/health", s.healthHandler)
	mux.HandleFunc("/ready", s.readyHandler)

	// Create HTTP server
	s.httpServer = &http.Server{
		Addr:      fmt.Sprintf(":%d", s.Config.Port),
		TLSConfig: tlsConfig,
		Handler:   mux,
		// Security settings
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	// Channel to listen for errors coming from the listener
	serverErrors := make(chan error, 1)

	// Start the server
	go func() {
		s.log.Info("webhook server listening", "port", s.Config.Port, "protocol", "HTTPS")
		serverErrors <- s.httpServer.ListenAndServeTLS("", "")
	}()

	// Block until we receive a signal or an error
	select {
	case err := <-serverErrors:
		return s.log.StructuredError("server error", "error", err)

	case <-ctx.Done():
		s.log.Info("received shutdown signal, draining", "delay", s.drainDelay)
		select {
		case err := <-serverErrors:
			return s.log.StructuredError("server error", "error", err)
		case <-time.After(s.drainDelay):
		}

		// Attempt graceful shutdown
		if err := s.httpServer.Shutdown(context.Background()); err != nil {
			return s.log.StructuredError("failed to gracefully shutdown", "error", err)
		}

		s.log.Info("server stopped gracefully")
	}

	return nil
}

// Shutdown gracefully shuts down the server
func (s *Server) Shutdown(ctx context.Context) error {
	if s.httpServer != nil {
		return s.httpServer.Shutdown(ctx)
	}
	return nil
}

// newTLSConfig returns the server TLS configuration, serving the certificate
// currently held by certs.
func newTLSConfig(certs *certReloader) *tls.Config {
	return &tls.Config{
		GetCertificate: certs.GetCertificate,
		MinVersion:     tls.VersionTLS12,
		CipherSuites: []uint16{
			tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
		},
	}
}

// healthHandler handles health check requests
func (s *Server) healthHandler(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write([]byte("ok")); err != nil {
		s.log.Error("failed to write health check response", "error", err)
	}
}

// readyHandler handles readiness check requests
func (s *Server) readyHandler(w http.ResponseWriter, r *http.Request) {
	// Add any readiness checks here (e.g., checking dependencies)
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write([]byte("ready")); err != nil {
		s.log.Error("failed to write readiness check response", "error", err)
	}
}
