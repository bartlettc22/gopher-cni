package webhook

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"

	"github.com/bartlettc22/gopher-cni/internal/cni"
	"github.com/bartlettc22/gopher-cni/internal/utils"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var (
	validateLogger = slog.With("component", "webhook-validate")
)

// ValidateHandler handles validating admission webhook requests
type ValidateHandler struct {
	Config *WebhookConfig
}

// NewValidateHandler creates a new validate handler
func NewValidateHandler(config *WebhookConfig) *ValidateHandler {
	return &ValidateHandler{
		Config: config,
	}
}

// ServeHTTP implements the http.Handler interface
func (h *ValidateHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	serveAdmission(w, r, validateLogger, func(ctx context.Context, ar *admissionv1.AdmissionReview) *admissionv1.AdmissionResponse {
		response := h.validate(ctx, ar)
		h.Config.Metrics.Observe("validate", response)
		return response
	})
}

// validate processes the admission review and returns a response
func (h *ValidateHandler) validate(ctx context.Context, ar *admissionv1.AdmissionReview) *admissionv1.AdmissionResponse {
	pod, early := preparePod(ar.Request)
	if early != nil {
		return early
	}

	validationErrors := h.validatePodSpec(&pod.Spec, pod.Annotations)
	splitNets, splitErrors := parseSplitTunnelCIDRs(pod.Annotations[cni.AnnotationSplitTunnelCIDRs])
	validationErrors = append(validationErrors, splitErrors...)

	configErrors, warnings, err := h.validateWGConfig(ctx, ar.Request.Operation, pod, splitNets)
	validationErrors = append(validationErrors, configErrors...)
	if len(validationErrors) > 0 {
		return invalidPodResponse(validationErrors)
	}
	if err != nil {
		return &admissionv1.AdmissionResponse{
			Allowed: false,
			Result: &metav1.Status{
				Status:  "Failure",
				Message: fmt.Sprintf("could not validate the WireGuard config: %v", err),
				Code:    http.StatusInternalServerError,
			},
		}
	}
	return &admissionv1.AdmissionResponse{Allowed: true, Warnings: warnings}
}

// invalidPodResponse denies a pod because of the given errors
func invalidPodResponse(validationErrors []ValidationError) *admissionv1.AdmissionResponse {
	causes := make([]metav1.StatusCause, len(validationErrors))
	errorMessages := make([]string, len(validationErrors))
	for i, ve := range validationErrors {
		errorMessages[i] = ve.Error()
		causes[i] = metav1.StatusCause{
			Type:    metav1.CauseTypeFieldValueInvalid,
			Message: ve.Message,
			Field:   ve.Field,
		}
	}
	return &admissionv1.AdmissionResponse{
		Allowed: false,
		Result: &metav1.Status{
			Status:  "Failure",
			Message: fmt.Sprintf("pod validation failed: %s", strings.Join(errorMessages, "; ")),
			Code:    http.StatusUnprocessableEntity,
			Reason:  metav1.StatusReasonInvalid,
			Details: &metav1.StatusDetails{
				Causes: causes,
			},
		},
	}
}

// validateWGConfig checks the pod's WireGuard config, and its split-tunnel CIDRs against that
// config. It returns an error if the config could not be read.
//
// When a pod is updated, the config is not required to exist or to be valid. The tunnel has
// already been set up, and changes such as removing a finalizer must still be possible.
func (h *ValidateHandler) validateWGConfig(ctx context.Context, operation admissionv1.Operation, pod *corev1.Pod, splitNets []*net.IPNet) (validationErrors []ValidationError, warnings []string, err error) {
	secretName := pod.Annotations[cni.AnnotationWGConfSecret]
	creating := operation == admissionv1.Create
	if secretName == "" || h.Config.KubeClient == nil || (!creating && len(splitNets) == 0) {
		return nil, nil, nil
	}

	wgConfig, err := h.Config.fetchWGConfig(ctx, pod.Namespace, secretName)
	if err != nil && !creating {
		validateLogger.Debug("could not read the wireguard config; skipping overlap validation", "error", err)
		return nil, nil, nil
	}
	if invalid := (*ValidationError)(nil); errors.As(err, &invalid) {
		return []ValidationError{*invalid}, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}

	if creating {
		var problems []string
		problems, warnings = checkWGConfig(wgConfig, pod.Annotations[cni.AnnotationCNIMode])
		for _, problem := range problems {
			validationErrors = append(validationErrors, ValidationError{
				Field:   cni.AnnotationWGConfSecret,
				Message: fmt.Sprintf("the WireGuard config in secret %q can't work: %s", secretName, problem),
			})
		}
		for i, warning := range warnings {
			warnings[i] = fmt.Sprintf("gopher-cni: WireGuard config in secret %q: %s", secretName, warning)
		}
	}
	overlapAllowed := pod.Annotations[cni.AnnotationSplitTunnelOverlap] == "allow"
	return append(validationErrors, validateSplitTunnelOverlap(splitNets, wgConfig.ProtectedNets(), overlapAllowed)...), warnings, nil
}

// validatePodSpec validates the pod specification and the annotations, except for those that
// depend on the WireGuard config
func (h *ValidateHandler) validatePodSpec(podSpec *corev1.PodSpec, annotations map[string]string) []ValidationError {
	var validationErrors []ValidationError

	validateLogger.Debug("validating pod spec")

	// Validate required annotation: wgconf-secret
	if annotations == nil || annotations[cni.AnnotationWGConfSecret] == "" {
		validationErrors = append(validationErrors, ValidationError{
			Field:   cni.AnnotationWGConfSecret,
			Message: "missing required annotation: " + cni.AnnotationWGConfSecret + " must specify a secret name",
		})
	}

	// Validate cni-mode annotation if present
	if cniMode, ok := annotations[cni.AnnotationCNIMode]; ok && cniMode != "" {
		if cniMode != cni.CNIModePodOrigin && cniMode != cni.CNIModeHostOrigin {
			validationErrors = append(validationErrors, ValidationError{
				Field:   cni.AnnotationCNIMode,
				Message: fmt.Sprintf("invalid value '%s': must be '%s' or '%s'", cniMode, cni.CNIModePodOrigin, cni.CNIModeHostOrigin),
			})
		}
	}

	// Validate split-tunnel-overlap annotation if present
	if overlap, ok := annotations[cni.AnnotationSplitTunnelOverlap]; ok && overlap != "" {
		if overlap != "allow" {
			validationErrors = append(validationErrors, ValidationError{
				Field:   cni.AnnotationSplitTunnelOverlap,
				Message: fmt.Sprintf("invalid value '%s': must be 'allow'", overlap),
			})
		}
	}

	// Validate nat-pmp annotations if present
	if natPMP, ok := annotations[cni.AnnotationNATPMP]; ok && natPMP != "true" && natPMP != "false" {
		validationErrors = append(validationErrors, ValidationError{
			Field:   cni.AnnotationNATPMP,
			Message: fmt.Sprintf("invalid value '%s': must be 'true' or 'false'", natPMP),
		})
	}
	if gateway := annotations[cni.AnnotationNATPMPGateway]; gateway != "" {
		if err := validateNATPMPGateway(gateway); err != nil {
			validationErrors = append(validationErrors, ValidationError{
				Field:   cni.AnnotationNATPMPGateway,
				Message: err.Error(),
			})
		}
	}

	// Validate host network mode
	if podSpec.HostNetwork {
		validationErrors = append(validationErrors, ValidationError{
			Field:   "spec.hostNetwork",
			Message: "hostNetwork mode is not supported with gopher-cni",
		})
	}

	return validationErrors
}

// parseSplitTunnelCIDRs parses the split-tunnel CIDRs from the annotation, using the same
// parser as the CNI plugin so that anything accepted here (CIDRs or bare IPs) is accepted
// there. Tokens are parsed one at a time so that every invalid entry is reported.
func parseSplitTunnelCIDRs(raw string) (nets []*net.IPNet, validationErrors []ValidationError) {
	for _, s := range strings.Split(raw, ",") {
		parsed, err := utils.ParseIPOrCIDRList(s)
		if err != nil {
			validationErrors = append(validationErrors, ValidationError{
				Field:   cni.AnnotationSplitTunnelCIDRs,
				Message: err.Error(),
			})
			continue
		}
		nets = append(nets, parsed...)
	}
	return nets, validationErrors
}

// validateSplitTunnelOverlap checks split-tunnel CIDRs against WireGuard addresses and DNS servers.
// Two-tier rules:
//   - Same or more specific than a protected net → always reject (explicit route would lose)
//   - Less specific but overlapping → reject unless split-tunnel-overlap=allow
func validateSplitTunnelOverlap(splitNets, protectedNets []*net.IPNet, overlapAllowed bool) []ValidationError {
	var validationErrors []ValidationError

	for _, split := range splitNets {
		splitOnes, _ := split.Mask.Size()
		for _, prot := range protectedNets {
			protOnes, _ := prot.Mask.Size()

			// Check for any overlap
			if !split.Contains(prot.IP) && !prot.Contains(split.IP) {
				continue
			}

			if splitOnes >= protOnes {
				// Same or more specific: explicit route via gcni0 would lose; always reject
				validationErrors = append(validationErrors, ValidationError{
					Field: cni.AnnotationSplitTunnelCIDRs,
					Message: fmt.Sprintf(
						"split-tunnel CIDR %s overlaps with protected net %s and is equally or more specific; traffic to %s would bypass WireGuard",
						split, prot, prot.IP,
					),
				})
			} else if !overlapAllowed {
				// Less specific: explicit route wins via longest-prefix-match, but reject by default
				validationErrors = append(validationErrors, ValidationError{
					Field: cni.AnnotationSplitTunnelCIDRs,
					Message: fmt.Sprintf(
						"split-tunnel CIDR %s overlaps with protected net %s; set %s=allow to permit this overlap",
						split, prot, cni.AnnotationSplitTunnelOverlap,
					),
				})
			}
		}
	}

	return validationErrors
}
