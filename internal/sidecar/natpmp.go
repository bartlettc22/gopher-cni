package sidecar

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/bartlettc22/gopher-cni/internal/cni"
	"github.com/bartlettc22/gopher-cni/internal/logging"
	"github.com/bartlettc22/gopher-cni/internal/natpmp"
)

const (
	// Files written to cni.NATPMPDir. Each holds one value followed by a newline.
	NATPMPTCPPortFile  = "tcp-port"
	NATPMPUDPPortFile  = "udp-port"
	NATPMPPublicIPFile = "public-ip"

	// natpmpInternalPort is the internal port sent in mapping requests. NAT-PMP
	// requires a non-zero value. VPN gateways such as ProtonVPN's ignore it and
	// forward the assigned public port to the same port number in the pod, so the
	// application must listen on the port written to the port files.
	natpmpInternalPort = 1

	// natpmpLifetime is the mapping lifetime requested from the gateway. Mappings
	// are renewed at half their granted lifetime, as RFC 6886 recommends.
	natpmpLifetime = 60 * time.Second

	// natpmpRetryInterval is how long to wait before retrying a failed renewal.
	natpmpRetryInterval = 5 * time.Second

	// natpmpShutdownTimeout bounds the best-effort mapping deletion on shutdown.
	natpmpShutdownTimeout = 2 * time.Second
)

// natpmpProtocols are mapped in this order. TCP asks for the port UDP was
// given, so gateways that honour the suggestion assign the same port to both.
var natpmpProtocols = []natpmp.Protocol{natpmp.UDP, natpmp.TCP}

// RunNATPMP requests port mappings from the gateway in NAT_PMP_GATEWAY, keeps
// them renewed, and writes the assigned ports to files in cni.NATPMPDir until
// it receives SIGTERM.
func RunNATPMP() {
	log := slog.With("component", "nat-pmp")

	raw := os.Getenv(cni.NATPMPGatewayEnvVar)
	gateway := net.ParseIP(raw)
	if gateway == nil || gateway.To4() == nil {
		logging.Fatal(fmt.Errorf("%s must be an IPv4 address, got %q", cni.NATPMPGatewayEnvVar, raw))
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	r := newNATPMPRunner(natpmp.NewClient(gateway), cni.NATPMPDir, log)
	if err := r.run(ctx); err != nil {
		logging.Fatal(err)
	}
}

// RunNATPMPReady exits 0 if the port files have been written, and 1 otherwise.
// It is the NAT-PMP sidecar's startup probe, so app containers start only once
// a port has been assigned.
func RunNATPMPReady() {
	if !natpmpReady(cni.NATPMPDir) {
		os.Exit(1)
	}
}

func natpmpReady(dir string) bool {
	for _, name := range []string{NATPMPTCPPortFile, NATPMPUDPPortFile} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			return false
		}
	}
	return true
}

type natpmpRunner struct {
	client        *natpmp.Client
	dir           string
	lifetime      time.Duration
	retryInterval time.Duration
	log           *slog.Logger

	ports map[natpmp.Protocol]uint16
}

func newNATPMPRunner(client *natpmp.Client, dir string, log *slog.Logger) *natpmpRunner {
	return &natpmpRunner{
		client:        client,
		dir:           dir,
		lifetime:      natpmpLifetime,
		retryInterval: natpmpRetryInterval,
		log:           log,
		ports:         map[natpmp.Protocol]uint16{},
	}
}

// run maps the ports and keeps renewing them until ctx is cancelled. It returns
// an error if the first mapping fails, or if renewals keep failing until the
// mappings expire. The port files are removed whenever they may be stale.
func (r *natpmpRunner) run(ctx context.Context) error {
	// Files left by a previous run of this container may hold an expired port.
	if err := r.clearFiles(); err != nil {
		return err
	}

	r.log.Info("requesting port mappings", "gateway", r.client.Addr.String())

	if ip, err := r.client.ExternalAddress(ctx); err != nil {
		r.log.Warn("failed to get public IP address from gateway", "error", err)
	} else {
		r.log.Info("gateway public IP address", "ip", ip.String())
		if err := r.writeFile(NATPMPPublicIPFile, ip.String()); err != nil {
			return err
		}
	}

	var expires time.Time
	for {
		lifetime, err := r.renew(ctx)
		var wait time.Duration
		switch {
		case ctx.Err() != nil:
			return r.shutdown()
		case err != nil && expires.IsZero():
			_ = r.clearFiles()
			return fmt.Errorf("failed to create port mappings with NAT-PMP gateway %s: %w", r.client.Addr, err)
		case err != nil && !time.Now().Before(expires):
			_ = r.clearFiles()
			return fmt.Errorf("port mappings expired because renewal kept failing: %w", err)
		case err != nil:
			r.log.Error("failed to renew port mappings; retrying", "error", err, "expires", expires)
			wait = r.retryInterval
		default:
			expires = time.Now().Add(lifetime)
			wait = lifetime / 2
		}

		select {
		case <-ctx.Done():
			return r.shutdown()
		case <-time.After(wait):
		}
	}
}

// renew requests or renews a mapping for each protocol and writes any changed
// ports. It returns the shortest lifetime the gateway granted.
func (r *natpmpRunner) renew(ctx context.Context) (time.Duration, error) {
	var shortest time.Duration
	for _, proto := range natpmpProtocols {
		suggested := r.ports[proto]
		if suggested == 0 && proto == natpmp.TCP {
			suggested = r.ports[natpmp.UDP]
		}

		m, err := r.client.AddMapping(ctx, proto, natpmpInternalPort, suggested, r.lifetime)
		if err != nil {
			return 0, fmt.Errorf("%s mapping: %w", proto, err)
		}
		if m.ExternalPort == 0 {
			return 0, fmt.Errorf("%s mapping: gateway assigned no public port", proto)
		}
		if m.Lifetime <= 0 {
			return 0, fmt.Errorf("%s mapping: gateway granted no lifetime", proto)
		}
		if shortest == 0 || m.Lifetime < shortest {
			shortest = m.Lifetime
		}

		if previous := r.ports[proto]; previous != m.ExternalPort {
			if previous == 0 {
				r.log.Info("forwarded port assigned", "protocol", proto.String(), "port", m.ExternalPort, "lifetime", m.Lifetime)
			} else {
				r.log.Warn("forwarded port changed", "protocol", proto.String(), "previous", previous, "port", m.ExternalPort)
			}
			if err := r.writeFile(portFile(proto), strconv.Itoa(int(m.ExternalPort))); err != nil {
				return 0, err
			}
			r.ports[proto] = m.ExternalPort
		} else {
			r.log.Debug("renewed port mapping", "protocol", proto.String(), "port", m.ExternalPort, "lifetime", m.Lifetime)
		}
	}
	return shortest, nil
}

// shutdown deletes the mappings (best effort) and removes the port files.
func (r *natpmpRunner) shutdown() error {
	r.log.Info("shutting down; removing port mappings")
	ctx, cancel := context.WithTimeout(context.Background(), natpmpShutdownTimeout)
	defer cancel()
	for _, proto := range natpmpProtocols {
		if r.ports[proto] == 0 {
			continue
		}
		if err := r.client.DeleteMapping(ctx, proto, natpmpInternalPort); err != nil {
			r.log.Warn("failed to delete port mapping; it will expire on its own", "protocol", proto.String(), "error", err)
		}
	}
	return r.clearFiles()
}

func portFile(proto natpmp.Protocol) string {
	if proto == natpmp.TCP {
		return NATPMPTCPPortFile
	}
	return NATPMPUDPPortFile
}

// writeFile replaces a file atomically, so readers never see a partial value.
func (r *natpmpRunner) writeFile(name, value string) error {
	tmp := filepath.Join(r.dir, "."+name+".tmp")
	if err := os.WriteFile(tmp, []byte(value+"\n"), 0o644); err != nil {
		return fmt.Errorf("failed to write %s: %w", name, err)
	}
	if err := os.Rename(tmp, filepath.Join(r.dir, name)); err != nil {
		return fmt.Errorf("failed to write %s: %w", name, err)
	}
	return nil
}

func (r *natpmpRunner) clearFiles() error {
	for _, name := range []string{NATPMPTCPPortFile, NATPMPUDPPortFile, NATPMPPublicIPFile} {
		if err := os.Remove(filepath.Join(r.dir, name)); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("failed to remove %s: %w", name, err)
		}
	}
	return nil
}
