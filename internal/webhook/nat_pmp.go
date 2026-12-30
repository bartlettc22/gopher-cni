package webhook

import (
	"context"
	"fmt"
	"net"

	"github.com/bartlettc22/gopher-cni/internal/cni"
	corev1 "k8s.io/api/core/v1"
)

// natPMPStartupProbe lets app containers start only once the sidecar has written
// the forwarded ports. It allows two minutes, which covers the sidecar failing and
// being restarted a few times before the gateway answers.
var natPMPStartupProbe = &corev1.Probe{
	ProbeHandler: corev1.ProbeHandler{
		Exec: &corev1.ExecAction{Command: []string{sidecarBinary, "nat-pmp-ready"}},
	},
	PeriodSeconds:    1,
	FailureThreshold: 120,
}

// natPMPEnabled reports whether the pod asks for NAT-PMP port forwarding.
func natPMPEnabled(annotations map[string]string) bool {
	return annotations[cni.AnnotationNATPMP] == "true"
}

// createNATPMPPatches injects a native sidecar that requests a forwarded port from
// the VPN gateway with NAT-PMP, plus a shared volume, mounted read-only into every
// app container, that the sidecar writes the assigned ports to.
func (h *MutateHandler) createNATPMPPatches(ctx context.Context, pod *corev1.Pod, volumesExist bool) ([]PatchOperation, error) {
	if !natPMPEnabled(pod.Annotations) {
		return nil, nil
	}
	if hasContainer(pod.Spec.InitContainers, NATPMPContainerName) || hasContainer(pod.Spec.Containers, NATPMPContainerName) {
		return nil, fmt.Errorf("container named %q already exists in pod", NATPMPContainerName)
	}

	gateway, err := h.natPMPGateway(ctx, pod)
	if err != nil {
		return nil, err
	}
	mutateLogger.Debug("configuring NAT-PMP", "namespace", pod.Namespace, "pod", pod.Name, "gateway", gateway)

	volume := corev1.Volume{
		Name:         NATPMPVolumeName,
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
	}
	patches := []PatchOperation{
		addVolumePatch(volume, volumesExist),
		// The validator init container patch always runs first, so the list exists.
		{Op: "add", Path: "/spec/initContainers/-", Value: h.Config.createNATPMPSidecarContainer(gateway)},
	}

	mount := corev1.VolumeMount{Name: NATPMPVolumeName, MountPath: cni.NATPMPDir, ReadOnly: true}
	for i, c := range pod.Spec.Containers {
		if len(c.VolumeMounts) == 0 {
			patches = append(patches, PatchOperation{Op: "add", Path: fmt.Sprintf("/spec/containers/%d/volumeMounts", i), Value: []corev1.VolumeMount{mount}})
		} else {
			patches = append(patches, PatchOperation{Op: "add", Path: fmt.Sprintf("/spec/containers/%d/volumeMounts/-", i), Value: mount})
		}
	}

	return patches, nil
}

// natPMPGateway returns the gateway address from the nat-pmp-gateway annotation,
// or else the first DNS server in the WireGuard config.
func (h *MutateHandler) natPMPGateway(ctx context.Context, pod *corev1.Pod) (string, error) {
	if raw := pod.Annotations[cni.AnnotationNATPMPGateway]; raw != "" {
		if err := validateNATPMPGateway(raw); err != nil {
			return "", err
		}
		return raw, nil
	}

	dnsServers, err := h.getTunnelDNSServers(ctx, pod.Namespace, pod.Annotations[cni.AnnotationWGConfSecret])
	if err != nil {
		return "", fmt.Errorf("failed to read DNS from WireGuard secret to use as the NAT-PMP gateway: %w", err)
	}
	if len(dnsServers) == 0 {
		return "", fmt.Errorf("%s is enabled but no gateway is known: set %s, or add a DNS server to the WireGuard config",
			cni.AnnotationNATPMP, cni.AnnotationNATPMPGateway)
	}
	return dnsServers[0], nil
}

// validateNATPMPGateway checks that a gateway address is an IPv4 address.
func validateNATPMPGateway(raw string) error {
	ip := net.ParseIP(raw)
	if ip == nil || ip.To4() == nil {
		return fmt.Errorf("invalid %s %q: must be an IPv4 address", cni.AnnotationNATPMPGateway, raw)
	}
	return nil
}

// createNATPMPSidecarContainer creates the NAT-PMP native sidecar: an init container
// with restartPolicy Always, which keeps running alongside the app containers.
func (c *WebhookConfig) createNATPMPSidecarContainer(gateway string) corev1.Container {
	always := corev1.ContainerRestartPolicyAlways
	return corev1.Container{
		Name:          NATPMPContainerName,
		Image:         c.Image,
		Args:          []string{"nat-pmp"},
		RestartPolicy: &always,
		Env: []corev1.EnvVar{{
			Name:  cni.NATPMPGatewayEnvVar,
			Value: gateway,
		}},
		StartupProbe: natPMPStartupProbe,
		VolumeMounts: []corev1.VolumeMount{{
			Name:      NATPMPVolumeName,
			MountPath: cni.NATPMPDir,
		}},
	}
}
