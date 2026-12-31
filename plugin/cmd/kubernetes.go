package cmd

import (
	"context"
	"fmt"
	"log/slog"
	"net"

	"github.com/bartlettc22/gopher-cni/internal/cni"
	"github.com/bartlettc22/gopher-cni/internal/kubernetes"
	"github.com/bartlettc22/gopher-cni/internal/utils"
	"github.com/containernetworking/cni/pkg/skel"
	cnitypes "github.com/containernetworking/cni/pkg/types"
	v1 "k8s.io/api/core/v1"
)

// These fields come from the invocation of the CNI from Kubernetes
type K8sArgs struct {
	cnitypes.CommonArgs
	IP                         net.IP
	K8S_POD_NAME               cnitypes.UnmarshallableString // nolint: golint, stylecheck
	K8S_POD_NAMESPACE          cnitypes.UnmarshallableString // nolint: golint, stylecheck
	K8S_POD_INFRA_CONTAINER_ID cnitypes.UnmarshallableString // nolint: golint, stylecheck
}

type CNIProvider struct {
	client kubernetes.Client
	pod    *v1.Pod
	log    *slog.Logger
}

// podFromArgs returns the namespace and name of the pod that the CNI was invoked for
func podFromArgs(args *skel.CmdArgs) (namespace, name string, err error) {
	if args == nil {
		return "", "", fmt.Errorf("CNI plugin args not provided")
	}
	k8sArgs := K8sArgs{}
	if err := cnitypes.LoadArgs(args.Args, &k8sArgs); err != nil {
		return "", "", err
	}
	namespace, name = string(k8sArgs.K8S_POD_NAMESPACE), string(k8sArgs.K8S_POD_NAME)
	if namespace == "" || name == "" {
		return "", "", fmt.Errorf("CNI runtime did not provide namespace/pod info; namespace: %q, pod: %q", namespace, name)
	}
	return namespace, name, nil
}

// newKubeProviderFromCNI fetches the pod that the CNI was invoked for from the API server
func newKubeProviderFromCNI(ctx context.Context, args *skel.CmdArgs, client kubernetes.Client, log *slog.Logger) (*CNIProvider, error) {
	namespace, name, err := podFromArgs(args)
	if err != nil {
		return nil, err
	}
	pod, err := client.GetPod(ctx, namespace, name)
	if err != nil {
		return nil, fmt.Errorf("failed getting pod %s/%s: %w", namespace, name, err)
	}
	return &CNIProvider{client: client, pod: pod, log: log}, nil
}

// FetchRawWireguardConfig fetches the raw wireguard configuration from the labeld secret
// If the label is not set, returns nil and no error
func (p CNIProvider) FetchRawWireguardConfig(ctx context.Context) ([]byte, error) {
	if fetchLabel(p.pod, cni.LabelEnabled) != "true" {
		p.log.Debug("resource excluded from processing; no '" + cni.LabelEnabled + "' label")
		return nil, nil
	}
	secretName := fetchAnnotation(p.pod, cni.AnnotationWGConfSecret)
	if secretName == "" {
		return nil, fmt.Errorf("missing required annotation: %s must specify a secret name", cni.AnnotationWGConfSecret)
	}
	return p.client.FetchSecretKey(ctx, p.PodNamespace(), secretName, cni.SecretKeyWGConf)
}

func (p CNIProvider) PodName() string {
	return p.pod.GetName()
}

func (p CNIProvider) PodNamespace() string {
	return p.pod.GetNamespace()
}

func (p CNIProvider) CNIMode() string {
	if mode := fetchAnnotation(p.pod, cni.AnnotationCNIMode); mode != "" {
		return mode
	}
	return cni.CNIModePodOrigin
}

// SplitTunnelCIDRs parses the split-tunnel-cidrs annotation into a list of networks
// that should be routed via the original default interface instead of WireGuard.
func (p CNIProvider) SplitTunnelCIDRs() ([]*net.IPNet, error) {
	raw := fetchAnnotation(p.pod, cni.AnnotationSplitTunnelCIDRs)
	if raw == "" {
		return nil, nil
	}
	return utils.ParseIPOrCIDRList(raw)
}

// fetchLabel returns the value of the pod's label, or "" if it is not set
func fetchLabel(pod *v1.Pod, label string) string {
	return pod.GetLabels()[label]
}

// fetchAnnotation returns the value of the pod's annotation, or "" if it is not set
func fetchAnnotation(pod *v1.Pod, annotation string) string {
	return pod.GetAnnotations()[annotation]
}
