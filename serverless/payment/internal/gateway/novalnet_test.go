package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/contract"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/iban"
)

func TestNovalnetAdapterEndToEndHTTPTest(t *testing.T) {
	hasher, _ := iban.NewHasher("test-pepper-at-least-16-bytes-long", "v1")
	apiKey := "nn_test_api_key_12345"
	expectedAccessKey := base64.StdEncoding.EncodeToString([]byte(apiKey))
	activeSec := "novalnet-webhook-secret-active-01"
	prevSec := "novalnet-webhook-secret-prev-0001"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(headerNovalnetAccessKey) != expectedAccessKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/seamless/payment":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": map[string]any{
					"status":       "SUCCESS",
					"status_code":  100,
					"redirect_url": "https://payport.novalnet.de/redirect/14123456789012345",
				},
				"transaction": map[string]any{
					"tid":    14123456789012345,
					"status": "PENDING",
				},
			})
		case "/transaction/refund":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result":      map[string]any{"status": "SUCCESS", "status_code": 100},
				"transaction": map[string]any{"tid": 14123456789012999, "status": "CONFIRMED"},
			})
		case "/transaction/details":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": map[string]any{"status": "SUCCESS", "status_code": 100},
				"transaction": map[string]any{
					"tid":      14123456789012345,
					"status":   "CONFIRMED",
					"amount":   1499,
					"currency": "EUR",
					"bank_details": map[string]string{
						"iban": "DE89 3704 0044 0532 0130 00",
					},
				},
			})
		case "/subscription/cancel":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": map[string]any{"status": "SUCCESS", "status_code": 100},
			})
		case "/merchant/details":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": map[string]any{"status": "SUCCESS", "status_code": 100},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	adapter, err := NewNovalnetAdapter(srv.URL, apiKey, "10004", activeSec, prevSec, srv.Client(), hasher)
	if err != nil {
		t.Fatalf("NewNovalnetAdapter: %v", err)
	}
	ctx := context.Background()

	sess, err := adapter.CreateCheckout(ctx, contract.CheckoutCommand{
		Version:        contract.ContractVersionV1,
		IdempotencyKey: "idem-nn-1",
		CheckoutID:     50,
		UserID:         88,
		Mode:           contract.ModeRecurring,
		PlanCode:       "plus_monthly",
		AmountMinor:    1499,
		Currency:       contract.CurrencyEUR,
		CountryCode:    "DE",
		CustomerEmail:  "bob@numan.app",
		Description:    "Numan Plus DE",
		SuccessURL:     "https://numan.app/ok",
		CancelURL:      "https://numan.app/cancel",
	})
	if err != nil || sess.ExternalRefID != "14123456789012345" {
		t.Fatalf("CreateCheckout: %+v err=%v", sess, err)
	}

	ps, err := adapter.QueryPaymentStatus(ctx, "14123456789012345")
	if err != nil || ps.CanonicalStatus != contract.StatusPaymentSettled || ps.BankCountryCode != "DE" || !strings.HasPrefix(ps.IBANHash, "v1:") {
		t.Fatalf("QueryPaymentStatus: %+v err=%v", ps, err)
	}
	rs, err := adapter.QueryRefundStatus(ctx, "14123456789012999", "14123456789012345")
	if err != nil || rs.CanonicalStatus != contract.StatusRefundSucceeded {
		t.Fatalf("QueryRefundStatus: %+v err=%v", rs, err)
	}

	if res, err := adapter.CreateRefund(ctx, contract.RefundCommand{
		Version:            contract.ContractVersionV1,
		IdempotencyKey:     "idem-nn-ref",
		Provider:           contract.ProviderNovalnet,
		ExternalPaymentRef: "14123456789012345",
		AmountMinor:        1499,
		Currency:           contract.CurrencyEUR,
	}); err != nil || res.ExternalRefundRef != "14123456789012999" {
		t.Fatalf("CreateRefund: %+v err=%v", res, err)
	}

	if res, err := adapter.CancelMandate(ctx, contract.CancelMandateCommand{
		Version:            contract.ContractVersionV1,
		IdempotencyKey:     "idem-nn-cancel",
		Provider:           contract.ProviderNovalnet,
		ExternalMandateRef: "14123456789012345",
	}); err != nil || res.Status != contract.EventMandateCancelled {
		t.Fatalf("CancelMandate: %+v err=%v", res, err)
	}

	if err := adapter.HealthCheck(ctx); err != nil {
		t.Fatalf("HealthCheck: %v", err)
	}

	// Webhook verification with Novalnet's documented SHA-256 checksum (active & previous secret) + IBAN hashing.
	whBody := []byte(`{
		"event": {"type": "PAYMENT", "tid": 14123456789012345},
		"result": {"status": "SUCCESS", "status_code": 100, "status_text": "Successful"},
		"transaction": {
			"tid": 14123456789012345,
			"status": "CONFIRMED",
			"amount": 1499,
			"currency": "EUR",
			"date": "2026-12-06 09:30:00",
			"bank_details": {"iban": "DE89 3704 0044 0532 0130 00"}
		}
	}`)
	tokenBase := "14123456789012345PAYMENTSUCCESS1499EUR"
	for _, secret := range []string{activeSec, prevSec} {
		hdr := make(http.Header)
		hdr.Set(headerNovalnetChecksum, ComputeNovalnetChecksum(tokenBase, secret))
		evts, err := adapter.VerifyAndParseWebhook(ctx, hdr, whBody)
		if err != nil || len(evts) != 1 {
			t.Fatalf("VerifyAndParseWebhook failed: len=%d err=%v", len(evts), err)
		}
		if evts[0].EventType != contract.EventPaymentSettled || evts[0].BankCountryCode != "DE" || !strings.HasPrefix(evts[0].IBANHash, "v1:") {
			t.Fatalf("unexpected novalnet event: %+v", evts[0])
		}
	}

	badHdr := make(http.Header)
	badHdr.Set(headerNovalnetChecksum, ComputeNovalnetChecksum(tokenBase, "wrong-secret-00000000000"))
	if _, err := adapter.VerifyAndParseWebhook(ctx, badHdr, whBody); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature, got %v", err)
	}

	// RENEWAL webhook preserves new renewal TID as ExternalRefID and parent_tid as ParentRefID.
	renewalBody := []byte(`{
		"event": {"type": "RENEWAL", "tid": 14123456789099999, "parent_tid": 14123456789012345},
		"result": {"status": "SUCCESS", "status_code": 100, "status_text": "Successful"},
		"transaction": {"tid": 14123456789099999, "status": "CONFIRMED", "amount": 1499, "currency": "EUR", "date": "2027-01-06 09:30:00"}
	}`)
	renewalToken := "14123456789099999RENEWALSUCCESS1499EUR"
	renHdr := make(http.Header)
	renHdr.Set(headerNovalnetChecksum, ComputeNovalnetChecksum(renewalToken, activeSec))
	renEvts, err := adapter.VerifyAndParseWebhook(ctx, renHdr, renewalBody)
	if err != nil || len(renEvts) != 1 {
		t.Fatalf("Novalnet RENEWAL webhook failed: evts=%+v err=%v", renEvts, err)
	}
	if renEvts[0].ExternalRefID != "14123456789099999" || renEvts[0].ParentRefID != "14123456789012345" || renEvts[0].EventType != contract.EventPaymentSettled {
		t.Fatalf("unexpected Novalnet RENEWAL correlation: %+v", renEvts[0])
	}
}
