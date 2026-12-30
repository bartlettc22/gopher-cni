//go:build integration

package integration

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"
)

const recoveryNamespace = "gopher-cni-test-recovery"

// TestRecoverPodsStartedBeforeInstall verifies that pods whose network was set up
// while the plugin was not installed are recreated once it is, and that pods
// without a controller are left alone.
func (s *IntegrationSuite) TestRecoverPodsStartedBeforeInstall() {
	ctx := context.Background()
	s.createNamespace(ctx, recoveryNamespace)
	s.Require().NoError(createWGSecret(ctx, recoveryNamespace, wgSecretName, minimalNoopWGConf))

	setNodeSelector := func(value string) error {
		_, err := kubectl(ctx, "patch", "daemonset/"+helmRelease, "--namespace", helmNamespace, "--type", "merge",
			"--patch", fmt.Sprintf(`{"spec":{"template":{"spec":{"nodeSelector":{"gopher-cni-test":%s}}}}}`, value))
		return err
	}
	// Later tests need the installer, even if this one fails.
	restored := false
	defer func() {
		if !restored {
			_ = setNodeSelector("null")
		}
	}()

	fmt.Println("Removing the installer from the node...")
	s.Require().NoError(setNodeSelector(`"no-such-node"`))
	s.Require().NoError(awaitPodsDeleted(ctx, helmNamespace,
		"app.kubernetes.io/name=gopher-cni,app.kubernetes.io/component=installer", 90*time.Second))
	s.Require().NoError(awaitConflistClean(ctx, 30*time.Second))

	fmt.Println("Creating pods without the plugin...")
	const podTemplate = `
    metadata:
      labels: {app: %[1]s, gopher.cni/enabled: "true"}
      annotations: {gopher.cni/wgconf-secret: %[2]s}
    spec:
      terminationGracePeriodSeconds: 0
      containers: [{name: app, image: "registry.k8s.io/pause:3.9"}]
`
	manifest := "apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: owned}\nspec:\n  selector: {matchLabels: {app: owned}}\n  template:" +
		fmt.Sprintf(podTemplate, "owned", wgSecretName) +
		"---\napiVersion: v1\nkind: List\nitems:\n  - apiVersion: v1\n    kind: Pod" +
		strings.Replace(fmt.Sprintf(podTemplate, "bare", wgSecretName), "metadata:", "metadata:\n      name: bare", 1)
	file, err := os.CreateTemp("", "recovery-*.yaml")
	s.Require().NoError(err)
	defer os.Remove(file.Name())
	_, err = file.WriteString(manifest)
	s.Require().NoError(err)
	s.Require().NoError(file.Close())
	_, err = kubectl(ctx, "apply", "--namespace", recoveryNamespace, "-f", file.Name())
	s.Require().NoError(err)

	podUID := func(app string) string {
		out, err := kubectl(ctx, "get", "pods", "--namespace", recoveryNamespace, "--selector", "app="+app,
			"-o", `jsonpath={.items[*].metadata.uid}`)
		s.Require().NoError(err)
		return out
	}
	for _, app := range []string{"owned", "bare"} {
		s.Require().Eventually(func() bool {
			out, _ := kubectl(ctx, "get", "pods", "--namespace", recoveryNamespace, "--selector", "app="+app,
				"-o", `jsonpath={.items[*].status.initContainerStatuses[0].lastState.terminated.exitCode}`)
			return out == "1"
		}, 90*time.Second, 2*time.Second, "%s pod must fail validation without the plugin", app)
	}
	ownedUID, bareUID := podUID("owned"), podUID("bare")

	fmt.Println("Restoring the installer...")
	s.Require().NoError(setNodeSelector("null"))
	restored = true
	_, err = kubectl(ctx, "rollout", "status", "daemonset/"+helmRelease, "--namespace", helmNamespace, "--timeout", "60s")
	s.Require().NoError(err)

	_, err = kubectl(ctx, "rollout", "status", "deployment/owned", "--namespace", recoveryNamespace, "--timeout", "120s")
	s.Require().NoError(err, "the Deployment's pod must recover")
	s.NotContains(podUID("owned"), ownedUID, "the Deployment's pod must have been recreated")
	s.Equal(bareUID, podUID("bare"), "a pod without a controller must not be evicted")

	logs, err := kubectl(ctx, "logs", "--namespace", helmNamespace, "daemonset/"+helmRelease)
	s.Require().NoError(err)
	s.Equal(1, strings.Count(logs, "evicted pod that started before the CNI plugin was installed"), "installer logs:\n%s", logs)
	s.Contains(logs, "has no controller to recreate it")
}
