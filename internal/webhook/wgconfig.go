package webhook

import (
	"context"
	"errors"
	"fmt"

	"github.com/bartlettc22/gopher-cni/internal/cni"
	"github.com/bartlettc22/gopher-cni/internal/kubernetes"
	"github.com/bartlettc22/gopher-cni/internal/wireguard"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// fetchWGConfig retrieves and parses the WireGuard config from the named secret. It returns
// a *ValidationError if the secret or its contents are the problem, rather than reading it.
func (c *WebhookConfig) fetchWGConfig(ctx context.Context, namespace, secretName string) (*wireguard.Config, error) {
	if c.KubeClient == nil {
		return nil, fmt.Errorf("kubernetes client not configured")
	}
	invalid := func(format string, args ...any) error {
		return &ValidationError{Field: cni.AnnotationWGConfSecret, Message: fmt.Sprintf(format, args...)}
	}
	data, err := c.KubeClient.FetchSecretKey(ctx, namespace, secretName, cni.SecretKeyWGConf)
	switch {
	case apierrors.IsNotFound(err):
		return nil, invalid("secret %q not found in namespace %q", secretName, namespace)
	case errors.Is(err, kubernetes.ErrNoSecretKey):
		return nil, invalid("secret %q has no key %q", secretName, cni.SecretKeyWGConf)
	case err != nil:
		return nil, fmt.Errorf("failed to get wireguard config secret: %w", err)
	}
	cfg, err := wireguard.ParseConfig(data)
	if err != nil {
		return nil, invalid("invalid WireGuard config in secret %q: %v", secretName, err)
	}
	return cfg, nil
}

// checkWGConfig looks for problems in a config that has been parsed. Most of them don't
// make the pod's network setup fail: the pod would start with a tunnel that doesn't work.
//
// problems are certain to stop the tunnel from working. warnings are for configs that are
// probably wrong, but can be intended.
func checkWGConfig(cfg *wireguard.Config, cniMode string) (problems, warnings []string) {
	// WireGuard treats a key of only zeros as no key
	if key := cfg.WGConfig.PrivateKey; key == nil || *key == (wgtypes.Key{}) {
		problems = append(problems, "[Interface] has no PrivateKey")
	}
	if len(cfg.Addresses) == 0 {
		problems = append(problems, "[Interface] has no IPv4 Address")
	}
	seen := map[string]bool{}
	for _, address := range cfg.Addresses {
		if seen[address.String()] {
			problems = append(problems, fmt.Sprintf("[Interface] has Address %s more than once", address))
		}
		seen[address.String()] = true
	}

	peers := cfg.WGConfig.Peers
	if len(peers) == 0 {
		return append(problems, "there is no [Peer] section"), nil
	}
	hasEndpoint := false
	for i, peer := range peers {
		if peer.PublicKey == (wgtypes.Key{}) {
			problems = append(problems, fmt.Sprintf("[Peer] %d has no PublicKey", i+1))
		}
		if len(peer.AllowedIPs) == 0 {
			warnings = append(warnings, fmt.Sprintf("[Peer] %d has no AllowedIPs, so the tunnel doesn't exchange any traffic with it", i+1))
		}
		if peer.Endpoint == nil || peer.Endpoint.IP == nil {
			continue
		}
		hasEndpoint = true
		if peer.Endpoint.IP.To4() == nil && cniMode != cni.CNIModeHostOrigin {
			problems = append(problems, fmt.Sprintf("[Peer] %d has the IPv6 Endpoint %s, which is only supported in %s mode",
				i+1, peer.Endpoint.IP, cni.CNIModeHostOrigin))
		}
	}
	if !hasEndpoint {
		warnings = append(warnings, "no [Peer] has an Endpoint, so the tunnel only works if a peer connects to the pod")
	}
	return problems, warnings
}
