package install

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/bartlettc22/gopher-cni/internal/cni"
	"github.com/bartlettc22/gopher-cni/internal/version"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUninstallRemovesFromHostPaths verifies that Uninstall:
//   - removes the kubeconfig from the MountedHostDir-prefixed path
//   - removes the binary from the MountedHostDir-prefixed path
//   - strips the gopher-cni entry from the CNI conflist using the directory
//     path (not the config file path)
//
// This test would have caught both bugs fixed in install.go: passing the
// config file path to uninstallCNIConfig instead of the directory, and
// omitting MountedHostDir from the binary removal path.
func TestUninstallRemovesFromHostPaths(t *testing.T) {
	hostRoot := t.TempDir()
	cniNetDir := "/etc/cni/net.d"
	cniBinDir := "/opt/cni/bin"

	require.NoError(t, os.MkdirAll(filepath.Join(hostRoot, cniNetDir), 0755))
	require.NoError(t, os.MkdirAll(filepath.Join(hostRoot, cniBinDir), 0755))

	// Write fake kubeconfig
	kubeconfigPath := filepath.Join(hostRoot, cniNetDir, "ZZZ-gopher-cni-kubeconfig")
	require.NoError(t, os.WriteFile(kubeconfigPath, []byte("kubeconfig"), 0600))

	// Write fake binary at the host-prefixed path
	binaryPath := filepath.Join(hostRoot, cniBinDir, cni.PluginBinaryName)
	require.NoError(t, os.WriteFile(binaryPath, []byte("binary"), 0755))

	// Write a CNI conflist that includes gopher-cni as a chained plugin
	conflistPath := filepath.Join(hostRoot, cniNetDir, "10-calico.conflist")
	conflist := map[string]any{
		"name":       "k8s-pod-network",
		"cniVersion": "0.3.1",
		"plugins": []any{
			map[string]any{"type": "calico"},
			map[string]any{"type": version.CNI_PLUGIN_TYPE, "logLevel": "info"},
		},
	}
	conflistBytes, err := json.Marshal(conflist)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(conflistPath, conflistBytes, 0644))

	installer := &Installer{
		cfg: &Config{
			MountedHostDir:     hostRoot,
			CNINetDir:          cniNetDir,
			CNIBinTargetDir:    cniBinDir,
			KubeconfigFilename: "ZZZ-gopher-cni-kubeconfig",
		},
		kubeconfigFilepath: kubeconfigPath,
		cniConfigFilepath:  conflistPath,
	}

	installer.Uninstall()

	assert.NoFileExists(t, kubeconfigPath, "kubeconfig must be removed from host-prefixed path")
	assert.NoFileExists(t, binaryPath, "binary must be removed from host-prefixed path")

	// gopher-cni must be stripped from the conflist; other plugins must remain
	raw, err := os.ReadFile(conflistPath)
	require.NoError(t, err)
	var updated map[string]any
	require.NoError(t, json.Unmarshal(raw, &updated))
	plugins, ok := updated["plugins"].([]any)
	require.True(t, ok, "plugins must still be a list")
	assert.Len(t, plugins, 1, "only the primary CNI plugin should remain")
	remaining := plugins[0].(map[string]any)
	assert.Equal(t, "calico", remaining["type"], "calico plugin must not be removed")
}

// TestUninstallKeepsPluginIfStillConfigured checks that the binary and kubeconfig are kept
// if the plugin can't be removed from the CNI config, since new pods would fail without them.
func TestUninstallKeepsPluginIfStillConfigured(t *testing.T) {
	hostRoot := t.TempDir()
	kubeconfigPath := filepath.Join(hostRoot, "kubeconfig")
	require.NoError(t, os.WriteFile(kubeconfigPath, []byte("kubeconfig"), 0o600))
	binaryPath := filepath.Join(hostRoot, cni.PluginBinaryName)
	require.NoError(t, os.WriteFile(binaryPath, []byte("binary"), 0o755))
	conflistPath := filepath.Join(hostRoot, "10-calico.conflist")
	require.NoError(t, os.WriteFile(conflistPath, []byte("not JSON"), 0o644))

	installer := &Installer{
		cfg:                &Config{MountedHostDir: hostRoot},
		kubeconfigFilepath: kubeconfigPath,
		cniConfigFilepath:  conflistPath,
	}

	installer.Uninstall()

	assert.FileExists(t, kubeconfigPath)
	assert.FileExists(t, binaryPath)
}

// TestUninstallAfterFailedInstall covers an install that failed before it reached the CNI
// config, on a node where an earlier installer may have been killed without cleaning up.
func TestUninstallAfterFailedInstall(t *testing.T) {
	const (
		withPlugin    = `{"name": "net", "cniVersion": "0.3.1", "plugins": [{"type": "calico"}, {"type": "` + version.CNI_PLUGIN_TYPE + `"}]}`
		withoutPlugin = `{"name": "net", "cniVersion": "0.3.1", "plugins": [{"type": "calico"}]}`
	)
	tests := []struct {
		name       string
		conflist   string // no file if empty
		want       string // expected contents; compared as JSON if wantJSON
		wantJSON   bool
		wantBinary bool
	}{
		{name: "removes a leftover entry", conflist: withPlugin, want: withoutPlugin, wantJSON: true},
		{name: "does not rewrite a config without an entry", conflist: withoutPlugin, want: withoutPlugin},
		{name: "no config"},
		{name: "keeps the binary if the config is unreadable", conflist: "not JSON", want: "not JSON", wantBinary: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hostRoot := t.TempDir()
			binaryPath := filepath.Join(hostRoot, "bin", cni.PluginBinaryName)
			conflistPath := filepath.Join(hostRoot, "net.d", "10-calico.conflist")
			require.NoError(t, os.Mkdir(filepath.Dir(binaryPath), 0o755))
			require.NoError(t, os.Mkdir(filepath.Dir(conflistPath), 0o755))
			require.NoError(t, os.WriteFile(binaryPath, []byte("binary"), 0o755))
			if tt.conflist != "" {
				require.NoError(t, os.WriteFile(conflistPath, []byte(tt.conflist), 0o644))
			}

			installer := &Installer{cfg: &Config{MountedHostDir: hostRoot, CNINetDir: "net.d", CNIBinTargetDir: "bin"}}
			installer.Uninstall()

			switch {
			case tt.conflist == "":
				assert.NoFileExists(t, conflistPath)
			case tt.wantJSON:
				assert.JSONEq(t, tt.want, readFile(t, conflistPath))
			default:
				assert.Equal(t, tt.want, readFile(t, conflistPath))
			}
			if tt.wantBinary {
				assert.FileExists(t, binaryPath)
			} else {
				assert.NoFileExists(t, binaryPath)
			}
		})
	}
}
