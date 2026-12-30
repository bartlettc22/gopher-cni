package cmd

import (
	"fmt"
	"log/slog"
	"net"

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
var setupViaHost func(string, string, *wgtypes.Config, []*netlink.Addr, []*net.IPNet, []*net.IPNet, *slog.Logger) error = setupWGViaHost
var setupViaContainer func(string, string, *wgtypes.Config, []*netlink.Addr, []*net.IPNet, []*net.IPNet, *slog.Logger) error = setupWGViaContainer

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

	kubeClient, err := newKubeClient(conf.Kubernetes.Kubeconfig)
	if err != nil {
		return "", nil, fmt.Errorf("failed to create Kubernetes client: %w", err)
	}

	k8s, err := newKubeProviderFromCNI(conf.Kubernetes, args, kubeClient, log)
	if err != nil {
		return "", nil, fmt.Errorf("failed to create Kubernetes provider: %w", err)
	}

	rawWgConf, err := k8s.FetchRawWireguardConfig()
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
			if err := setupViaHost(args.Netns, cni.InterfaceName, wgConfig.WGConfig, wgAddrs, protectedNets, splitTunnelCIDRs, log); err != nil {
				return "", nil, fmt.Errorf("failed to setup network (host-origin): %w", err)
			}
		case cni.CNIModePodOrigin:
			if err := setupViaContainer(args.Netns, cni.InterfaceName, wgConfig.WGConfig, wgAddrs, protectedNets, splitTunnelCIDRs, log); err != nil {
				return "", nil, fmt.Errorf("failed to setup network (pod-origin): %w", err)
			}
		default:
			return "", nil, fmt.Errorf("unknown CNI mode: %s", k8s.CNIMode())
		}
		outcome = udslog.OutcomeConfigured
		attrs = []any{"mode", k8s.CNIMode()}
	}

	if err := cnitypes.PrintResult(conf.PrevResult, conf.CNIVersion); err != nil {
		return "", nil, fmt.Errorf("failed to print result: %w", err)
	}
	return outcome, attrs, nil
}
