package metrics

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/bartlettc22/gopher-cni/internal/udslog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
)

func TestServe(t *testing.T) {
	registry := NewRegistry()
	plugin := NewPlugin(registry)
	plugin.Observe(udslog.Operation{Command: "ADD", Outcome: udslog.OutcomeConfigured, DurationSeconds: 0.2})
	plugin.Observe(udslog.Operation{Command: "ADD", Outcome: "made-up"})
	plugin.Observe(udslog.Operation{Command: "made-up", Outcome: udslog.OutcomeFailed})
	admission := NewAdmission(registry)
	admission.Observe("mutate", &admissionv1.AdmissionResponse{Allowed: true})
	admission.Observe("validate", &admissionv1.AdmissionResponse{})

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		assert.NoError(t, serve(ctx, listener, Handler(registry), slog.New(slog.DiscardHandler)))
	}()

	resp, err := http.Get("http://" + listener.Addr().String() + "/metrics")
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	for _, line := range []string{
		`gopher_cni_build_info{version="`,
		`gopher_cni_plugin_operation_duration_seconds_bucket{command="ADD",outcome="configured",le="0.1"} 0`,
		`gopher_cni_plugin_operation_duration_seconds_bucket{command="ADD",outcome="configured",le="0.25"} 1`,
		`gopher_cni_plugin_operation_duration_seconds_count{command="ADD",outcome="failed"} 0`,
		`gopher_cni_plugin_operation_duration_seconds_count{command="DEL",outcome="succeeded"} 0`,
		`gopher_cni_webhook_admission_requests_total{outcome="allowed",webhook="mutate"} 1`,
		`gopher_cni_webhook_admission_requests_total{outcome="denied",webhook="mutate"} 0`,
		`gopher_cni_webhook_admission_requests_total{outcome="denied",webhook="validate"} 1`,
		"go_goroutines ",
		"process_start_time_seconds ",
	} {
		assert.Contains(t, string(body), "\n"+line)
	}
	assert.NotContains(t, string(body), "made-up")

	cancel()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("server did not stop")
	}
}

func TestServe_PortInUse(t *testing.T) {
	listener, err := net.Listen("tcp", ":0")
	require.NoError(t, err)
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	assert.Error(t, Serve(context.Background(), port, Handler(NewRegistry()), slog.New(slog.DiscardHandler)))
}

func TestAdmissionObserve_Disabled(t *testing.T) {
	var admission *Admission
	admission.Observe("mutate", &admissionv1.AdmissionResponse{Allowed: true})
}
