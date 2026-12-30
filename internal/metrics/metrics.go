// Package metrics exposes Prometheus metrics for the installer and the webhook. The CNI
// plugin must not import it: the plugin runs for every pod, so its binary is kept small.
package metrics

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"time"

	"github.com/bartlettc22/gopher-cni/internal/udslog"
	"github.com/bartlettc22/gopher-cni/internal/version"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	admissionv1 "k8s.io/api/admission/v1"
)

const namespace = "gopher_cni"

// NewRegistry returns a registry with metrics about the process and its version.
func NewRegistry() *prometheus.Registry {
	registry := prometheus.NewRegistry()
	buildInfo := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "build_info",
		Help:      "Always 1. The version label is the running version of gopher-cni.",
	}, []string{"version"})
	buildInfo.WithLabelValues(version.Version).Set(1)
	registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		buildInfo,
	)
	return registry
}

// Path is the path that metrics are served on.
const Path = "/metrics"

// Handler returns a handler that serves the registry's metrics.
func Handler(registry *prometheus.Registry) http.Handler {
	return promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
}

// Serve serves handler at Path on a TCP port until ctx is cancelled.
func Serve(ctx context.Context, port int, handler http.Handler, log *slog.Logger) error {
	listener, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return err
	}
	return serve(ctx, listener, handler, log)
}

func serve(ctx context.Context, listener net.Listener, handler http.Handler, log *slog.Logger) error {
	mux := http.NewServeMux()
	mux.Handle("GET "+Path, handler)
	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	stop := context.AfterFunc(ctx, func() { _ = server.Close() })
	defer stop()

	log.Info("serving metrics", "address", listener.Addr().String())
	if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// pluginOutcomes lists the outcomes that each CNI command can have.
var pluginOutcomes = map[string][]string{
	"ADD":    {udslog.OutcomeConfigured, udslog.OutcomeSkipped, udslog.OutcomeFailed},
	"DEL":    {udslog.OutcomeSucceeded, udslog.OutcomeFailed},
	"CHECK":  {udslog.OutcomeSucceeded, udslog.OutcomeFailed},
	"STATUS": {udslog.OutcomeSucceeded, udslog.OutcomeFailed},
}

// Plugin holds the metrics about the CNI plugin's operations.
type Plugin struct {
	duration *prometheus.HistogramVec
}

// NewPlugin registers the metrics about the CNI plugin's operations.
func NewPlugin(registry *prometheus.Registry) *Plugin {
	p := &Plugin{duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: namespace,
		Name:      "plugin_operation_duration_seconds",
		Help:      "Duration of the CNI plugin's operations on this node, by CNI command and outcome.",
		Buckets:   []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30},
	}, []string{"command", "outcome"})}
	registry.MustRegister(p.duration)

	// Start every series at 0, so that the first failure shows up as an increase
	for command, outcomes := range pluginOutcomes {
		for _, outcome := range outcomes {
			p.duration.WithLabelValues(command, outcome)
		}
	}
	return p
}

// Observe records an operation. Unknown commands and outcomes are ignored, because any
// process on the node can write to the socket, and each new label value uses memory.
func (p *Plugin) Observe(op udslog.Operation) {
	if slices.Contains(pluginOutcomes[op.Command], op.Outcome) {
		p.duration.WithLabelValues(op.Command, op.Outcome).Observe(op.DurationSeconds)
	}
}

// Admission holds the metrics about admission requests.
type Admission struct {
	requests *prometheus.CounterVec
}

// NewAdmission registers the metrics about admission requests.
func NewAdmission(registry *prometheus.Registry) *Admission {
	a := &Admission{requests: prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "webhook_admission_requests_total",
		Help:      "Admission requests answered by the webhook, by webhook (mutate or validate) and outcome (allowed or denied).",
	}, []string{"webhook", "outcome"})}
	registry.MustRegister(a.requests)
	for _, webhook := range []string{"mutate", "validate"} {
		for _, outcome := range []string{"allowed", "denied"} {
			a.requests.WithLabelValues(webhook, outcome)
		}
	}
	return a
}

// Observe records the response to an admission request. It does nothing if a is nil.
func (a *Admission) Observe(webhook string, response *admissionv1.AdmissionResponse) {
	if a == nil {
		return
	}
	outcome := "denied"
	if response.Allowed {
		outcome = "allowed"
	}
	a.requests.WithLabelValues(webhook, outcome).Inc()
}
