package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	install "github.com/bartlettc22/gopher-cni/internal/installer"
	"github.com/bartlettc22/gopher-cni/internal/logging"
	"github.com/bartlettc22/gopher-cni/internal/metrics"
	"github.com/bartlettc22/gopher-cni/internal/udslog"
	"github.com/bartlettc22/gopher-cni/internal/utils"
	"github.com/bartlettc22/gopher-cni/internal/version"
	"golang.org/x/sync/errgroup"
)

var log = slog.Default()

type config struct {
	MountedHostDir   string
	CNINetDir        string
	CNIBinSourceDir  string
	CNIBinTargetDir  string
	UDSSocketAddress string
	LogLevel         string
	LogFormat        string
	NodeName         string
	RecoverPods      bool
}

func loadConfig() (*config, error) {
	c := &config{
		MountedHostDir:   utils.GetEnv("MOUNTED_HOST_DIR", "/host"),
		CNINetDir:        utils.GetEnv("CNI_NET_DIR", "/etc/cni/net.d"),
		CNIBinSourceDir:  utils.GetEnv("CNI_BIN_SOURCE_DIR", "/cni"),
		CNIBinTargetDir:  utils.GetEnv("CNI_BIN_TARGET_DIR", "/opt/cni/bin"),
		UDSSocketAddress: utils.GetEnv("UDS_SOCKET_ADDRESS", udslog.DefaultSocketAddress),
		LogLevel:         utils.GetEnv("LOG_LEVEL", "info"),
		LogFormat:        utils.GetEnv("LOG_FORMAT", "text"),
		NodeName:         utils.GetEnv("NODE_NAME", ""),
	}

	recoverPods, err := strconv.ParseBool(utils.GetEnv("RECOVER_PODS", "true"))
	if err != nil {
		return nil, fmt.Errorf("RECOVER_PODS must be true or false: %w", err)
	}
	c.RecoverPods = recoverPods

	if c.CNIBinSourceDir == "" {
		return nil, fmt.Errorf("CNI_BIN_SOURCE_DIR is required")
	}
	if c.CNIBinTargetDir == "" {
		return nil, fmt.Errorf("CNI_BIN_TARGET_DIR is required")
	}
	if c.UDSSocketAddress == "" {
		return nil, fmt.Errorf("UDS_SOCKET_ADDRESS is required")
	}
	return c, nil
}

func newInstaller(cfg *config) *install.Installer {
	return install.NewInstaller(&install.Config{
		MountedHostDir:   cfg.MountedHostDir,
		CNINetDir:        cfg.CNINetDir,
		CNIBinSourceDir:  cfg.CNIBinSourceDir,
		CNIBinTargetDir:  cfg.CNIBinTargetDir,
		UDSSocketAddress: cfg.UDSSocketAddress,
		LogLevel:         logging.New().Level(),
		NodeName:         cfg.NodeName,
		RecoverPods:      cfg.RecoverPods,
	})
}

// runReady implements the "ready" subcommand, which runs as the exec readiness probe.
// The image has no shell, and a port would be opened on the host's network.
func runReady() {
	cfg, err := loadConfig()
	if err == nil {
		err = newInstaller(cfg).CheckReady()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "not ready:", err)
		os.Exit(1)
	}
}

// runMetricsExporter implements the "metrics-exporter" subcommand, which serves the metrics
// of the installer on the same node. It runs in a pod of its own, on the pod network.
func runMetricsExporter() {
	if err := logging.Configure(utils.GetEnv("LOG_LEVEL", "info"), utils.GetEnv("LOG_FORMAT", "text")); err != nil {
		logging.Fatal(fmt.Errorf("failed to configure logger: %w", err))
	}
	log = slog.With("component", "metrics-exporter")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	exporter := metrics.NewExporter(utils.GetEnv("UDS_SOCKET_ADDRESS", udslog.DefaultSocketAddress), log)
	if err := metrics.Serve(ctx, utils.GetEnv("METRICS_PORT", 9465), exporter, log); err != nil {
		logging.Fatal(fmt.Errorf("failed to serve metrics: %w", err))
	}
}

func main() {
	if len(os.Args) > 1 {
		if len(os.Args) == 2 {
			switch os.Args[1] {
			case "ready":
				runReady()
				return
			case "metrics-exporter":
				runMetricsExporter()
				return
			}
		}
		logging.Fatal(fmt.Errorf("unknown arguments %q (the subcommands are: ready, metrics-exporter)", os.Args[1:]))
	}

	cfg, err := loadConfig()
	if err != nil {
		logging.Fatal(fmt.Errorf("failed to load configuration"), "error", err)
	}

	if err := logging.Configure(cfg.LogLevel, cfg.LogFormat); err != nil {
		logging.Fatal(fmt.Errorf("failed to configure logger: %w", err))
	}
	log = slog.With("component", "installer")
	log.Info("starting gopher-cni installer", "version", version.Version)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	g, ctx := errgroup.WithContext(ctx)

	udslogger := udslog.NewUDSLogger()
	// Metrics are served on the socket only, as a port would be opened on the host's network.
	// The metrics-exporter subcommand serves them on the pod network.
	registry := metrics.NewRegistry()
	udslogger.OnOperation = metrics.NewPlugin(registry).Observe
	udslogger.Handle("GET "+metrics.Path, metrics.Handler(registry))

	g.Go(func() error {
		if lErr := udslogger.StartUDSLogServer(ctx, filepath.Join(cfg.MountedHostDir, cfg.UDSSocketAddress)); lErr != nil {
			lErr.Print()
			return lErr.Error()
		}
		return nil
	})

	g.Go(func() error {
		if lErr := newInstaller(cfg).Install(ctx); lErr != nil {
			lErr.Print()
			return lErr.Error()
		}
		return nil
	})

	shutdownInitiated := make(chan struct{})
	g.Go(func() error {
		defer close(shutdownInitiated)
		<-ctx.Done()
		log.Info("received shutdown signal, initiating shutdown")
		return nil
	})

	shutdownComplete := make(chan struct{})
	go func() {
		defer close(shutdownComplete)
		if err := g.Wait(); err != nil {
			logging.Fatal(fmt.Errorf("exiting due to error"), "error", err)
		}
	}()

	<-shutdownInitiated

	gracePeriod := time.Second * 15
	select {
	case <-shutdownComplete:
	case <-time.After(gracePeriod):
		logging.Fatal(fmt.Errorf("timeout waiting for shutdown to complete"), "grace_period", gracePeriod)
	}

	log.Info("shutdown complete")
}
