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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
)

func newTestClient(t *testing.T, handler http.HandlerFunc) *KubeClient {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	client, err := newKubeClient(&rest.Config{Host: srv.URL})
	require.NoError(t, err)
	return client
}

func TestGet(t *testing.T) {
	responses := map[string]string{
		"/api/v1/namespaces/ns/pods/app":              `{"kind":"Pod","apiVersion":"v1","metadata":{"name":"app"}}`,
		"/api/v1/namespaces/ns/secrets/wg":            `{"kind":"Secret","apiVersion":"v1","data":{"wg.conf":"aGk="}}`,
		"/api/v1/namespaces/kube-system/services/dns": `{"kind":"Service","apiVersion":"v1","spec":{"clusterIP":"10.96.0.10"}}`,
	}
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		w.Header().Set("Content-Type", "application/json")
		body, ok := responses[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			body = `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`
		}
		_, _ = w.Write([]byte(body))
	})
	ctx := context.Background()

	pod, err := client.GetPod(ctx, "ns", "app")
	require.NoError(t, err)
	assert.Equal(t, "app", pod.Name)

	value, err := client.FetchSecretKey(ctx, "ns", "wg", "wg.conf")
	require.NoError(t, err)
	assert.Equal(t, "hi", string(value))

	ip, err := client.GetServiceClusterIP(ctx, "kube-system", "dns")
	require.NoError(t, err)
	assert.Equal(t, "10.96.0.10", ip)

	_, err = client.GetPod(ctx, "ns", "missing")
	assert.True(t, apierrors.IsNotFound(err), "got error: %v", err)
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
