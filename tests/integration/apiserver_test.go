//go:build integration

package integration

import (
	"context"
	"os/exec"
	"strings"
	"time"
)

const apiServerNamespace = "gopher-cni-test-apiserver"

// TestAPIServerUnavailable verifies that when the plugin can't reach the API server, pods
// that don't use gopher-cni still start, and pods that do start once it is available again.
// It changes the server in the kubeconfig that only the plugin uses.
func (s *IntegrationSuite) TestAPIServerUnavailable() {
	ctx := context.Background()
	const kubeconfig = "/etc/cni/net.d/ZZZ-gopher-cni-kubeconfig"
	onNode := func(script string) {
		out, err := exec.CommandContext(ctx, "docker", "exec", k3dServerNode, "sh", "-c", script).CombinedOutput()
		s.Require().NoError(err, "%s", out)
	}
	run := func(name string, args ...string) (string, error) {
		return kubectlWithStderr(ctx, append([]string{"run", name, "--namespace", apiServerNamespace,
			"--image", "registry.k8s.io/pause:3.9", "--restart", "Never"}, args...)...)
	}
	useGopherCNI := []string{"--labels", "gopher.cni/enabled=true", "--annotations", "gopher.cni/wgconf-secret=" + wgSecretName}
	waitReady := func(name string) error {
		_, err := kubectl(ctx, "wait", "pod/"+name, "--namespace", apiServerNamespace,
			"--for=condition=Ready", "--timeout=60s")
		return err
	}
	cleanUp := func() {
		kubectl(ctx, "delete", "namespace", apiServerNamespace, "--ignore-not-found") //nolint:errcheck
	}
	cleanUp()
	defer cleanUp()
	_, err := kubectl(ctx, "create", "namespace", apiServerNamespace)
	s.Require().NoError(err)

	s.Require().NoError(createWGSecret(ctx, apiServerNamespace, wgSecretName, s.podWGConf))
	onNode("cp -p " + kubeconfig + " /tmp/kubeconfig.bak && sed -i 's|server: .*|server: https://192.0.2.1:6443|' " + kubeconfig)
	restored := false
	restore := func() {
		if !restored {
			onNode("cp -p /tmp/kubeconfig.bak " + kubeconfig + " && rm /tmp/kubeconfig.bak")
			restored = true
		}
	}
	defer restore()

	_, err = run("test-tunnel", useGopherCNI...)
	s.Require().NoError(err)
	_, err = run("test-plain")
	s.Require().NoError(err)
	s.Require().NoError(waitReady("test-plain"), "a pod that doesn't use gopher-cni must start without the API server")

	// The other pod must fail, rather than start without a tunnel
	s.Require().Eventually(func() bool {
		events, _ := kubectl(ctx, "get", "events", "--namespace", apiServerNamespace, "-o", "jsonpath={.items[*].message}")
		return strings.Contains(events, "failed getting pod")
	}, 45*time.Second, time.Second, "the plugin must give up on the API server and report why")

	restore()
	s.Require().NoError(waitReady("test-tunnel"), "the pod must start once the API server is available")
}
