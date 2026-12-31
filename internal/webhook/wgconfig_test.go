package webhook

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/bartlettc22/gopher-cni/internal/cni"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
)

func TestValidateHandler_WireGuardConfig(t *testing.T) {
	valid := string(minimalWGConf)
	without := func(line string) string {
		require.Contains(t, valid, line)
		return strings.Replace(valid, line, "", 1)
	}
	const (
		privateKey = "PrivateKey = AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=\n"
		publicKey  = "PublicKey = AgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgI=\n"
		address    = "Address = 10.2.0.2/32\n"
		allowedIPs = "AllowedIPs = 0.0.0.0/0\n"
		endpoint   = "Endpoint = 1.2.3.4:51820\n"
		zeroKey    = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\n"
	)

	for _, tt := range []struct {
		name        string
		wgConf      string
		mode        string
		wantDenied  []string // parts of the message; the pod is allowed if empty
		wantWarning string
	}{
		{name: "valid", wgConf: valid},
		{name: "malformed", wgConf: "[Interface]\nPrivateKey\n", wantDenied: []string{`secret "wgsecret"`, "line 2: invalid format"}},
		{name: "empty", wgConf: "", wantDenied: []string{"no PrivateKey", "no IPv4 Address", "no [Peer]"}},
		{name: "no private key", wgConf: without(privateKey), wantDenied: []string{"no PrivateKey"}},
		{name: "private key of zeros", wgConf: strings.Replace(valid, privateKey, "PrivateKey = "+zeroKey, 1), wantDenied: []string{"no PrivateKey"}},
		{name: "no address", wgConf: without(address), wantDenied: []string{"no IPv4 Address"}},
		{name: "only an IPv6 address", wgConf: strings.Replace(valid, address, "Address = fd00::2/128\n", 1), wantDenied: []string{"no IPv4 Address"}},
		{name: "duplicate address", wgConf: strings.Replace(valid, address, address+address, 1), wantDenied: []string{"10.2.0.2/32 more than once"}},
		{name: "no peer", wgConf: valid[:strings.Index(valid, "[Peer]")], wantDenied: []string{"no [Peer]"}},
		{name: "no public key", wgConf: without(publicKey), wantDenied: []string{"[Peer] 1 has no PublicKey"}},
		{name: "IPv6 endpoint in the default mode", wgConf: strings.Replace(valid, endpoint, "Endpoint = [2001:db8::1]:51820\n", 1), wantDenied: []string{"IPv6 Endpoint 2001:db8::1"}},
		{name: "IPv6 endpoint in host-origin mode", wgConf: strings.Replace(valid, endpoint, "Endpoint = [2001:db8::1]:51820\n", 1), mode: cni.CNIModeHostOrigin},
		{name: "no allowed IPs", wgConf: without(allowedIPs), wantWarning: "[Peer] 1 has no AllowedIPs"},
		{name: "no endpoint", wgConf: without(endpoint), wantWarning: "no [Peer] has an Endpoint"},
		{name: "one of two peers has an endpoint", wgConf: valid + "[Peer]\n" + publicKey + allowedIPs},
	} {
		t.Run(tt.name, func(t *testing.T) {
			config := DefaultWebhookConfig()
			config.KubeClient = newWebhookMockClient("default", "wgsecret", map[string][]byte{cni.SecretKeyWGConf: []byte(tt.wgConf)})
			pod := tunnelDNSPod("default", "wgsecret")
			if tt.mode != "" {
				pod.Annotations[cni.AnnotationCNIMode] = tt.mode
			}
			review := createAdmissionReview(pod)
			response := NewValidateHandler(config).validate(t.Context(), review)

			if len(tt.wantDenied) > 0 {
				assertInvalid(t, response, tt.wantDenied...)
			} else {
				assert.True(t, response.Allowed, "response: %+v", response.Result)
				if tt.wantWarning == "" {
					assert.Empty(t, response.Warnings)
				} else {
					require.Len(t, response.Warnings, 1)
					assert.Contains(t, response.Warnings[0], tt.wantWarning)
				}
			}

			// A config that stopped being valid must not get in the way of a running pod
			review.Request.Operation = admissionv1.Update
			response = NewValidateHandler(config).validate(t.Context(), review)
			assert.True(t, response.Allowed, "update: %+v", response.Result)
			assert.Empty(t, response.Warnings)
		})
	}
}

// Both webhooks must agree on a config that can't be read
func TestHandlers_UnreadableWireGuardConfig(t *testing.T) {
	for _, tt := range []struct {
		name    string
		client  *webhookMockClient
		wantMsg string
		invalid bool // whether the user has to fix it
	}{
		{"no secret", &webhookMockClient{}, `secret "wgsecret" not found in namespace "default"`, true},
		{"no key", newWebhookMockClient("default", "wgsecret", nil), `secret "wgsecret" has no key "wg.conf"`, true},
		{"malformed", newWebhookMockClient("default", "wgsecret", map[string][]byte{cni.SecretKeyWGConf: []byte("[Interface]\nMTU = x\n")}), "line 2: invalid MTU", true},
		{"API server error", &webhookMockClient{err: errors.New("connection refused")}, "connection refused", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			config := DefaultWebhookConfig()
			config.KubeClient = tt.client
			pod := tunnelDNSPod("default", "wgsecret")
			pod.Annotations[cni.AnnotationSplitTunnelCIDRs] = "192.168.50.0/24"
			review := createAdmissionReview(pod)

			for name, response := range map[string]*admissionv1.AdmissionResponse{
				"mutate":   NewMutateHandler(config).mutate(t.Context(), review),
				"validate": NewValidateHandler(config).validate(t.Context(), review),
			} {
				t.Run(name, func(t *testing.T) {
					if tt.invalid {
						assertInvalid(t, response, tt.wantMsg)
						return
					}
					require.False(t, response.Allowed)
					assert.EqualValues(t, http.StatusInternalServerError, response.Result.Code)
					assert.Contains(t, response.Result.Message, tt.wantMsg)
				})
			}

			review.Request.Operation = admissionv1.Update
			assert.True(t, NewValidateHandler(config).validate(t.Context(), review).Allowed, "update")
		})
	}
}

func assertInvalid(t *testing.T, response *admissionv1.AdmissionResponse, wantMsgs ...string) {
	t.Helper()
	require.False(t, response.Allowed)
	assert.EqualValues(t, http.StatusUnprocessableEntity, response.Result.Code)
	for _, msg := range wantMsgs {
		assert.Contains(t, response.Result.Message, msg)
	}
	require.NotEmpty(t, response.Result.Details.Causes)
	for _, cause := range response.Result.Details.Causes {
		assert.Equal(t, cni.AnnotationWGConfSecret, cause.Field)
	}
}
