package billing_service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/stretchr/testify/require"
)

func verifyDirection1Headers(t *testing.T, r *http.Request, expectedPath, expectedKID string, secret []byte) []byte {
	t.Helper()
	rawBody, err := io.ReadAll(r.Body)
	require.NoError(t, err)

	if r.Method == http.MethodPost {
		require.Equal(t, "application/json", r.Header.Get("Content-Type"))
	}
	proto := r.Header.Get(HeaderProtocolVersion)
	kid := r.Header.Get(HeaderKeyID)
	ts := r.Header.Get(HeaderTimestamp)
	nonce := r.Header.Get(HeaderNonce)
	bodyDigest := r.Header.Get(HeaderBodySHA256)
	sig := r.Header.Get(HeaderSignature)

	require.Equal(t, billing_models.ContractVersionV1, proto)
	require.Equal(t, expectedKID, kid)
	require.NotEmpty(t, ts)
	require.GreaterOrEqual(t, len(nonce), 32)
	require.LessOrEqual(t, len(nonce), 128)
	require.Equal(t, strings.ToLower(nonce), nonce)

	sum := sha256.Sum256(rawBody)
	expectedDigest := hex.EncodeToString(sum[:])
	require.Equal(t, expectedDigest, bodyDigest)

	expectedSig := ComputeDirection1Signature(r.Method, expectedPath, kid, ts, nonce, bodyDigest, secret)
	require.True(t, hmac.Equal([]byte(expectedSig), []byte(sig)), "HMAC signature mismatch")
	return rawBody
}

func TestHTTPPaymentClient_AllEndpointsAndDirection1HMAC(t *testing.T) {
	const testKID = "cmd-v1"
	const testSecret = "super_secret_direction1_hmac_key_32bytes!"
	fixedTime := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := verifyDirection1Headers(t, r, r.URL.Path, testKID, []byte(testSecret))
		require.Equal(t, "1775044800", r.Header.Get(HeaderTimestamp))
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case EndpointPaymentCheckouts:
			var cmd billing_models.CheckoutCommand
			require.NoError(t, json.Unmarshal(body, &cmd))
			require.Equal(t, int64(101), cmd.CheckoutID)
			_ = json.NewEncoder(w).Encode(billing_models.CheckoutSession{
				Version:           billing_models.ContractVersionV1,
				Provider:          billing_models.ProviderMollie,
				ExternalSessionID: "sess_1",
				ExternalRefID:     "tr_1",
				RedirectURL:       "https://checkout.mollie.example/pay/1",
				Status:            "pending",
				ExpiresAtMs:       fixedTime.Add(30 * time.Minute).UnixMilli(),
			})

		case EndpointPaymentMandatesCancel:
			var cmd billing_models.CancelMandateCommand
			require.NoError(t, json.Unmarshal(body, &cmd))
			_ = json.NewEncoder(w).Encode(billing_models.CancelMandateResult{
				Version:            billing_models.ContractVersionV1,
				Provider:           cmd.Provider,
				ExternalMandateRef: cmd.ExternalMandateRef,
				Status:             billing_models.MandateStatusCancelled,
				CancelledAtMs:      fixedTime.UnixMilli(),
			})

		case EndpointPaymentRefunds:
			var cmd billing_models.RefundCommand
			require.NoError(t, json.Unmarshal(body, &cmd))
			_ = json.NewEncoder(w).Encode(billing_models.RefundResult{
				Version:           billing_models.ContractVersionV1,
				Provider:          cmd.Provider,
				ExternalRefundRef: "re_1",
				Status:            billing_models.PayStatusRefunded,
				RefundedAtMs:      fixedTime.UnixMilli(),
			})

		case EndpointPaymentStatus:
			var q billing_models.StatusQuery
			require.NoError(t, json.Unmarshal(body, &q))
			_ = json.NewEncoder(w).Encode(billing_models.StatusResult{
				Version:         billing_models.ContractVersionV1,
				Provider:        q.Provider,
				ResourceType:    q.ResourceType,
				ExternalRefID:   q.ExternalRefID,
				CanonicalStatus: billing_models.PayStatusSettled,
				AmountMinor:     999,
				Currency:        billing_models.CurrencyEUR,
				UpdatedAtMs:     fixedTime.UnixMilli(),
			})

		case EndpointPaymentProvidersHealth:
			require.Equal(t, http.MethodGet, r.Method)
			require.Empty(t, body)
			_ = json.NewEncoder(w).Encode(billing_models.ProvidersHealthResponse{
				Version:        billing_models.ContractVersionV1,
				ActiveProvider: billing_models.ProviderMollie,
				Providers:      map[string]string{"mollie": "healthy", "gocardless": "healthy"},
			})

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := NewHTTPPaymentClient(HTTPPaymentClientConfig{
		BaseURL:     srv.URL,
		ActiveKeyID: testKID,
		KeyRing:     map[string][]byte{testKID: []byte(testSecret)},
		Timeout:     5 * time.Second,
		NowFunc:     func() time.Time { return fixedTime },
	})
	require.NoError(t, err)

	ctx := context.Background()

	sess, err := client.CreateCheckout(ctx, billing_models.CheckoutCommand{
		Version:        billing_models.ContractVersionV1,
		IdempotencyKey: "idem-1",
		CheckoutID:     101,
		UserID:         7,
		Provider:       billing_models.ProviderMollie,
		Mode:           billing_models.ModeRecurring,
		PlanCode:       PlanCodePremiumMonthly,
		AmountMinor:    999,
		Currency:       billing_models.CurrencyEUR,
		CountryCode:    "FR",
		Description:    "Numan Premium",
		SuccessURL:     "https://numan.app/billing/success",
		CancelURL:      "https://numan.app/billing/cancel",
	})
	require.NoError(t, err)
	require.Equal(t, "sess_1", sess.ExternalSessionID)

	cancelRes, err := client.CancelMandate(ctx, billing_models.CancelMandateCommand{
		Version:            billing_models.ContractVersionV1,
		IdempotencyKey:     "idem-2",
		Provider:           billing_models.ProviderGoCardless,
		ExternalMandateRef: "MD123",
	})
	require.NoError(t, err)
	require.Equal(t, billing_models.MandateStatusCancelled, cancelRes.Status)

	refundRes, err := client.CreateRefund(ctx, billing_models.RefundCommand{
		Version:            billing_models.ContractVersionV1,
		IdempotencyKey:     "idem-3",
		Provider:           billing_models.ProviderMollie,
		ExternalPaymentRef: "tr_1",
		AmountMinor:        999,
		Currency:           billing_models.CurrencyEUR,
	})
	require.NoError(t, err)
	require.Equal(t, "re_1", refundRes.ExternalRefundRef)

	statusRes, err := client.QueryStatus(ctx, billing_models.StatusQuery{
		Version:       billing_models.ContractVersionV1,
		Provider:      billing_models.ProviderMollie,
		ResourceType:  billing_models.ResourcePayment,
		ExternalRefID: "tr_1",
	})
	require.NoError(t, err)
	require.Equal(t, billing_models.PayStatusSettled, statusRes.CanonicalStatus)

	healthRes, err := client.ProvidersHealth(ctx)
	require.NoError(t, err)
	require.Equal(t, billing_models.ProviderMollie, healthRes.ActiveProvider)
}

func TestHTTPPaymentClient_ErrorHandlingStrictJSONTimeoutAndSecretNonLeakage(t *testing.T) {
	const testKID = "cmd-v1"
	const testSecret = "top_secret_never_leak_hmac_key_0001!"

	t.Run("4xx_and_5xx_never_leak_secret", func(t *testing.T) {
		for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusInternalServerError} {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				verifyDirection1Headers(t, r, EndpointPaymentProvidersHealth, testKID, []byte(testSecret))
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"code":"BILLING_PAYMENT_GATEWAY_ERROR","message":"upstream secret detail"}`))
			}))
			client, err := NewHTTPPaymentClient(HTTPPaymentClientConfig{
				BaseURL:     srv.URL,
				ActiveKeyID: testKID,
				KeyRing:     map[string][]byte{testKID: []byte(testSecret)},
			})
			require.NoError(t, err)

			_, err = client.ProvidersHealth(context.Background())
			srv.Close()
			require.Equal(t, int32(1), hits.Load(), "httptest.Server handler must have been invoked")
			require.Error(t, err)
			require.NotContains(t, err.Error(), testSecret)
			appErr, ok := numan_error.AsAppError(err)
			require.True(t, ok)
			require.Equal(t, numan_error.CodeBillingPaymentGatewayError, appErr.Code)
			if status >= 500 || status == http.StatusUnauthorized {
				require.Equal(t, http.StatusBadGateway, appErr.HTTPStatus)
			} else {
				require.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
			}
		}
	})

	t.Run("rejects_unknown_json_fields", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"version":"v1","active_provider":"mollie","providers":{},"unexpected_field":true}`))
		}))
		defer srv.Close()

		client, err := NewHTTPPaymentClient(HTTPPaymentClientConfig{
			BaseURL:     srv.URL,
			ActiveKeyID: testKID,
			KeyRing:     map[string][]byte{testKID: []byte(testSecret)},
		})
		require.NoError(t, err)

		_, err = client.ProvidersHealth(context.Background())
		require.Equal(t, int32(1), hits.Load())
		require.Error(t, err)
		require.Contains(t, err.Error(), "Invalid JSON response")
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		require.Equal(t, numan_error.CodeBillingPaymentGatewayError, appErr.Code)
	})

	t.Run("rejects_oversized_response_body", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"version":"v1","active_provider":"` + strings.Repeat("a", 512) + `"}`))
		}))
		defer srv.Close()

		client, err := NewHTTPPaymentClient(HTTPPaymentClientConfig{
			BaseURL:              srv.URL,
			ActiveKeyID:          testKID,
			KeyRing:              map[string][]byte{testKID: []byte(testSecret)},
			MaxResponseBodyBytes: 128,
		})
		require.NoError(t, err)

		_, err = client.ProvidersHealth(context.Background())
		require.Equal(t, int32(1), hits.Load())
		require.Error(t, err)
		require.Contains(t, err.Error(), "exceeded maximum allowed size")
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		require.Equal(t, numan_error.CodeBillingPaymentGatewayError, appErr.Code)
	})

	t.Run("timeout_returns_gateway_error_without_secret", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			select {
			case <-time.After(200 * time.Millisecond):
			case <-r.Context().Done():
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		client, err := NewHTTPPaymentClient(HTTPPaymentClientConfig{
			BaseURL:     srv.URL,
			ActiveKeyID: testKID,
			KeyRing:     map[string][]byte{testKID: []byte(testSecret)},
			Timeout:     40 * time.Millisecond,
		})
		require.NoError(t, err)

		_, err = client.ProvidersHealth(context.Background())
		require.Equal(t, int32(1), hits.Load())
		require.Error(t, err)
		require.NotContains(t, err.Error(), testSecret)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		require.Equal(t, numan_error.CodeBillingPaymentGatewayError, appErr.Code)
	})

	t.Run("tls_custom_ca_trust", func(t *testing.T) {
		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			verifyDirection1Headers(t, r, r.URL.Path, testKID, []byte(testSecret))
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(billing_models.ProvidersHealthResponse{
				Version:        billing_models.ContractVersionV1,
				ActiveProvider: billing_models.ProviderMock,
				Providers:      map[string]string{"mock": "healthy"},
			})
		}))
		defer tlsSrv.Close()

		caPEM := pem.EncodeToMemory(&pem.Block{
			Type:  "CERTIFICATE",
			Bytes: tlsSrv.Certificate().Raw,
		})
		client, err := NewHTTPPaymentClient(HTTPPaymentClientConfig{
			BaseURL:     tlsSrv.URL,
			ActiveKeyID: testKID,
			KeyRing:     map[string][]byte{testKID: []byte(testSecret)},
			TLSCAPEM:    caPEM,
		})
		require.NoError(t, err)

		res, err := client.ProvidersHealth(context.Background())
		require.NoError(t, err)
		require.Equal(t, billing_models.ProviderMock, res.ActiveProvider)
	})

	t.Run("does_not_follow_http_redirects_ssrf_protection", func(t *testing.T) {
		var targetHits atomic.Int32
		targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer targetSrv.Close()

		redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, targetSrv.URL+"/steal", http.StatusFound)
		}))
		defer redirectSrv.Close()

		client, err := NewHTTPPaymentClient(HTTPPaymentClientConfig{
			BaseURL:     redirectSrv.URL,
			ActiveKeyID: testKID,
			KeyRing:     map[string][]byte{testKID: []byte(testSecret)},
		})
		require.NoError(t, err)

		_, err = client.ProvidersHealth(context.Background())
		require.Error(t, err)
		require.Equal(t, int32(0), targetHits.Load(), "payment client must never follow 3xx redirects")
	})
}

func TestParseHMACKeyRingAndFromEnv(t *testing.T) {
	ring, err := ParseHMACKeyRing("k1:0123456789abcdef,k2:fedcba9876543210:extra")
	require.NoError(t, err)
	require.Len(t, ring, 2)
	require.Equal(t, "0123456789abcdef", string(ring["k1"]))
	require.Equal(t, "fedcba9876543210:extra", string(ring["k2"]))

	// Reject short secret without leaking it in error message
	_, err = ParseHMACKeyRing("k1:shortsecret")
	require.Error(t, err)
	require.NotContains(t, err.Error(), "shortsecret")

	// Reject duplicate kid
	_, err = ParseHMACKeyRing("k1:0123456789abcdef,k1:abcdef0123456789")
	require.Error(t, err)

	// NewHTTPPaymentClientFromEnv roundtrip
	t.Setenv("PAYMENT_SERVICE_URL", "https://payment.internal.local")
	t.Setenv("PAYMENT_CMD_HMAC_ACTIVE_KEY_ID", "k1")
	t.Setenv("PAYMENT_CMD_HMAC_KEYS", "k1:0123456789abcdef0123456789abcdef")
	t.Setenv("PAYMENT_SERVICE_TIMEOUT_MS", "2500")
	t.Setenv("PAYMENT_SERVICE_TLS_CA_FILE", "")

	client, err := NewHTTPPaymentClientFromEnv()
	require.NoError(t, err)
	require.NotNil(t, client)
}
