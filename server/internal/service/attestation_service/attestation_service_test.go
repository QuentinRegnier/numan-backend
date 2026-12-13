package attestation_service

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mockAppAttest struct {
	err error
}

func (m *mockAppAttest) VerifyAttestation(_ context.Context, _, _, _ string) error {
	return m.err
}

type mockDeviceCheck struct {
	banned     bool
	queryErr   error
	markErr    error
	markedToks []string
}

func (m *mockDeviceCheck) QueryBannedBit(_ context.Context, _ string) (bool, error) {
	return m.banned, m.queryErr
}

func (m *mockDeviceCheck) MarkDeviceBanned(_ context.Context, tok string) error {
	m.markedToks = append(m.markedToks, tok)
	return m.markErr
}

type mockPlayIntegrity struct {
	verdict PlayIntegrityVerdict
	err     error
}

func (m *mockPlayIntegrity) VerifyIntegrity(_ context.Context, _ string) (PlayIntegrityVerdict, error) {
	return m.verdict, m.err
}

type mockWebTurnstile struct {
	err error
}

func (m *mockWebTurnstile) VerifyToken(_ context.Context, _, _ string) error {
	return m.err
}

func TestVerifySignupAttestation_EnforcementToggle(t *testing.T) {
	orig := variables.AttestationEnforcementEnabled
	t.Cleanup(func() { variables.AttestationEnforcementEnabled = orig })

	svc := NewService(&mockAppAttest{}, &mockDeviceCheck{}, &mockPlayIntegrity{})
	ctx := context.Background()

	t.Run("disabled_without_tokens_allows_signup", func(t *testing.T) {
		variables.AttestationEnforcementEnabled = false
		res, err := svc.VerifySignupAttestation(ctx, AttestationRequest{Platform: "ios"})
		require.NoError(t, err)
		assert.False(t, res.Verified)
		assert.Equal(t, "attestation_disabled", res.Reason)
	})

	t.Run("enabled_without_platform_rejected", func(t *testing.T) {
		variables.AttestationEnforcementEnabled = true
		_, err := svc.VerifySignupAttestation(ctx, AttestationRequest{})
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeDeviceAttestationFailed, appErr.Code)
	})
}

func TestVerifySignupAttestation_IOS(t *testing.T) {
	origEnf := variables.AttestationEnforcementEnabled
	t.Cleanup(func() { variables.AttestationEnforcementEnabled = origEnf })
	variables.AttestationEnforcementEnabled = true

	ctx := context.Background()

	t.Run("valid_app_attest_and_clean_devicecheck", func(t *testing.T) {
		dc := &mockDeviceCheck{banned: false}
		svc := NewService(&DefaultAppleAppAttestVerifier{}, dc, nil)

		validAttest := base64.StdEncoding.EncodeToString([]byte("cbor-attestation-payload-1234567890"))
		res, err := svc.VerifySignupAttestation(ctx, AttestationRequest{
			Platform:               "ios",
			AppAttestKeyID:         "key-id-1",
			AppAttestToken:         validAttest,
			DeviceCheckToken:       "dc-token-clean",
			FirebaseInstallationID: "fb-1",
		})
		require.NoError(t, err)
		assert.True(t, res.Verified)
		assert.Equal(t, "IOS_ATTESTED", res.IntegrityVerdict)
	})

	t.Run("devicecheck_banned_bit_blocks_signup", func(t *testing.T) {
		dc := &mockDeviceCheck{banned: true}
		svc := NewService(&mockAppAttest{}, dc, nil)

		res, err := svc.VerifySignupAttestation(ctx, AttestationRequest{
			Platform:         "ios",
			AppAttestKeyID:   "key-id-1",
			AppAttestToken:   "tok",
			DeviceCheckToken: "dc-token-banned",
		})
		require.Error(t, err)
		assert.True(t, res.DeviceBanned)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeUserBanned, appErr.Code)
	})

	t.Run("mark_ios_device_banned_delegates", func(t *testing.T) {
		dc := &mockDeviceCheck{}
		svc := NewService(&mockAppAttest{}, dc, nil)
		require.NoError(t, svc.MarkIOSDeviceBanned(ctx, "dc-token-to-ban"))
		assert.Equal(t, []string{"dc-token-to-ban"}, dc.markedToks)
	})
}

func TestVerifySignupAttestation_Android(t *testing.T) {
	origEnf := variables.AttestationEnforcementEnabled
	origStrong := variables.AttestationAndroidRequireStrong
	t.Cleanup(func() {
		variables.AttestationEnforcementEnabled = origEnf
		variables.AttestationAndroidRequireStrong = origStrong
	})
	variables.AttestationEnforcementEnabled = true
	ctx := context.Background()

	t.Run("meets_device_integrity_passes_default", func(t *testing.T) {
		variables.AttestationAndroidRequireStrong = false
		svc := NewService(nil, nil, &mockPlayIntegrity{
			verdict: PlayIntegrityVerdict{DeviceRecognitionVerdicts: []string{"MEETS_DEVICE_INTEGRITY"}},
		})
		res, err := svc.VerifySignupAttestation(ctx, AttestationRequest{
			Platform:           "android",
			PlayIntegrityToken: "jws-token",
		})
		require.NoError(t, err)
		assert.True(t, res.Verified)
		assert.Equal(t, "MEETS_DEVICE_INTEGRITY", res.IntegrityVerdict)
	})

	t.Run("meets_device_integrity_fails_when_strong_required", func(t *testing.T) {
		variables.AttestationAndroidRequireStrong = true
		svc := NewService(nil, nil, &mockPlayIntegrity{
			verdict: PlayIntegrityVerdict{DeviceRecognitionVerdicts: []string{"MEETS_DEVICE_INTEGRITY"}},
		})
		_, err := svc.VerifySignupAttestation(ctx, AttestationRequest{
			Platform:           "android",
			PlayIntegrityToken: "jws-token",
		})
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, numan_error.CodeDeviceAttestationFailed, appErr.Code)
	})

	t.Run("meets_strong_integrity_passes_strong_mode", func(t *testing.T) {
		variables.AttestationAndroidRequireStrong = true
		svc := NewService(nil, nil, &mockPlayIntegrity{
			verdict: PlayIntegrityVerdict{DeviceRecognitionVerdicts: []string{"MEETS_STRONG_INTEGRITY"}},
		})
		res, err := svc.VerifySignupAttestation(ctx, AttestationRequest{
			Platform:           "android",
			PlayIntegrityToken: "jws-token",
		})
		require.NoError(t, err)
		assert.True(t, res.Verified)
		assert.Equal(t, "MEETS_STRONG_INTEGRITY", res.IntegrityVerdict)
	})

	t.Run("basic_integrity_only_rejected", func(t *testing.T) {
		variables.AttestationAndroidRequireStrong = false
		svc := NewService(nil, nil, &mockPlayIntegrity{
			verdict: PlayIntegrityVerdict{DeviceRecognitionVerdicts: []string{"MEETS_BASIC_INTEGRITY"}},
		})
		_, err := svc.VerifySignupAttestation(ctx, AttestationRequest{
			Platform:           "android",
			PlayIntegrityToken: "jws-token",
		})
		require.Error(t, err)
	})
}

func TestHTTPAppleDeviceCheckAndGooglePlayIntegrity_RoundTrip(t *testing.T) {
	ctx := context.Background()

	t.Run("apple_devicecheck_http_query_and_update", func(t *testing.T) {
		privKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)

		var updatedBit0 bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Contains(t, r.Header.Get("Authorization"), "Bearer ")
			switch r.URL.Path {
			case "/v1/query_two_bits":
				w.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(w).Encode(appleDeviceCheckQueryResp{Bit0: updatedBit0, Bit1: false})
			case "/v1/update_two_bits":
				var body appleDeviceCheckUpdateReq
				require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				updatedBit0 = body.Bit0
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		cli := &HTTPAppleDeviceCheckClient{
			BaseURL:    srv.URL,
			TeamID:     "TEAM123",
			KeyID:      "KEY456",
			PrivateKey: privKey,
			HTTPClient: srv.Client(),
		}

		banned, err := cli.QueryBannedBit(ctx, "tok-1")
		require.NoError(t, err)
		assert.False(t, banned)

		require.NoError(t, cli.MarkDeviceBanned(ctx, "tok-1"))
		banned, err = cli.QueryBannedBit(ctx, "tok-1")
		require.NoError(t, err)
		assert.True(t, banned)
	})

	t.Run("google_play_integrity_http_decode", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/v1/com.numan.app:decodeIntegrityToken", r.URL.Path)
			assert.Equal(t, "Bearer oauth-token", r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"tokenPayloadExternal":{"requestDetails":{"requestPackageName":"com.numan.app"},"appIntegrity":{"appRecognitionVerdict":"PLAY_RECOGNIZED"},"deviceIntegrity":{"deviceRecognitionVerdict":["MEETS_DEVICE_INTEGRITY"]}}}`))
		}))
		defer srv.Close()

		verifier := &HTTPGooglePlayIntegrityVerifier{
			BaseURL:     srv.URL,
			PackageName: "com.numan.app",
			TokenProvider: func(_ context.Context) (string, error) {
				return "oauth-token", nil
			},
			HTTPClient: srv.Client(),
		}

		verdict, err := verifier.VerifyIntegrity(ctx, "jws-abc")
		require.NoError(t, err)
		assert.True(t, verdict.MeetsDeviceIntegrity())
		assert.False(t, verdict.MeetsStrongIntegrity())
		assert.Equal(t, "com.numan.app", verdict.PackageName)
	})

	t.Run("cloudflare_turnstile_http_siteverify", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPost, r.Method)
			require.NoError(t, r.ParseForm())
			assert.Equal(t, "turnstile-secret", r.Form.Get("secret"))
			assert.Equal(t, "cf-tok-valid", r.Form.Get("response"))
			assert.Equal(t, "198.51.100.1", r.Form.Get("remoteip"))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"success":true,"hostname":"numan.app"}`))
		}))
		defer srv.Close()

		verifier := &HTTPCloudflareTurnstileVerifier{
			VerifyURL:  srv.URL,
			SecretKey:  "turnstile-secret",
			HTTPClient: srv.Client(),
		}
		require.NoError(t, verifier.VerifyToken(ctx, "cf-tok-valid", "198.51.100.1"))
	})
}

func TestVerifySignupAttestation_WebTurnstile(t *testing.T) {
	origEnf := variables.AttestationEnforcementEnabled
	origReq := variables.AttestationRequireWebTurnstile
	t.Cleanup(func() {
		variables.AttestationEnforcementEnabled = origEnf
		variables.AttestationRequireWebTurnstile = origReq
	})
	variables.AttestationEnforcementEnabled = true
	variables.AttestationRequireWebTurnstile = true
	ctx := context.Background()

	t.Run("web_turnstile_verified_passes", func(t *testing.T) {
		svc := NewService(nil, nil, nil)
		svc.WebTurnstile = &mockWebTurnstile{}
		res, err := svc.VerifySignupAttestation(ctx, AttestationRequest{
			Platform:          "web",
			WebTurnstileToken: "cf-tok-123",
			RemoteIP:          "198.51.100.10",
		})
		require.NoError(t, err)
		assert.True(t, res.Verified)
		assert.Equal(t, "WEB_TURNSTILE_VERIFIED", res.IntegrityVerdict)
	})

	t.Run("web_turnstile_rejected_blocks_signup", func(t *testing.T) {
		svc := NewService(nil, nil, nil)
		svc.WebTurnstile = &mockWebTurnstile{
			err: numan_error.NewForbidden(numan_error.CodeDeviceAttestationFailed, "Refus Turnstile", nil),
		}
		_, err := svc.VerifySignupAttestation(ctx, AttestationRequest{
			Platform:          "web",
			WebTurnstileToken: "cf-tok-bad",
		})
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeDeviceAttestationFailed, appErr.Code)
	})
}
