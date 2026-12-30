package install

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/bartlettc22/gopher-cni/internal/cni"
	"github.com/bartlettc22/gopher-cni/internal/kubernetes"
	"github.com/bartlettc22/gopher-cni/internal/logging"
	"github.com/bartlettc22/gopher-cni/internal/utils"
)

var (
	log = logging.New()
)

type Installer struct {
	cfg                *Config
	saToken            string
	kubeconfigFilepath string
	cniConfigFilepath  string
}

// NewInstaller returns an instance of Installer with the given config
func NewInstaller(cfg *Config) *Installer {

	// Default to standard Kubernetes environment variables
	if cfg.K8sServiceHost == "" {
		cfg.K8sServiceHost = os.Getenv("KUBERNETES_SERVICE_HOST")
	}

	// Default to standard Kubernetes environment variables
	if cfg.K8sServicePort == "" {
		cfg.K8sServicePort = os.Getenv("KUBERNETES_SERVICE_PORT")
	}

	if cfg.K8sServiceProtocol == "" {
		cfg.K8sServiceProtocol = "https"
	}

	if cfg.KubeconfigFilename == "" {
		cfg.KubeconfigFilename = "ZZZ-gopher-cni-kubeconfig"
	}

	if cfg.KubeconfigMode == 0 {
		cfg.KubeconfigMode = 0o600
	}

	if cfg.MountedHostDir == "" {
		cfg.MountedHostDir = "/host"
	}

	if cfg.LogLevel == "" {
		cfg.LogLevel = "info"
	}

	return &Installer{
		cfg: cfg,
	}
}

func (in *Installer) Install(ctx context.Context) *logging.Error {

	var err error
	log = logging.New("component", "cni-installer")

	// Cleanup on context cancellation or error
	defer in.Uninstall()

	log.Info("installing CNI plugin", "config", in.cfg)

	if err := copyPluginBinary(
		filepath.Join(in.cfg.CNIBinSourceDir, cni.PluginBinaryName), filepath.Join(in.cfg.MountedHostDir, in.cfg.CNIBinTargetDir)); err != nil {
		return log.StructuredError("failed to copy CNI plugin binary", "error", err)
	}

	if in.saToken, err = readServiceAccountToken(); err != nil {
		return log.StructuredError("error creating Kubernetes service account token", "error", err)
	}

	if in.kubeconfigFilepath, err = createKubeconfigFile(in.cfg, in.saToken); err != nil {
		return log.StructuredError("error creating kubeconfig file", "error", err)
	}

	if in.cniConfigFilepath, err = createCNIConfigFile(ctx, in.cfg, in.kubeconfigFilepath); err != nil {
		if ctx.Err() != nil {
			log.Info("context cancelled while waiting for a CNI config file, cleaning up")
			return nil
		}
		return log.StructuredError("error creating CNI config file", "error", err)
	}

	in.recoverPods(ctx, time.Now())

	// Wait for context cancellation
	// Uninstall will be triggered by the defer statement above
	<-ctx.Done()
	log.Info("context cancelled, cleaning up")

	return nil
}

// recoverPods recreates pods that missed the CNI plugin, until ctx is cancelled.
// If that isn't possible, it logs why and returns; the plugin works without it.
func (in *Installer) recoverPods(ctx context.Context, installedAt time.Time) {
	if !in.cfg.RecoverPods {
		log.Info("recovery of pods started before the CNI plugin was installed is disabled")
		return
	}
	if in.cfg.NodeName == "" {
		log.Warn("NODE_NAME is not set; pods started before the CNI plugin was installed will not be recovered")
		return
	}
	client, err := kubernetes.NewInClusterClient()
	if err != nil {
		log.Error("pods started before the CNI plugin was installed will not be recovered", "error", err)
		return
	}
	newPodRecoverer(client, in.cfg.NodeName, installedAt).run(ctx)
}

// Uninstall uninstalls the CNI plugin and associated configs from the host node.
// Should be idempotent, and safe to call even if the plugin is not installed.
// As the uninstall should happen on termination, a best effort attempt is made to clean up any remaining resources
// and output any errors to the log.
func (in *Installer) Uninstall() {
	log.Info("uninstalling CNI plugin")

	if err := in.removeFromCNIConfig(); err != nil {
		// While the plugin is in the CNI config, the container runtime runs it for every
		// new pod on the node. Without its binary and kubeconfig, those pods can't start.
		log.Error("error removing CNI plugin config from CNI config file; keeping the plugin's binary and kubeconfig", "error", err)
		return
	}

	if len(in.kubeconfigFilepath) > 0 && utils.FileExists(in.kubeconfigFilepath) {
		log.Info("removing CNI kubeconfig file", "path", in.kubeconfigFilepath)
		if err := os.Remove(in.kubeconfigFilepath); err != nil {
			log.Error("error removing kubeconfig", "error", err)
		}
	}

	if cniBin := filepath.Join(in.cfg.MountedHostDir, in.cfg.CNIBinTargetDir, cni.PluginBinaryName); utils.FileExists(cniBin) {
		log.Info("removing binary", "path", cniBin)
		if err := os.Remove(cniBin); err != nil {
			log.Error("error removing binary", "error", err)
		}
	}

	log.Info("uninstalled")
}

// removeFromCNIConfig removes the plugin from the CNI config file that it was added to. If
// this installer didn't get that far, it removes the plugin from the config file that the
// container runtime uses, where an installer that was killed may have left it.
func (in *Installer) removeFromCNIConfig() error {
	path := in.cniConfigFilepath
	if path == "" {
		var err error
		path, err = getDefaultCNINetwork(filepath.Join(in.cfg.MountedHostDir, in.cfg.CNINetDir))
		if errors.Is(err, errNoCNIConfig) {
			return nil
		}
		if err != nil {
			return err
		}
		// Don't rewrite the primary CNI's file if there is nothing to remove
		if found, err := cniConfigHasPlugin(path); err != nil || !found {
			return err
		}
	} else if !utils.FileExists(path) {
		return nil
	}

	log.Info("removing CNI plugin config from CNI config file", "path", path)
	return uninstallCNIConfig(path)
}
