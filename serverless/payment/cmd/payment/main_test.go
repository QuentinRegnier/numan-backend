package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/auth"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/config"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/contract"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/gateway"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/ingestclient"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/observability"
)

func TestBuildPaymentServerFullRoundTrip(t *testing.T) {
	ingestSecret := "ingest-secret-direction2-00001"
	cmdSecret := "cmd-secret-direction1-00000001"
	mockWhSecret := "mock-webhook-secret-active-0001"

	ingestVerifier, err := auth.NewVerifier(map[string]string{"ing-k1": ingestSecret}, 60*time.Second, 100)
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}

	var receivedEvt contract.CanonicalWebhookEvent
	fakeServerIngest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != ingestclient.IngestPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		if _, authErr := ingestVerifier.VerifyRequest(r, raw); authErr != nil {
			w.WriteHeader(authErr.HTTPStatus)
			return
		}
		if err := json.Unmarshal(raw, &receivedEvt); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(contract.WebhookIngestAck{
			Version:   contract.ContractVersionV1,
			EventID:   receivedEvt.EventID,
			Provider:  receivedEvt.Provider,
			Status:    contract.AckStatusProcessed,
			AppliedAt: time.Now().UTC().UnixMilli(),
		})
	}))
	defer fakeServerIngest.Close()

	env := map[string]string{
		"PORT":                              "8080",
		"METRICS_PORT":                      "9090",
		"LOG_LEVEL":                         "error",
		"PAYMENT_ACTIVE_PROVIDER":           "mock",
		"PAYMENT_PROVIDERS_ENABLED":         "mock",
		"MOCK_WEBHOOK_SECRET_ACTIVE":        mockWhSecret,
		"PAYMENT_INGEST_URL":                fakeServerIngest.URL,
		"PAYMENT_CMD_HMAC_KEYS":             "cmd-k1:" + cmdSecret,
		"PAYMENT_INGEST_HMAC_ACTIVE_KEY_ID": "ing-k1",
		"PAYMENT_INGEST_HMAC_KEYS":          "ing-k1:" + ingestSecret,
		"BILLING_IBAN_HASH_PEPPER":          "iban-hash-pepper-secret-0000001",
	}

	cfg, err := config.LoadFromLookup(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LoadFromLookup: %v", err)
	}

	paySrv, err := buildPaymentServer(cfg, observability.NewLogger(&bytes.Buffer{}, "error"), observability.NewMetrics())
	if err != nil {
		t.Fatalf("buildPaymentServer: %v", err)
	}

	// Send signed mock webhook -> numan-payment verifies -> hashes IBAN -> signs Direction-2 -> server/ ingest commits -> returns 200.
	whBody := []byte(`{"event_id":"ev_e2e_1","external_ref_id":"mock_pay_99","event_type":"payment.settled","amount_minor":1999,"currency":"EUR","raw_iban":"FR76 3000 6000 0112 3456 7890 189","occurred_at_ms":1770000000000}`)
	mac := hmac.New(sha256.New, []byte(mockWhSecret))
	_, _ = mac.Write(whBody)
	sig := hex.EncodeToString(mac.Sum(nil))

	req := httptest.NewRequest(http.MethodPost, "/webhooks/v1/mock", bytes.NewReader(whBody))
	req.Header.Set(gateway.HeaderMockSignature, sig)
	rec := httptest.NewRecorder()
	paySrv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("webhook round-trip = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	if receivedEvt.EventID != "ev_e2e_1" || receivedEvt.BankCountryCode != "FR" || receivedEvt.IBANHash == "" {
		t.Fatalf("unexpected forwarded event at server/ ingest: %+v", receivedEvt)
	}
}
