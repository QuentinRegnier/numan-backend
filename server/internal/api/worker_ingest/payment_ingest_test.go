package worker_ingest

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/watermark_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/watermark_ingest_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubPaymentProcessor struct {
	fn    func(ctx context.Context, evt billing_models.CanonicalWebhookEvent) (billing_models.WebhookIngestAck, error)
	calls atomic.Int64
}

func (s *stubPaymentProcessor) ProcessCanonicalWebhook(ctx context.Context, evt billing_models.CanonicalWebhookEvent) (billing_models.WebhookIngestAck, error) {
	s.calls.Add(1)
	if s.fn != nil {
		return s.fn(ctx, evt)
	}
	return billing_models.WebhookIngestAck{
		Version:   billing_models.ContractVersionV1,
		EventID:   evt.EventID,
		Provider:  evt.Provider,
		Status:    "processed",
		AppliedAt: time.Now().UTC().UnixMilli(),
	}, nil
}

func makeValidCanonicalWebhookBytes(t *testing.T, eventID string) []byte {
	t.Helper()
	evt := billing_models.CanonicalWebhookEvent{
		Version:         billing_models.ContractVersionV1,
		EventID:         eventID,
		Provider:        billing_models.ProviderGoCardless,
		ExternalRefID:   "PM001234567890",
		EventType:       billing_models.EventPaymentSettled,
		AmountMinor:     999,
		Currency:        billing_models.CurrencyEUR,
		BankCountryCode: "FR",
		OccurredAtMs:    time.Now().UTC().UnixMilli(),
	}
	b, err := json.Marshal(evt)
	require.NoError(t, err)
	return b
}

func makeSignedPaymentIngestRequest(t *testing.T, secret, kid, nonce string, ts int64, body []byte) *http.Request {
	t.Helper()
	sum := sha256.Sum256(body)
	digest := hex.EncodeToString(sum[:])
	tsStr := strconv.FormatInt(ts, 10)
	canonical := BuildPaymentCanonicalSignatureInput(http.MethodPost, PathPaymentWebhookIngest, kid, tsStr, nonce, digest)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(canonical))
	sig := hex.EncodeToString(mac.Sum(nil))

	req := httptest.NewRequest(http.MethodPost, PathPaymentWebhookIngest, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderProtocolVersion, billing_models.ContractVersionV1)
	req.Header.Set(HeaderKeyID, kid)
	req.Header.Set(HeaderTimestamp, tsStr)
	req.Header.Set(HeaderNonce, nonce)
	req.Header.Set(HeaderBodySHA256, digest)
	req.Header.Set(HeaderSignature, sig)
	return req
}

func TestLoadPaymentIngestKeysFromEnv_IsolationAndValidation(t *testing.T) {
	t.Setenv("WATERMARK_WORKER_INGEST_KEYS", "wm-k1:watermark-secret-should-never-be-reused-12345")
	t.Setenv("JWT_SECRET", "jwt-secret-should-never-be-reused-1234567890")
	t.Setenv("HMAC_SECRET", "hmac-secret-should-never-be-reused-1234567890")
	t.Setenv("PAYMENT_INGEST_HMAC_KEYS", "")

	empty := LoadPaymentIngestKeysFromEnv()
	assert.Empty(t, empty, "must NEVER reuse watermark, JWT, or API HMAC secrets")

	t.Setenv("PAYMENT_INGEST_HMAC_KEYS", "pay-v1:short,pay-v2:payment-ingest-secret-active-123456, pay-v3 : payment-ingest-secret-prev-12345678 , malformed")
	loaded := LoadPaymentIngestKeysFromEnv()
	require.Len(t, loaded, 2)
	assert.NotContains(t, loaded, "pay-v1", "secrets shorter than 16 bytes must be rejected")
	assert.Equal(t, []byte("payment-ingest-secret-active-123456"), loaded["pay-v2"])
	assert.Equal(t, []byte("payment-ingest-secret-prev-12345678"), loaded["pay-v3"])
}

func TestPaymentIngestServer_SecurityReplayLimitsAndErrors(t *testing.T) {
	_ = test.SetupTestRedis(t)

	const (
		activeKID    = "pay-k2"
		activeSecret = "direction2-active-hmac-secret-0123456789"
		prevKID      = "pay-k1"
		prevSecret   = "direction2-rotated-prev-secret-9876543210"
	)

	proc := &stubPaymentProcessor{}
	fixedNow := time.Now().UTC()
	srv := NewPaymentIngestServer(proc, map[string][]byte{
		activeKID: []byte(activeSecret),
		prevKID:   []byte(prevSecret),
	})
	srv.nowFn = func() time.Time { return fixedNow }
	mux := srv.Handler()
	now := fixedNow.Unix()
	validBody := makeValidCanonicalWebhookBytes(t, "evt_001")

	t.Run("ReadyzReturns200ForStandalonePaymentServer", func(t *testing.T) {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		assert.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("ValidSignedEventWithActiveKey_200", func(t *testing.T) {
		nonce := strings.Repeat("a", 32)
		req := makeSignedPaymentIngestRequest(t, activeSecret, activeKID, nonce, now, validBody)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)
		var ack billing_models.WebhookIngestAck
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &ack))
		assert.Equal(t, "evt_001", ack.EventID)
		assert.Equal(t, "processed", ack.Status)
		assert.Equal(t, billing_models.ProviderGoCardless, ack.Provider)
	})

	t.Run("RotatedPreviousKeyAlsoAccepted_200", func(t *testing.T) {
		nonce := strings.Repeat("b", 32)
		body := makeValidCanonicalWebhookBytes(t, "evt_002")
		req := makeSignedPaymentIngestRequest(t, prevSecret, prevKID, nonce, now, body)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("NonceReplayRejected_409", func(t *testing.T) {
		nonce := strings.Repeat("c", 32)
		req1 := makeSignedPaymentIngestRequest(t, activeSecret, activeKID, nonce, now, validBody)
		w1 := httptest.NewRecorder()
		mux.ServeHTTP(w1, req1)
		require.Equal(t, http.StatusOK, w1.Code)

		req2 := makeSignedPaymentIngestRequest(t, activeSecret, activeKID, nonce, now, validBody)
		w2 := httptest.NewRecorder()
		mux.ServeHTTP(w2, req2)
		require.Equal(t, http.StatusConflict, w2.Code)
		assert.Contains(t, w2.Body.String(), numan_error.CodeReplayDetected)
	})

	t.Run("UnknownKeyID_401", func(t *testing.T) {
		nonce := strings.Repeat("d", 32)
		req := makeSignedPaymentIngestRequest(t, activeSecret, "unknown-kid", nonce, now, validBody)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		require.Equal(t, http.StatusUnauthorized, w.Code)
		assert.Contains(t, w.Body.String(), numan_error.CodeBillingWebhookAuthFailed)
	})

	t.Run("BadSignature_401", func(t *testing.T) {
		nonce := strings.Repeat("e", 32)
		req := makeSignedPaymentIngestRequest(t, activeSecret, activeKID, nonce, now, validBody)
		req.Header.Set(HeaderSignature, strings.Repeat("0", 64))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		require.Equal(t, http.StatusUnauthorized, w.Code)
		assert.Contains(t, w.Body.String(), numan_error.CodeBillingWebhookAuthFailed)
	})

	t.Run("TamperedBodyDigest_401", func(t *testing.T) {
		nonce := strings.Repeat("f", 32)
		req := makeSignedPaymentIngestRequest(t, activeSecret, activeKID, nonce, now, validBody)
		tampered := makeValidCanonicalWebhookBytes(t, "evt_tampered")
		req.Body = ioNopCloser(tampered)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		require.Equal(t, http.StatusUnauthorized, w.Code)
		assert.Contains(t, w.Body.String(), numan_error.CodeBillingWebhookAuthFailed)
	})

	t.Run("ExpiredTimestamp_401", func(t *testing.T) {
		nonce := "11111111111111111111111111111111"
		reqPast := makeSignedPaymentIngestRequest(t, activeSecret, activeKID, nonce, now-61, validBody)
		wPast := httptest.NewRecorder()
		mux.ServeHTTP(wPast, reqPast)
		require.Equal(t, http.StatusUnauthorized, wPast.Code)
		assert.Contains(t, wPast.Body.String(), numan_error.CodeBillingWebhookAuthFailed)

		reqFuture := makeSignedPaymentIngestRequest(t, activeSecret, activeKID, "22222222222222222222222222222222", now+61, validBody)
		wFuture := httptest.NewRecorder()
		mux.ServeHTTP(wFuture, reqFuture)
		require.Equal(t, http.StatusUnauthorized, wFuture.Code)
	})

	t.Run("WrongProtocolVersion_401", func(t *testing.T) {
		nonce := "33333333333333333333333333333333"
		req := makeSignedPaymentIngestRequest(t, activeSecret, activeKID, nonce, now, validBody)
		req.Header.Set(HeaderProtocolVersion, "v2")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("NonJSONContentType_415", func(t *testing.T) {
		nonce := "44444444444444444444444444444444"
		req := makeSignedPaymentIngestRequest(t, activeSecret, activeKID, nonce, now, validBody)
		req.Header.Set("Content-Type", "text/plain")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		assert.Equal(t, http.StatusUnsupportedMediaType, w.Code)
	})

	t.Run("MethodNotAllowed_405", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, PathPaymentWebhookIngest, nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
	})

	t.Run("OversizedBody_413", func(t *testing.T) {
		huge := bytes.Repeat([]byte("a"), (256<<10)+1024)
		nonce := "55555555555555555555555555555555"
		req := makeSignedPaymentIngestRequest(t, activeSecret, activeKID, nonce, now, huge)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
	})

	t.Run("InvalidJSONOrUnknownField_400", func(t *testing.T) {
		unknownFieldBody := []byte(`{"version":"v1","event_id":"evt_x","provider":"mollie","external_ref_id":"tr_1","event_type":"payment.settled","occurred_at_ms":1700000000000,"evil":"x"}`)
		nonce := "66666666666666666666666666666666"
		req := makeSignedPaymentIngestRequest(t, activeSecret, activeKID, nonce, now, unknownFieldBody)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("TransientProcessorError_503WithoutLeakingInternalDetails", func(t *testing.T) {
		errProc := &stubPaymentProcessor{
			fn: func(ctx context.Context, evt billing_models.CanonicalWebhookEvent) (billing_models.WebhookIngestAck, error) {
				return billing_models.WebhookIngestAck{}, numan_error.New("pq: deadlock detected on billing.subscriptions secret=super-secret")
			},
		}
		errMux := NewPaymentIngestServer(errProc, map[string][]byte{activeKID: []byte(activeSecret)}).Handler()
		nonce := "77777777777777777777777777777777"
		req := makeSignedPaymentIngestRequest(t, activeSecret, activeKID, nonce, now, validBody)
		w := httptest.NewRecorder()
		errMux.ServeHTTP(w, req)

		require.Equal(t, http.StatusServiceUnavailable, w.Code)
		assert.NotContains(t, w.Body.String(), "deadlock")
		assert.NotContains(t, w.Body.String(), "super-secret")
	})

	t.Run("RedisOutageFailClosed_503", func(t *testing.T) {
		restore := test.DisableTestRedis(t)
		defer restore()

		nonce := "88888888888888888888888888888888"
		req := makeSignedPaymentIngestRequest(t, activeSecret, activeKID, nonce, now, validBody)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		require.Equal(t, http.StatusServiceUnavailable, w.Code)
		assert.Contains(t, w.Body.String(), numan_error.CodeCacheError)
	})
}

type bytesReadCloser struct {
	*bytes.Reader
}

func (bytesReadCloser) Close() error { return nil }

func ioNopCloser(b []byte) bytesReadCloser {
	return bytesReadCloser{Reader: bytes.NewReader(b)}
}

func TestWorkerIngestServer_WithPaymentIngest_CoexistenceAndKeySeparation(t *testing.T) {
	_ = test.SetupTestRedis(t)

	const (
		wmKID     = "wm-k1"
		wmSecret  = "dedicated-watermark-secret-01234567890"
		payKID    = "pay-k1"
		paySecret = "dedicated-payment-secret-09876543210"
	)

	wmRepo := newStubIngestRepo()
	wmSvc := watermark_ingest_service.NewService("fr-par", "worker-0", wmRepo)
	payProc := &stubPaymentProcessor{}

	srv := NewServer(wmSvc, map[string][]byte{wmKID: []byte(wmSecret)}).
		WithPaymentIngest(payProc, map[string][]byte{payKID: []byte(paySecret)})
	mux := srv.Handler()
	now := time.Now().UTC().Unix()

	// 1. Watermark route still works with watermark key.
	leaseBody, err := json.Marshal(watermark_models.AllocateLeaseInput{
		SchemaVersion: 1, RequestID: "req-coexist-1234", DatacenterID: "fr-par", BlockSize: 50,
	})
	require.NoError(t, err)
	wWM := httptest.NewRecorder()
	mux.ServeHTTP(wWM, makeSignedIngestRequest(t, PathIDLeases, wmSecret, wmKID, "fr-par", "nonce-coexist-00000001", now, leaseBody))
	require.Equal(t, http.StatusOK, wWM.Code)

	// 2. Payment route works with payment key.
	evtBody := makeValidCanonicalWebhookBytes(t, "evt_coexist_1")
	wPay := httptest.NewRecorder()
	mux.ServeHTTP(wPay, makeSignedPaymentIngestRequest(t, paySecret, payKID, "99999999999999999999999999999999", now, evtBody))
	require.Equal(t, http.StatusOK, wPay.Code)

	// 3. Watermark key MUST be rejected with 401 on payment route (strict key-ring isolation).
	wCross := httptest.NewRecorder()
	mux.ServeHTTP(wCross, makeSignedPaymentIngestRequest(t, wmSecret, wmKID, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", now, evtBody))
	require.Equal(t, http.StatusUnauthorized, wCross.Code)
	assert.Contains(t, wCross.Body.String(), numan_error.CodeBillingWebhookAuthFailed)
}
