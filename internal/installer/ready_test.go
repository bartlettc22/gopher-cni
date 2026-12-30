package install

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckReady(t *testing.T) {
	const (
		binary     = "opt/cni/bin/gopher-cni"
		kubeconfig = "etc/cni/net.d/ZZZ-gopher-cni-kubeconfig"
		conflist   = "etc/cni/net.d/10-calico.conflist"
		installed  = `{"name":"n","cniVersion":"1.0.0","plugins":[{"type":"calico"},{"type":"gopher-cni"}]}`
		without    = `{"name":"n","cniVersion":"1.0.0","plugins":[{"type":"calico"}]}`
	)
	for _, tt := range []struct {
		name    string
		files   map[string]string
		wantErr string
	}{
		{"installed", map[string]string{binary: "", kubeconfig: "", conflist: installed}, ""},
		{"nothing installed", nil, "binary"},
		{"no binary", map[string]string{kubeconfig: "", conflist: installed}, "binary"},
		{"no kubeconfig", map[string]string{binary: "", conflist: installed}, "kubeconfig"},
		{"no CNI config", map[string]string{binary: "", kubeconfig: ""}, "no usable CNI config list"},
		{"not a config list", map[string]string{binary: "", kubeconfig: "", "etc/cni/net.d/10-a.conf": "{}"}, "no usable CNI config list"},
		{"entry removed", map[string]string{binary: "", kubeconfig: "", conflist: without}, "does not include gopher-cni"},
		// The container runtime only uses the first config file.
		{"entry in another file", map[string]string{binary: "", kubeconfig: "", conflist: installed, "etc/cni/net.d/05-other.conflist": without}, "05-other.conflist does not include gopher-cni"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			host := t.TempDir()
			for path, content := range tt.files {
				path = filepath.Join(host, path)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
			}
			err := NewInstaller(&Config{
				MountedHostDir:  host,
				CNINetDir:       "/etc/cni/net.d",
				CNIBinTargetDir: "/opt/cni/bin",
			}).CheckReady()
			if tt.wantErr == "" {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, tt.wantErr)
			}
		})
	}
}
