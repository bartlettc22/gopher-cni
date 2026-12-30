//go:build integration

package integration

import (
	"context"
	"fmt"
	"os/exec"
	"time"
)

const availabilityNamespace = "gopher-cni-test-availability"

// TestInstallerReadiness verifies that the installer pod is only ready while the
// plugin is installed on the node.
func (s *IntegrationSuite) TestInstallerReadiness() {
	ctx := context.Background()
	const binary = "/opt/cni/bin/gopher-cni"
	move := func(from, to string) error {
		return exec.CommandContext(ctx, "docker", "exec", k3dServerNode, "mv", from, to).Run()
	}
	waitReady := func(status string) error {
		_, err := kubectl(ctx, "wait", "pod", "--namespace", helmNamespace,
			"--selector", "app.kubernetes.io/component=installer",
			"--for=condition=Ready="+status, "--timeout=60s")
		return err
	}
	s.Require().NoError(waitReady("true"))

	s.Require().NoError(move(binary, binary+".bak"))
	notReadyErr := waitReady("false")
	// Later tests need the plugin, even if this one fails.
	s.Require().NoError(move(binary+".bak", binary))
	s.Require().NoError(notReadyErr, "installer must not be ready without the plugin binary")
	s.Require().NoError(waitReady("true"), "installer must be ready again")
}

// TestWebhookRolloutKeepsServing verifies that pods can be created without errors
// while the webhook's replicas are replaced.
func (s *IntegrationSuite) TestWebhookRolloutKeepsServing() {
	ctx := context.Background()
	s.createNamespace(ctx, availabilityNamespace)
	s.Require().NoError(createWGSecret(ctx, availabilityNamespace, wgSecretName, minimalNoopWGConf))
	deployment := "deployment/" + webhookServiceName

	_, err := kubectl(ctx, "rollout", "restart", deployment, "--namespace", helmNamespace)
	s.Require().NoError(err)
	rollout := make(chan error, 1)
	go func() {
		_, err := kubectl(ctx, "rollout", "status", deployment, "--namespace", helmNamespace, "--timeout", "120s")
		rollout <- err
	}()

	// Keep going for a while after the rollout, until the old replicas are gone.
	var done <-chan time.Time
	requests := 0
	for finished := false; !finished; {
		stderr, err := kubectlWithStderr(ctx, "run", "probe", "--namespace", availabilityNamespace,
			"--image", "registry.k8s.io/pause:3.9", "--labels", "gopher.cni/enabled=true",
			"--overrides", fmt.Sprintf(`{"metadata":{"annotations":{"gopher.cni/wgconf-secret":%q}}}`, wgSecretName),
			"--restart", "Never", "--dry-run=server", "--output", "name")
		s.Require().NoError(err, "request %d failed: %s", requests, stderr)
		requests++
		select {
		case err := <-rollout:
			s.Require().NoError(err)
			done = time.After(10 * time.Second)
		case <-done:
			finished = true
		default:
		}
	}
	s.T().Logf("%d requests succeeded during the rollout", requests)
}
