package webhook

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

const (
	// certReloadInterval is how often the certificate and key are re-read from disk.
	certReloadInterval = time.Minute

	// certExpiryWarning is how close to expiry the serving certificate must be before
	// a warning is logged. cert-manager renews 15 days before expiry by default, so a
	// certificate this close to expiry means renewal or reloading has failed.
	certExpiryWarning = 7 * 24 * time.Hour
)

// certReloader serves the TLS certificate from disk and picks up renewed
// certificates (for example from cert-manager) without a restart.
type certReloader struct {
	certPath string
	keyPath  string
	log      *slog.Logger

	mu   sync.RWMutex
	cert *tls.Certificate
}

// newCertReloader loads the certificate and key, returning an error if they
// cannot be loaded.
func newCertReloader(certPath, keyPath string, log *slog.Logger) (*certReloader, error) {
	r := &certReloader{certPath: certPath, keyPath: keyPath, log: log}
	if _, err := r.reload(); err != nil {
		return nil, err
	}
	return r, nil
}

// GetCertificate returns the current certificate. It is used as tls.Config.GetCertificate.
func (r *certReloader) GetCertificate(_ *tls.ClientHelloInfo) (*tls.Certificate, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cert, nil
}

// reload re-reads the certificate and key from disk and swaps them in if they
// changed. It reports whether the certificate changed. On error, the current
// certificate is kept.
func (r *certReloader) reload() (bool, error) {
	cert, err := tls.LoadX509KeyPair(r.certPath, r.keyPath)
	if err != nil {
		return false, fmt.Errorf("failed to load certificate: %w", err)
	}

	r.mu.Lock()
	changed := r.cert == nil || !bytes.Equal(r.cert.Certificate[0], cert.Certificate[0])
	if changed {
		r.cert = &cert
	}
	r.mu.Unlock()

	if changed {
		r.log.Info("loaded TLS certificate", "cert", r.certPath, "expires", leafNotAfter(&cert))
	}
	return changed, nil
}

// checkExpiry logs a warning if the current certificate is close to expiry, or
// an error if it has expired.
func (r *certReloader) checkExpiry(now time.Time) {
	r.mu.RLock()
	notAfter := leafNotAfter(r.cert)
	r.mu.RUnlock()

	if notAfter.IsZero() {
		return
	}
	switch remaining := notAfter.Sub(now); {
	case remaining <= 0:
		r.log.Error("TLS certificate has expired; admission requests will fail", "cert", r.certPath, "expired", notAfter)
	case remaining < certExpiryWarning:
		r.log.Warn("TLS certificate expires soon and has not been renewed", "cert", r.certPath, "expires", notAfter)
	}
}

// watch reloads the certificate every interval until ctx is cancelled.
func (r *certReloader) watch(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := r.reload(); err != nil {
				r.log.Error("failed to reload TLS certificate; continuing with the current certificate", "error", err)
			}
			r.checkExpiry(time.Now())
		}
	}
}

// leafNotAfter returns the expiry time of the certificate's leaf, or the zero
// time if it cannot be determined.
func leafNotAfter(cert *tls.Certificate) time.Time {
	if cert == nil || len(cert.Certificate) == 0 {
		return time.Time{}
	}
	leaf := cert.Leaf
	if leaf == nil {
		parsed, err := x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			return time.Time{}
		}
		leaf = parsed
	}
	return leaf.NotAfter
}
