package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/auth"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/contract"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/gateway"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/iban"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/ingestclient"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/observability"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/registry"
)

type fakeForwarder struct {
	events []contract.CanonicalWebhookEvent
	err    error
}

func (f *fakeForwarder) ForwardEvent(_ context.Context, evt contract.CanonicalWebhookEvent) (contract.WebhookIngestAck, error) {
	if f.err != nil {
		return contract.WebhookIngestAck{}, f.err
	}
	f.events = append(f.events, evt)
	return contract.WebhookIngestAck{
		Version:   contract.ContractVersionV1,
		EventID:   evt.EventID,
		Provider:  evt.Provider,
		Status:    contract.AckStatusProcessed,
		AppliedAt: time.Now().UTC().UnixMilli(),
	}, nil
}

func signMockWebhook(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func setupTestServer(t *testing.T) (*PaymentServer, *gateway.MockGateway, *auth.Signer, *fakeForwarder, string) {
	t.Helper()
	hasher, _ := iban.NewHasher("test-pepper-at-least-16-bytes-long", "v1")
	mockWhSecret := "mock-webhook-secret-active-0001"
	mockGW, err := gateway.NewMockGateway(mockWhSecret, "mock-webhook-secret-prev-000001", hasher)
	if err != nil {
		t.Fatalf("NewMockGateway: %v", err)
	}
	reg, err := registry.NewGatewayRegistry(contract.ProviderMock, map[string]gateway.PaymentGateway{
		contract.ProviderMock: mockGW,
	})
	if err != nil {
		t.Fatalf("NewGatewayRegistry: %v", err)
	}

	cmdSecret := "cmd-secret-direction1-00000001"
	verifier, err := auth.NewVerifier(map[string]string{"cmd-k1": cmdSecret}, 60*time.Second, 1000)
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	signer, err := auth.NewSigner("cmd-k1", cmdSecret)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	fwd := &fakeForwarder{}
	srv, err := New(Options{
		Registry:            reg,
		CmdVerifier:         verifier,
		IngestClient:        fwd,
		Logger:              observability.NewLogger(&bytes.Buffer{}, "error"),
		Metrics:             observability.NewMetrics(),
		MaxCmdBodyBytes:     262144,
		MaxWebhookBodyBytes: 1048576,
		HealthTimeout:       2 * time.Second,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	return srv, mockGW, signer, fwd, mockWhSecret
}

func TestHealthzReadyzAndShutdown(t *testing.T) {
	srv, mockGW, _, _, _ := setupTestServer(t)
	h := srv.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/healthz = %d, want 200", rec.Code)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/readyz = %d, want 200", rec.Code)
	}

	// Upstream PSP outage must NOT mark local /readyz 503 (prevents cascading unready & rollout deadlock),
	// while GET /internal/payment/v1/providers/health reports the upstream provider unhealthy.
	mockGW.SetHealthy(false)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/readyz during upstream PSP outage = %d, want 200 (local readiness)", rec.Code)
	}

	mockGW.SetHealthy(true)
	srv.MarkShuttingDown()
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz when shutting down = %d, want 503", rec.Code)
	}
}

func TestInternalCommandEndpointsEndToEnd(t *testing.T) {
	srv, _, signer, _, _ := setupTestServer(t)
	h := srv.Handler()

	doSigned := func(method, path string, payload any) *httptest.ResponseRecorder {
		var body []byte
		if payload != nil {
			body, _ = json.Marshal(payload)
		}
		req := httptest.NewRequest(method, "http://numan-payment:8080"+path, bytes.NewReader(body))
		if err := signer.SignRequest(req, body); err != nil {
			t.Fatalf("SignRequest: %v", err)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Unauthenticated request must fail with 401.
	unauthReq := httptest.NewRequest(http.MethodPost, "/internal/payment/v1/checkouts", bytes.NewReader([]byte(`{}`)))
	unauthReq.Header.Set("Content-Type", "application/json")
	unauthRec := httptest.NewRecorder()
	h.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated command, got %d", unauthRec.Code)
	}

	// 1. Create checkout.
	rec := doSigned(http.MethodPost, "/internal/payment/v1/checkouts", contract.CheckoutCommand{
		Version:        contract.ContractVersionV1,
		IdempotencyKey: "idem-srv-1",
		CheckoutID:     101,
		UserID:         202,
		Mode:           contract.ModeRecurring,
		PlanCode:       "plus_monthly",
		AmountMinor:    999,
		Currency:       contract.CurrencyEUR,
		CountryCode:    "FR",
		Description:    "Numan Plus",
		SuccessURL:     "https://numan.app/ok",
		CancelURL:      "https://numan.app/cancel",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("create checkout = %d (%s)", rec.Code, rec.Body.String())
	}
	var sess contract.CheckoutSession
	if err := json.Unmarshal(rec.Body.Bytes(), &sess); err != nil || sess.ExternalRefID == "" {
		t.Fatalf("invalid CheckoutSession: %v (%s)", err, rec.Body.String())
	}

	// 2. Query status.
	rec = doSigned(http.MethodPost, "/internal/payment/v1/status", contract.StatusQuery{
		Version:       contract.ContractVersionV1,
		Provider:      contract.ProviderMock,
		ResourceType:  contract.ResourcePayment,
		ExternalRefID: sess.ExternalRefID,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status query = %d (%s)", rec.Code, rec.Body.String())
	}

	// 3. Cancel mandate.
	rec = doSigned(http.MethodPost, "/internal/payment/v1/mandates/cancel", contract.CancelMandateCommand{
		Version:            contract.ContractVersionV1,
		IdempotencyKey:     "idem-srv-cancel",
		Provider:           contract.ProviderMock,
		ExternalMandateRef: sess.MandateID,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel mandate = %d (%s)", rec.Code, rec.Body.String())
	}

	// 4. Refund.
	rec = doSigned(http.MethodPost, "/internal/payment/v1/refunds", contract.RefundCommand{
		Version:            contract.ContractVersionV1,
		IdempotencyKey:     "idem-srv-refund",
		Provider:           contract.ProviderMock,
		ExternalPaymentRef: sess.ExternalRefID,
		AmountMinor:        500,
		Currency:           contract.CurrencyEUR,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("refund = %d (%s)", rec.Code, rec.Body.String())
	}

	// 4b. Recurring charge against a fresh active mandate via POST /internal/payment/v1/charges.
	recChk2 := doSigned(http.MethodPost, "/internal/payment/v1/checkouts", contract.CheckoutCommand{
		Version:        contract.ContractVersionV1,
		IdempotencyKey: "idem-srv-2",
		CheckoutID:     102,
		UserID:         203,
		Mode:           contract.ModeRecurring,
		PlanCode:       "plus_monthly",
		AmountMinor:    499,
		Currency:       contract.CurrencyEUR,
		CountryCode:    "FR",
		Description:    "Numan Plus Renewal Base",
		SuccessURL:     "https://numan.app/ok",
		CancelURL:      "https://numan.app/cancel",
	})
	if recChk2.Code != http.StatusOK {
		t.Fatalf("create checkout 2 = %d (%s)", recChk2.Code, recChk2.Body.String())
	}
	var sess2 contract.CheckoutSession
	_ = json.Unmarshal(recChk2.Body.Bytes(), &sess2)
	recCharge := doSigned(http.MethodPost, "/internal/payment/v1/charges", contract.RecurringChargeCommand{
		Version:            contract.ContractVersionV1,
		IdempotencyKey:     "renewal:99:1770000000000",
		Provider:           contract.ProviderMock,
		ExternalMandateRef: sess2.MandateID,
		SubscriptionID:     99,
		UserID:             203,
		AmountMinor:        499,
		Currency:           contract.CurrencyEUR,
		Description:        "Numan Plus Monthly Renewal",
	})
	if recCharge.Code != http.StatusOK {
		t.Fatalf("recurring charge = %d (%s)", recCharge.Code, recCharge.Body.String())
	}

	// 5. Providers health.
	rec = doSigned(http.MethodGet, "/internal/payment/v1/providers/health", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("providers health = %d (%s)", rec.Code, rec.Body.String())
	}
	var ph contract.ProvidersHealthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &ph); err != nil || ph.Providers[contract.ProviderMock] != "ok" {
		t.Fatalf("unexpected ProvidersHealthResponse: %+v", ph)
	}
}

func TestWebhookCommitBefore200And503OnTransientIngest(t *testing.T) {
	srv, _, _, fwd, mockWhSecret := setupTestServer(t)
	h := srv.Handler()

	whBody := []byte(`{"event_id":"ev_wh_1","external_ref_id":"mock_pay_1","event_type":"payment.settled","amount_minor":999,"currency":"EUR","raw_iban":"FR76 3000 6000 0112 3456 7890 189","occurred_at_ms":1770000000000}`)

	// 1. Both /webhooks/v1/mock and /webhooks/payment/mock work and commit before returning 200.
	for _, path := range []string{"/webhooks/v1/mock", "/webhooks/payment/mock"} {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(whBody))
		req.Header.Set(gateway.HeaderMockSignature, signMockWebhook(mockWhSecret, whBody))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s returned %d (%s), want 200", path, rec.Code, rec.Body.String())
		}
	}
	if len(fwd.events) != 2 || fwd.events[0].BankCountryCode != "FR" {
		t.Fatalf("expected 2 forwarded canonical events with FR bank country, got %+v", fwd.events)
	}

	// 2. Transient ingest error MUST return 503 so PSP retries without losing the event.
	fwd.err = errors.Join(ingestclient.ErrTransientIngest, errors.New("postgres unavailable"))
	req := httptest.NewRequest(http.MethodPost, "/webhooks/v1/mock", bytes.NewReader(whBody))
	req.Header.Set(gateway.HeaderMockSignature, signMockWebhook(mockWhSecret, whBody))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on transient ingest error, got %d", rec.Code)
	}

	// 3. Invalid webhook signature MUST return 401.
	fwd.err = nil
	req = httptest.NewRequest(http.MethodPost, "/webhooks/v1/mock", bytes.NewReader(whBody))
	req.Header.Set(gateway.HeaderMockSignature, signMockWebhook("wrong-secret-00000000000", whBody))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on invalid webhook signature, got %d", rec.Code)
	}
}
