//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

const (
	pluginLogsNamespace = "gopher-cni-test-plugin-logs"
	pluginLogsNodeLabel = "gopher-cni-test-plugin-logs"
)

// TestPluginLogs verifies that the outcome of the plugin's operations appears in the
// installer pod's logs at the default log level.
func (s *IntegrationSuite) TestPluginLogs() {
	ctx := context.Background()
	s.createNamespace(ctx, pluginLogsNamespace)
	s.Require().NoError(createWGSecret(ctx, pluginLogsNamespace, wgSecretName, minimalNoopWGConf))

	// The webhook rejects pods whose secret is missing. To make the plugin fail, hold back
	// a pod with a node selector until its secret has been deleted.
	s.Require().NoError(createWGSecret(ctx, pluginLogsNamespace, "deleted", minimalNoopWGConf))
	defer kubectl(context.Background(), "label", "nodes", "--all", pluginLogsNodeLabel+"-") //nolint:errcheck

	const pod = `apiVersion: v1
kind: Pod
metadata:
  name: %s
  labels: {gopher.cni/enabled: "%t"}
  annotations: {gopher.cni/wgconf-secret: %s}
spec:
  terminationGracePeriodSeconds: 0
  nodeSelector: {%s}
  containers: [{name: app, image: "registry.k8s.io/pause:3.9"}]
---
`
	s.Require().NoError(kubectlApply(ctx, pluginLogsNamespace,
		fmt.Sprintf(pod, "configured", true, wgSecretName, "")+
			fmt.Sprintf(pod, "skipped", false, wgSecretName, "")+
			fmt.Sprintf(pod, "failed", true, "deleted", pluginLogsNodeLabel+`: "true"`)))
	_, err := kubectl(ctx, "delete", "secret/deleted", "--namespace", pluginLogsNamespace)
	s.Require().NoError(err)
	_, err = kubectl(ctx, "label", "nodes", "--all", pluginLogsNodeLabel+"=true")
	s.Require().NoError(err)

	line := s.awaitPluginLog(ctx, "configured", "CNI ADD succeeded")
	s.Equal("INFO", line["level"])
	s.Equal("configured", line["outcome"])
	s.Equal("pod-origin", line["mode"])

	line = s.awaitPluginLog(ctx, "skipped", "CNI ADD succeeded")
	s.Equal("skipped", line["outcome"])

	line = s.awaitPluginLog(ctx, "failed", "CNI ADD failed")
	s.Equal("ERROR", line["level"])
	s.Contains(line["error"], "failed to fetch wireguard config")

	_, err = kubectl(ctx, "delete", "pod/configured", "--namespace", pluginLogsNamespace)
	s.Require().NoError(err)
	line = s.awaitPluginLog(ctx, "configured", "CNI DEL succeeded")
	s.Equal("INFO", line["level"])
}

// awaitPluginLog waits for the plugin to log msg for a pod, and returns the line's attributes.
func (s *IntegrationSuite) awaitPluginLog(ctx context.Context, pod, msg string) map[string]any {
	var found map[string]any
	s.Require().Eventually(func() bool {
		logs, err := kubectl(ctx, "logs", "--namespace", helmNamespace, "daemonset/"+helmRelease)
		if err != nil {
			return false
		}
		for line := range strings.Lines(logs) {
			var data map[string]any
			if json.Unmarshal([]byte(line), &data) == nil && data["component"] == "cni-plugin" &&
				data["namespace"] == pluginLogsNamespace && data["pod"] == pod && data["msg"] == msg {
				found = data
				return true
			}
		}
		return false
	}, 60*time.Second, time.Second, "no %q log for pod %s in the installer's logs", msg, pod)
	return found
}
