package webhook

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/bartlettc22/gopher-cni/internal/cni"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// applyPatch applies JSON patch "add" and "replace" operations to a pod, the
// way the API server would, and returns the result. It supports only what the
// webhook generates: object members, array indices and "-" (append).
func applyPatch(t *testing.T, pod *corev1.Pod, patchJSON []byte) *corev1.Pod {
	t.Helper()

	raw, err := json.Marshal(pod)
	require.NoError(t, err)
	var doc any
	require.NoError(t, json.Unmarshal(raw, &doc))

	var ops []struct {
		Op    string `json:"op"`
		Path  string `json:"path"`
		Value any    `json:"value"`
	}
	require.NoError(t, json.Unmarshal(patchJSON, &ops))

	for _, op := range ops {
		require.Contains(t, []string{"add", "replace"}, op.Op, "unsupported op in %s", op.Path)
		parts := strings.Split(strings.TrimPrefix(op.Path, "/"), "/")
		doc = setPath(t, doc, parts, op.Value, op.Op, op.Path)
	}

	out, err := json.Marshal(doc)
	require.NoError(t, err)
	result := &corev1.Pod{}
	require.NoError(t, json.Unmarshal(out, result))
	return result
}

func setPath(t *testing.T, node any, parts []string, value any, op, fullPath string) any {
	t.Helper()
	key := parts[0]
	last := len(parts) == 1

	switch n := node.(type) {
	case map[string]any:
		if last {
			if op == "replace" {
				_, exists := n[key]
				require.True(t, exists, "replace of missing member %s", fullPath)
			}
			n[key] = value
			return n
		}
		child, ok := n[key]
		require.True(t, ok, "path %s does not exist", fullPath)
		n[key] = setPath(t, child, parts[1:], value, op, fullPath)
		return n
	case []any:
		if last && key == "-" {
			require.Equal(t, "add", op)
			return append(n, value)
		}
		i, err := strconv.Atoi(key)
		require.NoError(t, err, "bad array index in %s", fullPath)
		require.Less(t, i, len(n), "array index out of range in %s", fullPath)
		if last {
			n[i] = value
			return n
		}
		n[i] = setPath(t, n[i], parts[1:], value, op, fullPath)
		return n
	default:
		t.Fatalf("path %s goes through a non-container value", fullPath)
		return nil
	}
}

func natPMPPod(annotations map[string]string, containers ...corev1.Container) *corev1.Pod {
	all := map[string]string{
		cni.AnnotationWGConfSecret: "wgsecret",
		cni.AnnotationNATPMP:       "true",
	}
	for k, v := range annotations {
		all[k] = v
	}
	if len(containers) == 0 {
		containers = []corev1.Container{{Name: "app", Image: "nginx:latest"}}
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test-pod",
			Namespace:   "default",
			Labels:      map[string]string{cni.LabelEnabled: "true"},
			Annotations: all,
		},
		// The API server defaults dnsPolicy before admission webhooks run.
		Spec: corev1.PodSpec{Containers: containers, DNSPolicy: corev1.DNSClusterFirst},
	}
}

// mutatePod runs the mutating webhook on pod with a WireGuard secret holding
// wgConf, and returns the pod with the patch applied.
func mutatePod(t *testing.T, pod *corev1.Pod, wgConf []byte) *corev1.Pod {
	t.Helper()
	resp := mutateResponse(t, pod, wgConf)
	require.True(t, resp.Allowed, "mutation denied: %v", resp.Result)
	require.NotNil(t, resp.Patch)
	return applyPatch(t, pod, resp.Patch)
}

func mutateResponse(t *testing.T, pod *corev1.Pod, wgConf []byte) *admissionv1.AdmissionResponse {
	cfg := DefaultWebhookConfig()
	cfg.KubeClient = newWebhookMockClient("default", "wgsecret", map[string][]byte{cni.SecretKeyWGConf: wgConf})
	return NewMutateHandler(cfg).mutate(t.Context(), createAdmissionReview(pod))
}

func findContainer(containers []corev1.Container, name string) *corev1.Container {
	for i := range containers {
		if containers[i].Name == name {
			return &containers[i]
		}
	}
	return nil
}

func TestNATPMP_InjectsSidecarVolumeAndMounts(t *testing.T) {
	pod := natPMPPod(nil,
		corev1.Container{Name: "app", Image: "nginx:latest"},
		corev1.Container{Name: "worker", Image: "busybox", VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/data"}}},
	)
	pod.Spec.Volumes = []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}

	got := mutatePod(t, pod, wgConfWithDNS("10.2.0.1"))

	// The sidecar is a native sidecar that runs after the validator.
	require.Len(t, got.Spec.InitContainers, 2)
	assert.Equal(t, InitContainerName, got.Spec.InitContainers[0].Name)
	sidecar := got.Spec.InitContainers[1]
	assert.Equal(t, NATPMPContainerName, sidecar.Name)
	assert.Equal(t, []string{"nat-pmp"}, sidecar.Args)
	require.NotNil(t, sidecar.RestartPolicy)
	assert.Equal(t, corev1.ContainerRestartPolicyAlways, *sidecar.RestartPolicy)
	assert.Equal(t, []corev1.EnvVar{{Name: cni.NATPMPGatewayEnvVar, Value: "10.2.0.1"}}, sidecar.Env, "gateway defaults to the tunnel DNS server")
	require.NotNil(t, sidecar.StartupProbe)
	require.NotNil(t, sidecar.StartupProbe.Exec)
	assert.Equal(t, []string{"/gopher-sidecar", "nat-pmp-ready"}, sidecar.StartupProbe.Exec.Command)
	assert.Equal(t, []corev1.VolumeMount{{Name: NATPMPVolumeName, MountPath: cni.NATPMPDir}}, sidecar.VolumeMounts)

	// The volume is added alongside the pod's own.
	require.Len(t, got.Spec.Volumes, 2)
	assert.Equal(t, "data", got.Spec.Volumes[0].Name)
	assert.Equal(t, NATPMPVolumeName, got.Spec.Volumes[1].Name)

	// Every app container gets a read-only mount, keeping its own mounts.
	wantMount := corev1.VolumeMount{Name: NATPMPVolumeName, MountPath: cni.NATPMPDir, ReadOnly: true}
	assert.Equal(t, []corev1.VolumeMount{wantMount}, findContainer(got.Spec.Containers, "app").VolumeMounts)
	assert.Equal(t, []corev1.VolumeMount{{Name: "data", MountPath: "/data"}, wantMount}, findContainer(got.Spec.Containers, "worker").VolumeMounts)
}

func TestNATPMP_GatewayAnnotationOverridesDNS(t *testing.T) {
	pod := natPMPPod(map[string]string{cni.AnnotationNATPMPGateway: "10.64.0.1"})

	got := mutatePod(t, pod, wgConfWithDNS("10.2.0.1"))

	sidecar := findContainer(got.Spec.InitContainers, NATPMPContainerName)
	require.NotNil(t, sidecar)
	assert.Equal(t, []corev1.EnvVar{{Name: cni.NATPMPGatewayEnvVar, Value: "10.64.0.1"}}, sidecar.Env)
}

func TestNATPMP_WithSplitDNSOnPodWithoutVolumes(t *testing.T) {
	// Both features add a volume. Each must be kept, which needs the second to
	// append rather than create /spec/volumes again.
	pod := natPMPPod(map[string]string{cni.AnnotationSplitTunnelDNSZones: "cluster.local"})

	got := mutatePod(t, pod, wgConfWithDNS("10.2.0.1"))

	var volumes []string
	for _, v := range got.Spec.Volumes {
		volumes = append(volumes, v.Name)
	}
	assert.ElementsMatch(t, []string{CoreDNSVolumeName, NATPMPVolumeName}, volumes)

	var initContainers []string
	for _, c := range got.Spec.InitContainers {
		initContainers = append(initContainers, c.Name)
	}
	assert.Equal(t, []string{InitContainerName, CoreDNSConfigContainerName, NATPMPContainerName}, initContainers)

	// The CoreDNS sidecar is injected, not one of the pod's own containers, so it gets no mount.
	coreDNS := findContainer(got.Spec.Containers, CoreDNSContainerName)
	require.NotNil(t, coreDNS)
	for _, m := range coreDNS.VolumeMounts {
		assert.NotEqual(t, NATPMPVolumeName, m.Name)
	}
	assert.Len(t, findContainer(got.Spec.Containers, "app").VolumeMounts, 1)
}

func TestNATPMP_NotEnabled(t *testing.T) {
	for _, value := range []string{"", "false"} {
		pod := natPMPPod(map[string]string{cni.AnnotationNATPMP: value})

		got := mutatePod(t, pod, wgConfWithDNS("10.2.0.1"))

		assert.Nil(t, findContainer(got.Spec.InitContainers, NATPMPContainerName), "value %q", value)
		assert.Empty(t, got.Spec.Volumes, "value %q", value)
	}
}

func TestNATPMP_DeniedWithoutGateway(t *testing.T) {
	resp := mutateResponse(t, natPMPPod(nil), wgConfWithDNS(""))

	assert.False(t, resp.Allowed)
	require.NotNil(t, resp.Result)
	assert.Contains(t, resp.Result.Message, "no gateway is known")
	assert.Contains(t, resp.Result.Message, cni.AnnotationNATPMPGateway)
}

func TestNATPMP_DeniedWithInvalidGateway(t *testing.T) {
	resp := mutateResponse(t, natPMPPod(map[string]string{cni.AnnotationNATPMPGateway: "gateway.example"}), wgConfWithDNS("10.2.0.1"))

	assert.False(t, resp.Allowed)
	require.NotNil(t, resp.Result)
	assert.Contains(t, resp.Result.Message, "must be an IPv4 address")
}
