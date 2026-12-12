package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/contract"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/iban"
)

func TestReviewRemediation_ParseDecimalToMinorUnitsOverflowAndDigits(t *testing.T) {
	if _, err := parseDecimalToMinorUnits("999999999999999999.99"); err == nil {
		t.Fatal("expected overflow error for huge decimal amount")
	}
	if _, err := parseDecimalToMinorUnits("+10.00"); err == nil {
		t.Fatal("expected error for leading plus sign")
	}
	if _, err := parseDecimalToMinorUnits("10.-5"); err == nil {
		t.Fatal("expected error for negative fractional part")
	}
	v, err := parseDecimalToMinorUnits("19.99")
	if err != nil || v != 1999 {
		t.Fatalf("got (%d, %v), want (1999, nil)", v, err)
	}
}

func TestReviewRemediation_GoCardlessMetadataIdempotencyCHFAndRefundBounce(t *testing.T) {
	// 1. Metadata cap at 3 keys.
	merged := mergeGoCardlessMetadata(map[string]string{"a": "1", "b": "2", "c": "3", "d": "4"}, map[string]string{"checkout_id": "99"})
	if len(merged) > 3 {
		t.Fatalf("GoCardless metadata must never exceed 3 keys, got %d: %+v", len(merged), merged)
	}
	if merged["checkout_id"] != "99" {
		t.Fatalf("priority metadata key checkout_id lost: %+v", merged)
	}

	// 2. Idempotency key bounded to 128 chars.
	longKey := strings.Repeat("x", 160)
	bounded := boundGoCardlessIdempotencyKey(longKey, "-br")
	if len(bounded) > 128 {
		t.Fatalf("bounded idempotency key length = %d, want <= 128", len(bounded))
	}

	// 3. Unsupported CHF currency rejected cleanly.
	if _, err := goCardlessSchemeForCurrencyStrict("CHF"); !errors.Is(err, ErrProviderRejected) {
		t.Fatalf("expected ErrProviderRejected for CHF, got %v", err)
	}

	// 4. refunds.funds_returned (bounced refund) MUST NOT emit EventPaymentRefunded.
	if evType, _, ok := mapGoCardlessWebhookEvent("refunds", "funds_returned", "", "", "", "PM1", "", "RF1"); ok || evType != "" {
		t.Fatalf("refunds.funds_returned must be ignored, got (%q, %v)", evType, ok)
	}
	if evType, _, ok := mapGoCardlessWebhookEvent("refunds", "refund_settled", "", "", "", "PM1", "", "RF1"); !ok || evType != contract.EventPaymentRefunded {
		t.Fatalf("refunds.refund_settled must emit EventPaymentRefunded, got (%q, %v)", evType, ok)
	}
	// 5. Permanent failure in details.cause (e.g. bank_account_closed) classifies as permanent.
	if evType, _, ok := mapGoCardlessWebhookEvent("payments", "failed", "", "bank_account_closed", "", "PM1", "", ""); !ok || evType != contract.EventPaymentFailedPermanent {
		t.Fatalf("expected EventPaymentFailedPermanent from cause, got (%q, %v)", evType, ok)
	}
}

func TestReviewRemediation_NovalnetWebhookSafetyGuards(t *testing.T) {
	hasher, _ := iban.NewHasher("test-pepper-at-least-16-bytes-long", "v1")
	secret := "novalnet-secret-active-00000001"
	nn, err := NewNovalnetAdapter("https://payport.novalnet.de/v2", "nn-api-key", "10004", secret, "", nil, hasher)
	if err != nil {
		t.Fatalf("NewNovalnetAdapter: %v", err)
	}

	buildBody := func(eventType, resultStatus, txStatus, eventTID, txTID string) []byte {
		checksum := ComputeNovalnetChecksum(eventTID+eventType+resultStatus+"1000EUR", secret)
		payload := map[string]any{
			"event": map[string]any{
				"type":     eventType,
				"checksum": checksum,
				"tid":      eventTID,
			},
			"result": map[string]any{
				"status":      resultStatus,
				"status_text": "test",
			},
			"transaction": map[string]any{
				"tid":      txTID,
				"status":   txStatus,
				"amount":   1000,
				"currency": "EUR",
			},
		}
		b, _ := json.Marshal(payload)
		return b
	}

	// 1. Mismatched event.tid vs transaction.tid rejected.
	if _, err := nn.VerifyAndParseWebhook(context.Background(), http.Header{}, buildBody("PAYMENT", "SUCCESS", "CONFIRMED", "111", "222")); !errors.Is(err, ErrInvalidWebhookPayload) {
		t.Fatalf("expected ErrInvalidWebhookPayload on tid mismatch, got %v", err)
	}

	// 2. PAYMENT with result.status=FAILURE must NOT map to payment.settled.
	evts, err := nn.VerifyAndParseWebhook(context.Background(), http.Header{}, buildBody("PAYMENT", "FAILURE", "CONFIRMED", "111", "111"))
	if err != nil || len(evts) != 1 {
		t.Fatalf("unexpected parse result: evts=%+v err=%v", evts, err)
	}
	if evts[0].EventType == contract.EventPaymentSettled {
		t.Fatalf("result.status=FAILURE must NEVER emit payment.settled")
	}

	// 3. PAYMENT with empty transaction.status must NEVER map to payment.settled (safely ignored).
	evts, err = nn.VerifyAndParseWebhook(context.Background(), http.Header{}, buildBody("PAYMENT", "SUCCESS", "", "111", "111"))
	if err != nil {
		t.Fatalf("unexpected error on empty tx.status: %v", err)
	}
	if len(evts) != 0 {
		t.Fatalf("empty transaction.status must be ignored (never payment.settled), got %+v", evts)
	}
}
