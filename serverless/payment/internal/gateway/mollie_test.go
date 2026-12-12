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

func TestMollieAdapterEndToEndHTTPTest(t *testing.T) {
	hasher, _ := iban.NewHasher("test-pepper-at-least-16-bytes-long", "v1")
	activeSec := "mollie-webhook-secret-active-0001"
	prevSec := "mollie-webhook-secret-prev-000001"
	rawIBAN := "NL91 ABNA 0417 1643 00"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test_mollie_key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/customers":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "cst_auto_77"})
		case r.Method == http.MethodPost && r.URL.Path == "/payments":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["sequenceType"] == "first" && body["customerId"] == nil {
				w.WriteHeader(http.StatusUnprocessableEntity)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":        "tr_WDqYK6vllg",
				"status":    "open",
				"amount":    map[string]string{"currency": "EUR", "value": "19.99"},
				"expiresAt": "2026-12-06T10:00:00Z",
				"_links": map[string]any{
					"checkout": map[string]string{"href": "https://www.mollie.com/checkout/select-method/WDqYK6vllg"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/payments/tr_WDqYK6vllg":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         "tr_WDqYK6vllg",
				"status":     "paid",
				"customerId": "cst_001",
				"mandateId":  "mdt_001",
				"amount":     map[string]string{"currency": "EUR", "value": "19.99"},
				"paidAt":     "2026-12-06T09:30:00Z",
				"details":    map[string]string{"consumerAccount": rawIBAN},
				"createdAt":  "2026-12-06T09:20:00Z",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/payments/tr_WDqYK6vllg/refunds/re_4qqhO89gsT":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":        "re_4qqhO89gsT",
				"status":    "refunded",
				"amount":    map[string]string{"currency": "EUR", "value": "5.00"},
				"createdAt": "2026-12-06T09:40:00Z",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/payments/tr_WDqYK6vllg/refunds":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":        "re_4qqhO89gsT",
				"status":    "pending",
				"createdAt": "2026-12-06T09:40:00Z",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/customers/cst_001/mandates":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":               "mdt_001",
				"status":           "valid",
				"mandateReference": "RUM-MOLLIE-01",
				"createdAt":        "2026-12-06T09:00:00Z",
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/customers/cst_001/mandates/mdt_001":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/methods":
			_, _ = w.Write([]byte(`{"count":1}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	adapter, err := NewMollieAdapter(srv.URL, "test_mollie_key", activeSec, prevSec, srv.Client(), hasher)
	if err != nil {
		t.Fatalf("NewMollieAdapter: %v", err)
	}
	ctx := context.Background()

	sess, err := adapter.CreateCheckout(ctx, contract.CheckoutCommand{
		Version:        contract.ContractVersionV1,
		IdempotencyKey: "idem-mollie-1",
		CheckoutID:     20,
		UserID:         77,
		Mode:           contract.ModeOneOff,
		PlanCode:       "pass_annual",
		AmountMinor:    1999,
		Currency:       contract.CurrencyEUR,
		CountryCode:    "NL",
		Description:    "Numan Annual",
		SuccessURL:     "https://numan.app/ok",
		CancelURL:      "https://numan.app/cancel",
	})
	if err != nil || sess.ExternalRefID != "tr_WDqYK6vllg" {
		t.Fatalf("CreateCheckout: %+v err=%v", sess, err)
	}

	// Recurring checkout auto-creates customerId for Mollie sequenceType=first.
	recSess, err := adapter.CreateCheckout(ctx, contract.CheckoutCommand{
		Version:        contract.ContractVersionV1,
		IdempotencyKey: "idem-mollie-rec-1",
		CheckoutID:     21,
		UserID:         77,
		Mode:           contract.ModeRecurring,
		PlanCode:       "plus_monthly",
		AmountMinor:    999,
		Currency:       contract.CurrencyEUR,
		CountryCode:    "NL",
		CustomerEmail:  "alice@numan.app",
		Description:    "Numan Plus Monthly",
		SuccessURL:     "https://numan.app/ok",
		CancelURL:      "https://numan.app/cancel",
	})
	if err != nil || recSess.ExternalRefID != "tr_WDqYK6vllg" {
		t.Fatalf("CreateCheckout recurring: %+v err=%v", recSess, err)
	}

	// Webhook intake: form body id=tr_xxx + dual X-Mollie-Signature + server-side GET /payments/{id}
	formBody := []byte("id=tr_WDqYK6vllg")
	for _, secret := range []string{activeSec, prevSec} {
		hdr := make(http.Header)
		hdr.Set(headerMollieSignature, "sha256="+signHMACSHA256Hex(secret, formBody))
		evts, err := adapter.VerifyAndParseWebhook(ctx, hdr, formBody)
		if err != nil || len(evts) != 1 {
			t.Fatalf("VerifyAndParseWebhook failed: len=%d err=%v", len(evts), err)
		}
		evt := evts[0]
		if evt.EventType != contract.EventPaymentSettled || evt.AmountMinor != 1999 || evt.BankCountryCode != "NL" || evt.MandateRefID != "cst_001:mdt_001" {
			t.Fatalf("unexpected mollie event: %+v", evt)
		}
		if !strings.HasPrefix(evt.IBANHash, "v1:") || strings.Contains(evt.IBANHash, "NL91") {
			t.Fatalf("IBAN must be hashed, never raw: %+v", evt)
		}
	}

	// Bad signature rejected when secretActive is configured.
	badHdr := make(http.Header)
	badHdr.Set(headerMollieSignature, signHMACSHA256Hex("wrong-secret-0000000000", formBody))
	if _, err := adapter.VerifyAndParseWebhook(ctx, badHdr, formBody); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature, got %v", err)
	}

	// Mandate create + cancel + refund + health check.
	mRes, err := adapter.CreateMandate(ctx, contract.MandateCommand{
		Version:        contract.ContractVersionV1,
		IdempotencyKey: "idem-mollie-md",
		UserID:         77,
		CustomerRef:    "cst_001",
		CountryCode:    "NL",
		Currency:       contract.CurrencyEUR,
		RawIBAN:        rawIBAN,
	})
	if err != nil || mRes.ExternalMandateRef != "cst_001:mdt_001" || mRes.BankCountryCode != "NL" {
		t.Fatalf("CreateMandate: %+v err=%v", mRes, err)
	}
	if _, err := adapter.CancelMandate(ctx, contract.CancelMandateCommand{
		Version:            contract.ContractVersionV1,
		IdempotencyKey:     "idem-mollie-cancel",
		Provider:           contract.ProviderMollie,
		ExternalMandateRef: "cst_001:mdt_001",
	}); err != nil {
		t.Fatalf("CancelMandate: %v", err)
	}
	if rRes, err := adapter.CreateRefund(ctx, contract.RefundCommand{
		Version:            contract.ContractVersionV1,
		IdempotencyKey:     "idem-mollie-ref",
		Provider:           contract.ProviderMollie,
		ExternalPaymentRef: "tr_WDqYK6vllg",
		AmountMinor:        500,
		Currency:           contract.CurrencyEUR,
	}); err != nil || rRes.ExternalRefundRef != "re_4qqhO89gsT" {
		t.Fatalf("CreateRefund: %+v err=%v", rRes, err)
	}
	if rs, err := adapter.QueryRefundStatus(ctx, "re_4qqhO89gsT", "tr_WDqYK6vllg"); err != nil || rs.CanonicalStatus != contract.StatusRefundSucceeded || rs.AmountMinor != 500 {
		t.Fatalf("QueryRefundStatus: %+v err=%v", rs, err)
	}
	if err := adapter.HealthCheck(ctx); err != nil {
		t.Fatalf("HealthCheck: %v", err)
	}
}
