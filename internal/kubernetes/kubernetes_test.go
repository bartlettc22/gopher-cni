package kubernetes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func newTestClient(t *testing.T, handler http.HandlerFunc) *KubeClient {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	clientset, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	require.NoError(t, err)
	return &KubeClient{client: clientset}
}

func TestListPodsOnNode(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/pods", r.URL.Path)
		assert.Equal(t, "spec.nodeName=node-1", r.URL.Query().Get("fieldSelector"))
		assert.Equal(t, "a=b", r.URL.Query().Get("labelSelector"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"PodList","apiVersion":"v1","items":[{"metadata":{"name":"app"}}]}`))
	})
	pods, err := client.ListPodsOnNode(context.Background(), "node-1", "a=b")
	require.NoError(t, err)
	require.Len(t, pods, 1)
	assert.Equal(t, "app", pods[0].Name)
}

// The eviction must only apply to the exact pod that was inspected, not to a
// newer pod with the same name (as StatefulSets create) or one that has recovered.
func TestEvictPod(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/namespaces/ns/pods/app/eviction", r.URL.Path)
		var eviction policyv1.Eviction
		if assert.NoError(t, json.NewDecoder(r.Body).Decode(&eviction)) &&
			assert.NotNil(t, eviction.DeleteOptions) && assert.NotNil(t, eviction.DeleteOptions.Preconditions) {
			assert.Equal(t, "uid-1", string(*eviction.DeleteOptions.Preconditions.UID))
			assert.Equal(t, "42", *eviction.DeleteOptions.Preconditions.ResourceVersion)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Success"}`))
	})
	require.NoError(t, client.EvictPod(context.Background(), &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "app", UID: "uid-1", ResourceVersion: "42"},
	}))
}
