package install

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
)

// Values must be written to the kubeconfig unchanged, not escaped.
func TestCreateKubeconfigFile_DoesNotEscapeValues(t *testing.T) {
	dir := t.TempDir()
	// Chosen so that the base64 encoding contains both '+' and '/'.
	ca := []byte("ab>ab?")
	require.Equal(t, "YWI+YWI/", base64.StdEncoding.EncodeToString(ca))
	caFile := filepath.Join(dir, "ca.crt")
	require.NoError(t, os.WriteFile(caFile, ca, 0o600))
	token := "a+b/c=<d>&'e"

	path, err := createKubeconfigFile(&Config{
		MountedHostDir:     dir,
		KubeconfigFilename: "kubeconfig",
		KubeconfigMode:     0o600,
		K8sServiceProtocol: "https",
		K8sServiceHost:     "10.96.0.1",
		K8sServicePort:     "443",
		K8sCAFile:          caFile,
	}, token)
	require.NoError(t, err)

	kc, err := clientcmd.LoadFromFile(path)
	require.NoError(t, err)
	assert.Equal(t, "https://10.96.0.1:443", kc.Clusters["local"].Server)
	assert.Equal(t, ca, kc.Clusters["local"].CertificateAuthorityData)
	assert.Equal(t, token, kc.AuthInfos["cni"].Token)
}
