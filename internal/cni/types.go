package cni

import (
	cnitypes "github.com/containernetworking/cni/pkg/types"
	cniv1 "github.com/containernetworking/cni/pkg/types/100"
)

const (

	// LabelPrefix is the prefix for all gopher-cni labels/annotations
	LabelPrefix = "gopher.cni/"

	// LabelEnabled is the label key that must be set to "true" for gopher-cni injection
	LabelEnabled = LabelPrefix + "enabled"

	// AnnotationWGConfSecret is the annotation key for the WireGuard config secret name
	AnnotationWGConfSecret = LabelPrefix + "wgconf-secret"

	// SecretKeyWGConf is the key in the Kubernetes secret that contains the wireguard configuration
	SecretKeyWGConf = "wg.conf"

	// CapabilityPodAnnotations is the CNI capability that makes the container runtime pass the
	// pod's annotations to the plugin. containerd and CRI-O support it.
	CapabilityPodAnnotations = "io.kubernetes.cri.pod-annotations"

	// AnnotationCNIMode is the annotation key for the CNI operation mode
	AnnotationCNIMode = LabelPrefix + "cni-mode"

	// AnnotationSplitTunnelCIDRs is the annotation key for a comma-separated list of CIDRs
	// that should be routed via the default interface instead of the WireGuard tunnel.
	AnnotationSplitTunnelCIDRs = LabelPrefix + "split-tunnel-cidrs"

	// AnnotationSplitTunnelOverlap permits split-tunnel CIDRs that are less specific than
	// a WireGuard address or DNS server but still overlap. Set to "allow" to enable.
	AnnotationSplitTunnelOverlap = LabelPrefix + "split-tunnel-overlap"

	// AnnotationSplitTunnelDNSZones is a comma-separated list of DNS zone suffixes that
	// should be resolved via the cluster DNS server instead of the WireGuard tunnel DNS.
	// Requires a CoreDNS sidecar to be injected; the cluster DNS IP is discovered from
	// the kube-dns service in kube-system at admission time.
	AnnotationSplitTunnelDNSZones = LabelPrefix + "split-tunnel-dns-zones"

	// AnnotationNATPMP enables port forwarding through the tunnel with NAT-PMP when set to "true".
	// The webhook injects a sidecar that requests the mapping and writes the assigned port
	// to files in NATPMPDir, which is mounted into every app container.
	AnnotationNATPMP = LabelPrefix + "nat-pmp"

	// AnnotationNATPMPGateway overrides the NAT-PMP gateway address. Defaults to the
	// first DNS server in the WireGuard config.
	AnnotationNATPMPGateway = LabelPrefix + "nat-pmp-gateway"

	// NATPMPDir is where the NAT-PMP sidecar writes the forwarded ports and public IP,
	// in both the sidecar and the app containers.
	NATPMPDir = "/var/run/gopher-cni/nat-pmp"

	// NATPMPGatewayEnvVar is the environment variable that passes the gateway address
	// to the NAT-PMP sidecar.
	NATPMPGatewayEnvVar = "NAT_PMP_GATEWAY"

	// CNIModePodOrigin is the pod-origin CNI mode
	CNIModePodOrigin = "pod-origin"

	// CNIModeHostOrigin is the host-origin CNI mode
	CNIModeHostOrigin = "host-origin"

	// DefaultCNIMode is the default CNI mode
	DefaultCNIMode = CNIModePodOrigin

	// PluginBinaryName is the name of the CNI plugin binary
	PluginBinaryName = "gopher-cni"

	// ValidatorContainerName is the name of the init container, injected by the webhook,
	// that fails if the WireGuard interface is missing
	ValidatorContainerName = "gopher-cni-validator"

	// InterfaceName is the name of the WireGuard interface
	InterfaceName = "gcni0"
)

// PluginConfig is the configuration for the CNI plugin
// Used both for CNI config installation and for the CNI plugin itself
type PluginConfig struct {
	cnitypes.NetConf

	PrevResultV1 *cniv1.Result `json:"-"`

	// PodAnnotations are the pod's annotations, or nil if the container runtime didn't pass them
	PodAnnotations map[string]string `json:"-"`

	LogLevel       string                  `json:"log_level,omitempty"`
	LogUDSAddress  string                  `json:"log_uds_address,omitempty"`
	SkipRouteCIDRs []string                `json:"skip_route_cidrs,omitempty"`
	Kubernetes     *PluginKubernetesConfig `json:"kubernetes,omitempty"`
}

// PluginKubernetesConfig is the configuration for the Kubernetes integration
type PluginKubernetesConfig struct {
	Kubeconfig string `json:"kubeconfig,omitempty"`
}
