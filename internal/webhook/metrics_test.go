package webhook

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bartlettc22/gopher-cni/internal/metrics"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// Each handler must count its responses, under its own name.
func TestAdmissionMetrics(t *testing.T) {
	registry := prometheus.NewRegistry()
	config := DefaultWebhookConfig()
	config.Metrics = metrics.NewAdmission(registry)
	// Has no wgconf-secret annotation, so both webhooks deny it
	review := reviewWithRequest("1")
	review.Request.Operation = admissionv1.Create
	review.Request.Kind = metav1.GroupVersionKind{Version: "v1", Kind: "Pod"}
	review.Request.Object = runtime.RawExtension{Raw: []byte(`{"metadata":{"labels":{"gopher.cni/enabled":"true"}}}`)}
	allowed := reviewWithRequest("2")

	for _, handler := range []http.Handler{NewMutateHandler(config), NewValidateHandler(config)} {
		for _, ar := range []*admissionv1.AdmissionReview{review, allowed, allowed} {
			req := httptest.NewRequest(http.MethodPost, "/", admissionReviewBody(t, ar))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)
		}
	}

	families, err := registry.Gather()
	require.NoError(t, err)
	require.Len(t, families, 1)
	got := map[string]float64{}
	for _, m := range families[0].GetMetric() {
		// Labels are sorted by name: outcome, webhook
		got[m.GetLabel()[1].GetValue()+" "+m.GetLabel()[0].GetValue()] = m.GetCounter().GetValue()
	}
	assert.Equal(t, map[string]float64{
		"mutate allowed": 2, "mutate denied": 1, "validate allowed": 2, "validate denied": 1,
	}, got)
}
