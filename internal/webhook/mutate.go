package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/bartlettc22/gopher-cni/internal/cni"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
)

var (
	runtimeScheme = runtime.NewScheme()
	codecs        = serializer.NewCodecFactory(runtimeScheme)
	deserializer  = codecs.UniversalDeserializer()
	mutateLogger  = slog.With("component", "webhook-mutate")
)

// MutateHandler handles mutating admission webhook requests
type MutateHandler struct {
	Config *WebhookConfig
}

// NewMutateHandler creates a new mutate handler
func NewMutateHandler(config *WebhookConfig) *MutateHandler {
	return &MutateHandler{
		Config: config,
	}
}

// ServeHTTP implements the http.Handler interface
func (h *MutateHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	serveAdmission(w, r, mutateLogger, func(ctx context.Context, ar *admissionv1.AdmissionReview) *admissionv1.AdmissionResponse {
		response := h.mutate(ctx, ar)
		h.Config.Metrics.Observe("mutate", response)
		return response
	})
}

// mutate processes the admission review and returns a response
func (h *MutateHandler) mutate(ctx context.Context, ar *admissionv1.AdmissionReview) *admissionv1.AdmissionResponse {
	// Only mutate on CREATE. Injected containers, volumes and DNS settings are
	// immutable once the pod exists, and re-applying them on UPDATE would
	// conflict with what was injected at creation and deny the update.
	if ar.Request.Operation != admissionv1.Create {
		return &admissionv1.AdmissionResponse{Allowed: true}
	}

	pod, early := preparePod(ar.Request)
	if early != nil {
		return early
	}

	if pod.Annotations == nil || pod.Annotations[cni.AnnotationWGConfSecret] == "" {
		return &admissionv1.AdmissionResponse{
			Allowed: false,
			Result: &metav1.Status{
				Status:  "Failure",
				Message: fmt.Sprintf("missing required annotation: %s must specify a secret name", cni.AnnotationWGConfSecret),
				Code:    http.StatusUnprocessableEntity,
				Reason:  metav1.StatusReasonInvalid,
				Details: &metav1.StatusDetails{
					Causes: []metav1.StatusCause{{
						Type:    metav1.CauseTypeFieldValueRequired,
						Message: "must specify a secret name",
						Field:   cni.AnnotationWGConfSecret,
					}},
				},
			},
		}
	}

	patches, err := h.createPatches(ctx, pod)
	if invalid := (*ValidationError)(nil); errors.As(err, &invalid) {
		return invalidPodResponse([]ValidationError{*invalid})
	}
	if err != nil {
		return &admissionv1.AdmissionResponse{
			Allowed: false,
			Result: &metav1.Status{
				Status:  "Failure",
				Message: fmt.Sprintf("could not create patches: %v", err),
				Code:    http.StatusInternalServerError,
			},
		}
	}

	if len(patches) == 0 {
		return &admissionv1.AdmissionResponse{Allowed: true}
	}

	patchBytes, err := json.Marshal(patches)
	if err != nil {
		return &admissionv1.AdmissionResponse{
			Allowed: false,
			Result: &metav1.Status{
				Status:  "Failure",
				Message: fmt.Sprintf("could not marshal patches: %v", err),
				Code:    http.StatusInternalServerError,
			},
		}
	}

	patchType := admissionv1.PatchTypeJSONPatch
	return &admissionv1.AdmissionResponse{
		Allowed:   true,
		PatchType: &patchType,
		Patch:     patchBytes,
	}
}

// createPatches creates JSON patches for the pod
func (h *MutateHandler) createPatches(ctx context.Context, pod *corev1.Pod) ([]PatchOperation, error) {
	var patches []PatchOperation

	mutateLogger.Debug("mutating pod", "namespace", pod.Namespace, "name", pod.Name)

	initPatches, err := h.createInitContainerPatches(pod)
	if err != nil {
		return nil, fmt.Errorf("failed to create init container patches: %w", err)
	}
	patches = append(patches, initPatches...)

	dnsPatches, err := h.createDNSPatches(ctx, pod)
	if err != nil {
		return nil, fmt.Errorf("failed to create DNS patches: %w", err)
	}
	patches = append(patches, dnsPatches...)

	natPMPPatches, err := h.createNATPMPPatches(ctx, pod, volumesExist(pod, patches))
	if err != nil {
		return nil, fmt.Errorf("failed to create NAT-PMP patches: %w", err)
	}
	patches = append(patches, natPMPPatches...)

	return patches, nil
}

// volumesExist reports whether /spec/volumes exists once patches are applied,
// so a later patch knows whether to create the list or append to it.
func volumesExist(pod *corev1.Pod, patches []PatchOperation) bool {
	if len(pod.Spec.Volumes) > 0 {
		return true
	}
	for _, p := range patches {
		if p.Path == "/spec/volumes" {
			return true
		}
	}
	return false
}

// addVolumePatch returns a patch adding vol to the pod's volumes.
func addVolumePatch(vol corev1.Volume, exists bool) PatchOperation {
	if exists {
		return PatchOperation{Op: "add", Path: "/spec/volumes/-", Value: vol}
	}
	return PatchOperation{Op: "add", Path: "/spec/volumes", Value: []corev1.Volume{vol}}
}

// createInitContainerPatches creates patches for the validator init container
func (h *MutateHandler) createInitContainerPatches(pod *corev1.Pod) ([]PatchOperation, error) {
	if hasContainer(pod.Spec.InitContainers, InitContainerName) {
		return nil, nil
	}

	initContainer := h.Config.createInitContainer()

	if len(pod.Spec.InitContainers) == 0 {
		return []PatchOperation{{
			Op:    "add",
			Path:  "/spec/initContainers",
			Value: []corev1.Container{initContainer},
		}}, nil
	}
	return []PatchOperation{{
		Op:    "add",
		Path:  "/spec/initContainers/-",
		Value: initContainer,
	}}, nil
}
