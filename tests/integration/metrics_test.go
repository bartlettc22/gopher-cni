//go:build integration

package integration

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const (
	metricsNamespace = "gopher-cni-test-metrics"
	metricsPort      = 9465
)

// TestMetrics verifies that creating and deleting pods is counted in the metrics of the
// plugin, served by the exporter, and of the webhook.
func (s *IntegrationSuite) TestMetrics() {
	ctx := context.Background()
	s.createNamespace(ctx, metricsNamespace)
	s.Require().NoError(createWGSecret(ctx, metricsNamespace, wgSecretName, minimalNoopWGConf))

	operations := func(command, outcome string) string {
		return fmt.Sprintf(`gopher_cni_plugin_operation_duration_seconds_count{command=%q,outcome=%q}`, command, outcome)
	}
	admissions := func(webhook, outcome string) string {
		return fmt.Sprintf(`gopher_cni_webhook_admission_requests_total{outcome=%q,webhook=%q}`, outcome, webhook)
	}
	awaitIncrease := func(component, series string, before float64) {
		s.Require().Eventually(func() bool {
			return s.sumMetric(ctx, component, series) > before
		}, 30*time.Second, time.Second, "%s must increase from %v", series, before)
	}

	added := s.sumMetric(ctx, "metrics-exporter", operations("ADD", "configured"))
	deleted := s.sumMetric(ctx, "metrics-exporter", operations("DEL", "succeeded"))
	mutated := s.sumMetric(ctx, "webhook", admissions("mutate", "allowed"))
	validated := s.sumMetric(ctx, "webhook", admissions("validate", "allowed"))
	denied := s.sumMetric(ctx, "webhook", admissions("mutate", "denied"))

	const pod = `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"app","labels":{"gopher.cni/enabled":"true"},
		"annotations":{"gopher.cni/wgconf-secret":%q}},
		"spec":{"terminationGracePeriodSeconds":0,"containers":[{"name":"app","image":"registry.k8s.io/pause:3.9"}]}}`
	s.Require().Error(kubectlApply(ctx, metricsNamespace, fmt.Sprintf(pod, "no-such-secret")))
	s.Require().NoError(kubectlApply(ctx, metricsNamespace, fmt.Sprintf(pod, wgSecretName)))
	s.Require().NoError(awaitPodReady(ctx, metricsNamespace, "app", wgPodTimeout))
	awaitIncrease("metrics-exporter", operations("ADD", "configured"), added)
	awaitIncrease("webhook", admissions("mutate", "allowed"), mutated)
	awaitIncrease("webhook", admissions("validate", "allowed"), validated)
	awaitIncrease("webhook", admissions("mutate", "denied"), denied)

	_, err := kubectl(ctx, "delete", "pod/app", "--namespace", metricsNamespace)
	s.Require().NoError(err)
	awaitIncrease("metrics-exporter", operations("DEL", "succeeded"), deleted)

	// Serving metrics must not open a port on the node
	sockets, err := exec.CommandContext(ctx, "docker", "exec", k3dServerNode, "cat", "/proc/net/tcp", "/proc/net/tcp6").Output()
	s.Require().NoError(err)
	listening := func(port int) string { return fmt.Sprintf(`:%04X [0-9A-F]+:0000 0A `, port) }
	s.Require().Regexp(listening(6443), string(sockets), "the API server's port must be found")
	s.NotRegexp(listening(metricsPort), string(sockets))
}

// sumMetric scrapes all pods of a component and returns the sum of a series.
func (s *IntegrationSuite) sumMetric(ctx context.Context, component, series string) float64 {
	pods, err := kubectl(ctx, "get", "pods", "--namespace", helmNamespace,
		"--selector", "app.kubernetes.io/component="+component, "--field-selector", "status.phase=Running",
		"-o", `go-template={{range .items}}{{if not .metadata.deletionTimestamp}}{{.metadata.name}}{{"\n"}}{{end}}{{end}}`)
	s.Require().NoError(err)
	s.Require().NotEmpty(pods)

	sum := 0.0
	for _, pod := range strings.Fields(pods) {
		metrics, err := kubectl(ctx, "get", "--raw",
			fmt.Sprintf("/api/v1/namespaces/%s/pods/%s:%d/proxy/metrics", helmNamespace, pod, metricsPort))
		s.Require().NoError(err, "scrape %s", pod)
		found := false
		for line := range strings.Lines(metrics) {
			if value, ok := strings.CutPrefix(line, series+" "); ok {
				n, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
				s.Require().NoError(err)
				sum += n
				found = true
			}
		}
		s.Require().True(found, "%s has no series %s", pod, series)
	}
	return sum
}
