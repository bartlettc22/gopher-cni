package cmd

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"time"

	"github.com/bartlettc22/gopher-cni/internal/cni"
	"github.com/bartlettc22/gopher-cni/internal/kubernetes"
	"github.com/bartlettc22/gopher-cni/internal/udslog"
	"github.com/bartlettc22/gopher-cni/internal/version"
	"github.com/bartlettc22/gopher-cni/internal/wireguard"
	"github.com/containernetworking/cni/pkg/skel"
	cnitypes "github.com/containernetworking/cni/pkg/types"
	"github.com/vishvananda/netlink"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

// Overrideable functions for unit tests
var newKubeClient = kubernetes.NewClientFromConfigFile
var setupViaHost func(string, string, *wgtypes.Config, []*netlink.Addr, []*net.IPNet, []*net.IPNet, int, *slog.Logger) error = setupWGViaHost
var setupViaContainer func(string, string, *wgtypes.Config, []*netlink.Addr, []*net.IPNet, []*net.IPNet, int, *slog.Logger) error = setupWGViaContainer

// apiTimeout limits how long an ADD waits for the API server, in total. Without a
// limit, an API server that doesn't respond would block pods until the container runtime
// gives up. The kubelet retries pods that fail.
var apiTimeout = 10 * time.Second

func Add(args *skel.CmdArgs) error {
	return run("ADD", args, slog.LevelInfo, add)
}

func add(conf *cni.PluginConfig, args *skel.CmdArgs, log *slog.Logger) (string, []any, error) {
	if conf.PrevResult == nil {
		return "", nil, fmt.Errorf("CNI configuration error: plugin type %s does not work without a previous result", version.CNI_PLUGIN_TYPE)
	}
	log.Debug("CNI previous result", "previous", conf.PrevResult)

	if conf.Kubernetes == nil || conf.Kubernetes.Kubeconfig == "" {
		return "", nil, fmt.Errorf("CNI Kubernetes config not provided")
	}

	// Pods that use gopher-cni need this annotation, which the webhook enforces. If the runtime
	// passed the annotations, the others can start without the API server.
	if conf.PodAnnotations != nil && conf.PodAnnotations[cni.AnnotationWGConfSecret] == "" {
		log.Debug("resource excluded from processing; no '" + cni.AnnotationWGConfSecret + "' annotation")
		return printPrevResult(conf, udslog.OutcomeSkipped, nil)
	}

	ctx, cancel := context.WithTimeout(context.Background(), apiTimeout)
	defer cancel()

	kubeClient, err := newKubeClient(conf.Kubernetes.Kubeconfig)
	if err != nil {
		return "", nil, fmt.Errorf("failed to create Kubernetes client: %w", err)
	}

	k8s, err := newKubeProviderFromCNI(ctx, args, kubeClient, log)
	if err != nil {
		return "", nil, fmt.Errorf("failed to create Kubernetes provider: %w", err)
	}

	rawWgConf, err := k8s.FetchRawWireguardConfig(ctx)
	if err != nil {
		return "", nil, fmt.Errorf("failed to fetch wireguard config: %w", err)
	}

	outcome := udslog.OutcomeSkipped
	var attrs []any

	// rawWgConf is nil if the resource was excluded
	if rawWgConf != nil {
		wgConfig, err := wireguard.ParseConfig(rawWgConf)
		if err != nil {
			return "", nil, fmt.Errorf("failed to unmarshal wireguard config: %w", err)
		}

		// Parse all WireGuard interface addresses for assignment to the interface
		var wgAddrs []*netlink.Addr
		for _, ipnet := range wgConfig.Addresses {
			addr, err := netlink.ParseAddr(ipnet.String())
			if err != nil {
				return "", nil, fmt.Errorf("failed to parse wireguard address: %w", err)
			}
			wgAddrs = append(wgAddrs, addr)
		}

		protectedNets := wgConfig.ProtectedNets()

		splitTunnelCIDRs, err := k8s.SplitTunnelCIDRs()
		if err != nil {
			return "", nil, fmt.Errorf("failed to parse split-tunnel CIDRs: %w", err)
		}

		switch k8s.CNIMode() {
		case cni.CNIModeHostOrigin:
			if err := setupViaHost(args.Netns, cni.InterfaceName, wgConfig.WGConfig, wgAddrs, protectedNets, splitTunnelCIDRs, wgConfig.MTU, log); err != nil {
				return "", nil, fmt.Errorf("failed to setup network (host-origin): %w", err)
			}
		case cni.CNIModePodOrigin:
			if err := setupViaContainer(args.Netns, cni.InterfaceName, wgConfig.WGConfig, wgAddrs, protectedNets, splitTunnelCIDRs, wgConfig.MTU, log); err != nil {
				return "", nil, fmt.Errorf("failed to setup network (pod-origin): %w", err)
			}
		default:
			return "", nil, fmt.Errorf("unknown CNI mode: %s", k8s.CNIMode())
		}
		outcome = udslog.OutcomeConfigured
		attrs = []any{"mode", k8s.CNIMode()}
	}

	return printPrevResult(conf, outcome, attrs)
}

// printPrevResult passes on the result of the previous plugin in the chain, as gopher-cni
// doesn't change it, and returns the given outcome.
func printPrevResult(conf *cni.PluginConfig, outcome string, attrs []any) (string, []any, error) {
	if err := cnitypes.PrintResult(conf.PrevResult, conf.CNIVersion); err != nil {
		return "", nil, fmt.Errorf("failed to print result: %w", err)
	}
	return outcome, attrs, nil
}
