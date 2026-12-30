package install

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bartlettc22/gopher-cni/internal/utils"
	"github.com/bartlettc22/gopher-cni/internal/version"
	"github.com/containernetworking/cni/libcni"
)

const (
	// cniConfigPollInterval is how often to check whether the main CNI config file exists
	cniConfigPollInterval = time.Second

	// cniConfigLogInterval is how often to log that it still doesn't
	cniConfigLogInterval = 30 * time.Second
)

// errNoCNIConfig means that there is no CNI config file that the plugin can be added to
// yet. The primary CNI may still write one.
var errNoCNIConfig = errors.New("no usable CNI config list")

func createCNIConfigFile(ctx context.Context, cfg *Config, kubeconfigFilepath string) (string, error) {
	hostKubeconfigFilePath := strings.TrimPrefix(kubeconfigFilepath, cfg.MountedHostDir)
	pluginConfigMap, err := getPluginConfigMap(cfg, hostKubeconfigFilePath)
	if err != nil {
		return "", err
	}

	return installCNIConfig(ctx, pluginConfigMap, filepath.Join(cfg.MountedHostDir, cfg.CNINetDir))
}

func installCNIConfig(ctx context.Context, pluginConfigMap map[string]any, CNINetDir string) (string, error) {

	cniConfigFilepath, existingCNIConfig, err := getCNIConfig(ctx, CNINetDir)
	if err != nil {
		return "", err
	}

	newCNIConfigMap, err := insertCNIPluginConfig(pluginConfigMap, existingCNIConfig)
	if err != nil {
		return "", fmt.Errorf("error inserting CNI plugin config into existing CNI config: %v", err)
	}

	if err = writeCNIConfigMap(cniConfigFilepath, newCNIConfigMap); err != nil {
		return "", err
	}

	return cniConfigFilepath, nil
}

// uninstallCNIConfig removes the gopher-cni plugin entry from the conflist at
// the given file path. The path must be the full path to the conflist file
// (not a directory), which is the value stored in Installer.cniConfigFilepath.
func uninstallCNIConfig(cniConfigFilepath string) error {
	configBytes, err := os.ReadFile(cniConfigFilepath)
	if err != nil {
		return fmt.Errorf("error reading CNI config file: %v", err)
	}

	var existingCNIConfig map[string]any
	if err := json.Unmarshal(configBytes, &existingCNIConfig); err != nil {
		return fmt.Errorf("error unmarshaling CNI config: %v", err)
	}

	newCNIConfigMap, err := removeCNIPluginConfig(existingCNIConfig)
	if err != nil {
		return err
	}

	return writeCNIConfigMap(cniConfigFilepath, newCNIConfigMap)
}

// getCNIConfig returns the path and contents of the main CNI config file. If there isn't
// one yet, it waits for it until ctx is cancelled.
// TODO: create a proper file watcher for this
func getCNIConfig(ctx context.Context, CNINetDir string) (string, map[string]any, error) {
	ticker := time.NewTicker(cniConfigPollInterval)
	defer ticker.Stop()

	var filename, lastReason string
	var lastLog time.Time
	for {
		var err error
		filename, err = getDefaultCNINetwork(CNINetDir)
		if err == nil {
			break
		}
		if !errors.Is(err, errNoCNIConfig) {
			return "", nil, err
		}

		if err.Error() != lastReason || time.Since(lastLog) >= cniConfigLogInterval {
			log.Warn("waiting for a CNI config file to add the plugin to", "reason", err)
			lastReason, lastLog = err.Error(), time.Now()
		}
		select {
		case <-ctx.Done():
			return "", nil, ctx.Err()
		case <-ticker.C:
		}
	}

	log.Info("CNI config file located", "path", filename)

	if !utils.FileExists(filename) {
		return "", nil, fmt.Errorf("CNI config file %s was removed during configuration", filename)
	}

	configBytes, err := os.ReadFile(filename)
	if err != nil {
		return "", nil, fmt.Errorf("error reading existing CNI config file: %v", err)
	}

	var configMap map[string]any
	err = json.Unmarshal(configBytes, &configMap)
	if err != nil {
		return "", nil, fmt.Errorf("error unmarshaling existing CNI config: %v", err)
	}

	return filename, configMap, nil
}

// getDefaultCNINetwork returns the path of the CNI config file that the container runtime
// uses, which is the first in the given directory. It returns errNoCNIConfig if there are
// no config files, or if the first one is not a config list.
func getDefaultCNINetwork(confDir string) (string, error) {

	files, err := libcni.ConfFiles(confDir, []string{".conf", ".conflist", ".json"})

	switch {
	case err != nil:
		return "", err
	case len(files) == 0:
		return "", fmt.Errorf("%w: there are none in %s", errNoCNIConfig, confDir)
	}

	// CRI should choose the first config file in the sorted list
	slices.Sort(files)
	defaultConfFile := files[0]

	if strings.HasSuffix(defaultConfFile, ".conflist") {

		confList, err := libcni.ConfListFromFile(defaultConfFile)
		if err != nil {
			return "", fmt.Errorf("error loading CNI config list %s: %v", defaultConfFile, err)
		}

		if len(confList.Plugins) == 0 {
			return "", fmt.Errorf("CNI config list %s has no networks; only config lists with networks are supported", defaultConfFile)
		}

		return defaultConfFile, nil
	}

	return "", fmt.Errorf("%w: the first one, %s, is not a .conflist file", errNoCNIConfig, defaultConfFile)
}

// insertCNIPluginConfig inserts the CNI plugin config into the existing CNI config
// Requires the existing CNI config to be in the format of a CNI configlist file
func insertCNIPluginConfig(pluginConfigMap, existingCNIConfig map[string]any) (map[string]any, error) {

	newMap, err := removeCNIPluginConfig(existingCNIConfig)
	if err != nil {
		return nil, err
	}

	plugins := newMap["plugins"].([]any)
	newMap["plugins"] = append(plugins, pluginConfigMap)

	return newMap, nil
}

func removeCNIPluginConfig(cniConfigMap map[string]any) (map[string]any, error) {

	newCNIConfigMap := cniConfigMap
	plugins, ok := newCNIConfigMap["plugins"].([]any)
	if !ok {
		return nil, fmt.Errorf("error reading plugin list from CNI config")
	}

	for i, rawPlugin := range plugins {
		plugin, ok := rawPlugin.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("error reading plugin from CNI config plugin list")
		}
		if plugin["type"] == version.CNI_PLUGIN_TYPE {
			plugins = append(plugins[:i], plugins[i+1:]...)
			break
		}
	}
	newCNIConfigMap["plugins"] = plugins

	return newCNIConfigMap, nil
}

func writeCNIConfigMap(cniConfigFilepath string, cfg map[string]any) error {
	cniConfig, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	cniConfig = append(cniConfig, "\n"...)

	log.Debug("new CNI config", "config", string(cniConfig))

	// Keep the permissions of the existing file, which may be stricter than the default
	perm := os.FileMode(0o644)
	if info, err := os.Stat(cniConfigFilepath); err == nil {
		perm = info.Mode().Perm()
	}
	if err = writeFileAtomic(cniConfigFilepath, bytes.NewReader(cniConfig), perm); err != nil {
		return fmt.Errorf("failed to write CNI config file %v: %w", cniConfigFilepath, err)
	}

	log.Info("wrote CNI config file", "path", cniConfigFilepath)
	return nil
}
