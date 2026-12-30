package install

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/bartlettc22/gopher-cni/internal/cni"
	"github.com/bartlettc22/gopher-cni/internal/utils"
	"github.com/bartlettc22/gopher-cni/internal/version"
)

// CheckReady returns an error unless the CNI plugin is installed on the host, so that
// new pods on the node get it: its binary and kubeconfig exist, and it is listed in the
// CNI config that the container runtime uses. It checks the files rather than
// remembering that they were written, so it also notices if they are removed later.
func (in *Installer) CheckReady() error {
	binary := filepath.Join(in.cfg.MountedHostDir, in.cfg.CNIBinTargetDir, cni.PluginBinaryName)
	if !utils.FileExists(binary) {
		return fmt.Errorf("CNI plugin binary %s does not exist", binary)
	}

	confDir := filepath.Join(in.cfg.MountedHostDir, in.cfg.CNINetDir)
	kubeconfig := filepath.Join(confDir, in.cfg.KubeconfigFilename)
	if !utils.FileExists(kubeconfig) {
		return fmt.Errorf("kubeconfig %s does not exist", kubeconfig)
	}

	confFile, err := getDefaultCNINetwork(confDir)
	if err != nil {
		return err
	}
	found, err := cniConfigHasPlugin(confFile)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("CNI config list %s does not include %s", confFile, version.CNI_PLUGIN_TYPE)
	}
	return nil
}

// cniConfigHasPlugin reports whether the plugin is listed in the given CNI config list.
func cniConfigHasPlugin(confFile string) (bool, error) {
	data, err := os.ReadFile(confFile)
	if err != nil {
		return false, fmt.Errorf("error reading CNI config list: %w", err)
	}
	var conf struct {
		Plugins []struct {
			Type string `json:"type"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal(data, &conf); err != nil {
		return false, fmt.Errorf("error parsing CNI config list %s: %w", confFile, err)
	}
	for _, plugin := range conf.Plugins {
		if plugin.Type == version.CNI_PLUGIN_TYPE {
			return true, nil
		}
	}
	return false, nil
}
