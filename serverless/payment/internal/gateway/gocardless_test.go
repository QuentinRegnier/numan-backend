package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/contract"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/iban"
)

func TestGoCardlessAdapterEndToEndHTTPTest(t *testing.T) {
	hasher, _ := iban.NewHasher("test-pepper-at-least-16-bytes-long", "v1")
	activeSec := "gocardless-webhook-secret-active-1"
	prevSec := "gocardless-webhook-secret-prev-001"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer gc_test_token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get(headerGoCardlessVersion) != goCardlessAPIVersion {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/billing_requests":
			if r.Header.Get("Idempotency-Key") == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"billing_requests": map[string]any{
					"id":         "BRQ0001",
					"status":     "pending",
					"created_at": "2026-12-06T09:00:00Z",
					"links": map[string]string{
						"mandate_request": "MRQ0001",
						"payment_request": "PRQ0001",
					},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/billing_request_flows":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"billing_request_flows": map[string]any{
					"id":                "BRF0001",
					"authorisation_url": "https://pay.gocardless.com/billing/static/flow?id=BRF0001",
					"expires_at":        "2026-12-06T09:30:00Z",
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/mandates/MD0001/actions/cancel":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"mandates": map[string]any{"id": "MD0001", "status": "cancelled"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/refunds":
			var reqBody struct {
				Refunds struct {
					Amount                  int64 `json:"amount"`
					TotalAmountConfirmation int64 `json:"total_amount_confirmation"`
				} `json:"refunds"`
			}
			if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil || reqBody.Refunds.TotalAmountConfirmation != 999 {
				w.WriteHeader(http.StatusUnprocessableEntity)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"refunds": map[string]any{"id": "RF0001", "created_at": "2026-12-06T09:10:00Z"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/payments/PM0001":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"payments": map[string]any{
					"id":              "PM0001",
					"amount":          999,
					"amount_refunded": 0,
					"currency":        "EUR",
					"status":          "confirmed",
					"created_at":      "2026-12-06T09:05:00Z",
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/mandates/MD0001":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"mandates": map[string]any{
					"id":         "MD0001",
					"reference":  "RUM-GC-0001",
					"status":     "active",
					"created_at": "2026-12-06T09:01:00Z",
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/refunds/RF0001":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"refunds": map[string]any{
					"id":         "RF0001",
					"amount":     999,
					"currency":   "EUR",
					"status":     "paid",
					"created_at": "2026-12-06T09:11:00Z",
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/creditors":
			_, _ = w.Write([]byte(`{"creditors":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	adapter, err := NewGoCardlessAdapter(srv.URL, "gc_test_token", activeSec, prevSec, srv.Client(), hasher)
	if err != nil {
		t.Fatalf("NewGoCardlessAdapter: %v", err)
	}
	ctx := context.Background()

	sess, err := adapter.CreateCheckout(ctx, contract.CheckoutCommand{
		Version:        contract.ContractVersionV1,
		IdempotencyKey: "idem-gc-1",
		CheckoutID:     12,
		UserID:         34,
		Mode:           contract.ModeRecurring,
		PlanCode:       "plus_monthly",
		AmountMinor:    999,
		Currency:       contract.CurrencyEUR,
		CountryCode:    "FR",
		Description:    "Numan Plus",
		SuccessURL:     "https://numan.app/ok",
		CancelURL:      "https://numan.app/cancel",
	})
	if err != nil {
		t.Fatalf("CreateCheckout: %v", err)
	}
	if sess.ExternalSessionID != "BRF0001" || sess.ExternalRefID != "BRQ0001" {
		t.Fatalf("unexpected checkout session: %+v", sess)
	}

	if res, err := adapter.CancelMandate(ctx, contract.CancelMandateCommand{
		Version:            contract.ContractVersionV1,
		IdempotencyKey:     "idem-gc-cancel",
		Provider:           contract.ProviderGoCardless,
		ExternalMandateRef: "MD0001",
	}); err != nil || res.Status != contract.EventMandateCancelled {
		t.Fatalf("CancelMandate failed: %+v err=%v", res, err)
	}

	if res, err := adapter.CreateRefund(ctx, contract.RefundCommand{
		Version:            contract.ContractVersionV1,
		IdempotencyKey:     "idem-gc-refund",
		Provider:           contract.ProviderGoCardless,
		ExternalPaymentRef: "PM0001",
		AmountMinor:        999,
		Currency:           contract.CurrencyEUR,
	}); err != nil || res.ExternalRefundRef != "RF0001" {
		t.Fatalf("CreateRefund failed: %+v err=%v", res, err)
	}

	if ps, err := adapter.QueryPaymentStatus(ctx, "PM0001"); err != nil || ps.CanonicalStatus != contract.StatusPaymentSettled {
		t.Fatalf("QueryPaymentStatus failed: %+v err=%v", ps, err)
	}
	if ms, err := adapter.QueryMandateStatus(ctx, "MD0001"); err != nil || ms.CanonicalStatus != contract.StatusMandateActive || ms.MandateRUM != "RUM-GC-0001" {
		t.Fatalf("QueryMandateStatus failed: %+v err=%v", ms, err)
	}
	if rs, err := adapter.QueryRefundStatus(ctx, "RF0001", "PM0001"); err != nil || rs.CanonicalStatus != contract.StatusRefundSucceeded || rs.AmountMinor != 999 {
		t.Fatalf("QueryRefundStatus failed: %+v err=%v", rs, err)
	}
	if err := adapter.HealthCheck(ctx); err != nil {
		t.Fatalf("HealthCheck failed: %v", err)
	}

	// Webhook verification with active & previous secret + IBAN hashing + ISO 20022 SEPA R-code + refund resource.
	whBody := []byte(`{"events":[
		{"id":"EV001","created_at":"2026-12-06T09:15:00Z","resource_type":"mandates","action":"active","links":{"mandate":"MD0001"},"details":{"iban":"FR76 3000 6000 0112 3456 7890 189"},"resource_metadata":{"mandate_rum":"RUM-GC-0001"}},
		{"id":"EV002","created_at":"2026-12-06T09:16:00Z","resource_type":"payments","action":"failed","links":{"payment":"PM0001"},"details":{"reason_code":"AC04","amount":999,"currency":"EUR"}},
		{"id":"EV003","created_at":"2026-12-06T09:17:00Z","resource_type":"refunds","action":"paid","links":{"payment":"PM0001","refund":"RF0001"},"details":{"amount":400,"currency":"EUR"}}
	]}`)
	for _, secret := range []string{activeSec, prevSec} {
		hdr := make(http.Header)
		hdr.Set(headerGoCardlessWebhookSig, signHMACSHA256Hex(secret, whBody))
		evts, err := adapter.VerifyAndParseWebhook(ctx, hdr, whBody)
		if err != nil {
			t.Fatalf("VerifyAndParseWebhook: %v", err)
		}
		if len(evts) != 3 {
			t.Fatalf("expected 3 events, got %d", len(evts))
		}
		if evts[0].EventType != contract.EventMandateActive || evts[0].BankCountryCode != "FR" || !strings.HasPrefix(evts[0].IBANHash, "v1:") {
			t.Fatalf("unexpected mandate event: %+v", evts[0])
		}
		if evts[1].EventType != contract.EventPaymentFailedPermanent || evts[1].AmountMinor != 999 {
			t.Fatalf("expected ISO 20022 AC04 to map to failed_permanent, got: %+v", evts[1])
		}
		if evts[2].EventType != contract.EventPaymentRefunded || evts[2].ExternalRefID != "PM0001" || evts[2].ExternalRefundRef != "RF0001" || evts[2].AmountMinor != 400 {
			t.Fatalf("unexpected refund event: %+v", evts[2])
		}
	}

	badHdr := make(http.Header)
	badHdr.Set(headerGoCardlessWebhookSig, signHMACSHA256Hex("wrong-secret-00000000000", whBody))
	if _, err := adapter.VerifyAndParseWebhook(ctx, badHdr, whBody); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature, got %v", err)
	}
}
