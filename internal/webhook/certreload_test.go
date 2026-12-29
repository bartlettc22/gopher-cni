package webhook

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeTestCert writes a self-signed certificate and key, valid until notAfter,
// with the given serial number to certPath and keyPath.
func writeTestCert(t *testing.T, certPath, keyPath string, serial int64, notAfter time.Time) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "gopher-cni-webhook.test.svc"},
		NotBefore:    notAfter.Add(-90 * 24 * time.Hour),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)

	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600))
}

func servedSerial(t *testing.T, r *certReloader) int64 {
	t.Helper()
	cert, err := r.GetCertificate(&tls.ClientHelloInfo{})
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	require.NoError(t, err)
	return leaf.SerialNumber.Int64()
}

func testCertPaths(t *testing.T) (string, string) {
	dir := t.TempDir()
	return filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
}

var discardLogger = slog.New(slog.NewTextHandler(io.Discard, nil))

func TestCertReloader_LoadsInitialCertificate(t *testing.T) {
	certPath, keyPath := testCertPaths(t)
	writeTestCert(t, certPath, keyPath, 1, time.Now().Add(90*24*time.Hour))

	r, err := newCertReloader(certPath, keyPath, discardLogger)
	require.NoError(t, err)
	assert.Equal(t, int64(1), servedSerial(t, r))
}

func TestCertReloader_FailsWithoutCertificate(t *testing.T) {
	certPath, keyPath := testCertPaths(t)

	_, err := newCertReloader(certPath, keyPath, discardLogger)
	require.Error(t, err)
}

func TestCertReloader_PicksUpRenewedCertificate(t *testing.T) {
	certPath, keyPath := testCertPaths(t)
	writeTestCert(t, certPath, keyPath, 1, time.Now().Add(90*24*time.Hour))

	r, err := newCertReloader(certPath, keyPath, discardLogger)
	require.NoError(t, err)

	// Unchanged files: no swap.
	changed, err := r.reload()
	require.NoError(t, err)
	assert.False(t, changed)

	// Renewed certificate on disk: served after reload.
	writeTestCert(t, certPath, keyPath, 2, time.Now().Add(90*24*time.Hour))
	changed, err = r.reload()
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, int64(2), servedSerial(t, r))
}

func TestCertReloader_KeepsCurrentCertificateOnError(t *testing.T) {
	certPath, keyPath := testCertPaths(t)
	writeTestCert(t, certPath, keyPath, 1, time.Now().Add(90*24*time.Hour))

	r, err := newCertReloader(certPath, keyPath, discardLogger)
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(certPath, []byte("not a certificate"), 0o600))
	_, err = r.reload()
	require.Error(t, err)
	assert.Equal(t, int64(1), servedSerial(t, r))
}

func TestCertReloader_WatchReloadsPeriodically(t *testing.T) {
	certPath, keyPath := testCertPaths(t)
	writeTestCert(t, certPath, keyPath, 1, time.Now().Add(90*24*time.Hour))

	r, err := newCertReloader(certPath, keyPath, discardLogger)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.watch(ctx, 10*time.Millisecond)

	writeTestCert(t, certPath, keyPath, 2, time.Now().Add(90*24*time.Hour))
	assert.Eventually(t, func() bool { return servedSerial(t, r) == 2 }, 2*time.Second, 10*time.Millisecond)
}

func TestCertReloader_CheckExpiry(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name      string
		notAfter  time.Time
		expectLog string
	}{
		{name: "valid certificate logs nothing", notAfter: now.Add(60 * 24 * time.Hour), expectLog: ""},
		{name: "certificate close to expiry logs a warning", notAfter: now.Add(2 * 24 * time.Hour), expectLog: "level=WARN"},
		{name: "expired certificate logs an error", notAfter: now.Add(-time.Hour), expectLog: "level=ERROR"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			certPath, keyPath := testCertPaths(t)
			writeTestCert(t, certPath, keyPath, 1, tt.notAfter)

			var buf bytes.Buffer
			log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
			r, err := newCertReloader(certPath, keyPath, log)
			require.NoError(t, err)

			r.checkExpiry(now)
			if tt.expectLog == "" {
				assert.Empty(t, buf.String())
			} else {
				assert.Contains(t, buf.String(), tt.expectLog)
			}
		})
	}
}
