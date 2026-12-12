package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/contract"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/iban"
)

func signHMACSHA256Hex(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestMockGatewayLifecycleAndWebhookRotation(t *testing.T) {
	hasher, err := iban.NewHasher("test-pepper-at-least-16-bytes-long", "v1")
	if err != nil {
		t.Fatalf("NewHasher: %v", err)
	}
	activeSec := "mock-webhook-secret-active-0001"
	prevSec := "mock-webhook-secret-prev-000001"
	gw, err := NewMockGateway(activeSec, prevSec, hasher)
	if err != nil {
		t.Fatalf("NewMockGateway: %v", err)
	}
	ctx := context.Background()

	// 1. Checkout (idempotent).
	cmd := contract.CheckoutCommand{
		Version:        contract.ContractVersionV1,
		IdempotencyKey: "idem-checkout-1",
		CheckoutID:     10,
		UserID:         99,
		Mode:           contract.ModeRecurring,
		PlanCode:       "plus_monthly",
		AmountMinor:    999,
		Currency:       contract.CurrencyEUR,
		CountryCode:    "FR",
		Description:    "Numan Plus",
		SuccessURL:     "https://numan.app/ok",
		CancelURL:      "https://numan.app/cancel",
	}
	sess1, err := gw.CreateCheckout(ctx, cmd)
	if err != nil {
		t.Fatalf("CreateCheckout: %v", err)
	}
	sess2, err := gw.CreateCheckout(ctx, cmd)
	if err != nil || sess1.ExternalSessionID != sess2.ExternalSessionID {
		t.Fatalf("expected idempotent replay, got %+v vs %+v", sess1, sess2)
	}

	// 2. Query payment & mandate status.
	ps, err := gw.QueryPaymentStatus(ctx, sess1.ExternalRefID)
	if err != nil || ps.CanonicalStatus != contract.StatusPaymentPending {
		t.Fatalf("QueryPaymentStatus: %+v err=%v", ps, err)
	}
	ms, err := gw.QueryMandateStatus(ctx, sess1.MandateID)
	if err != nil || ms.CanonicalStatus != contract.StatusMandatePending {
		t.Fatalf("QueryMandateStatus: %+v err=%v", ms, err)
	}

	// 3. CreateMandate hashes IBAN.
	mRes, err := gw.CreateMandate(ctx, contract.MandateCommand{
		Version:        contract.ContractVersionV1,
		IdempotencyKey: "idem-md-1",
		UserID:         99,
		CountryCode:    "FR",
		Currency:       contract.CurrencyEUR,
		RawIBAN:        "FR76 3000 6000 0112 3456 7890 189",
	})
	if err != nil {
		t.Fatalf("CreateMandate: %v", err)
	}
	if !strings.HasPrefix(mRes.IBANHash, "v1:") || mRes.BankCountryCode != "FR" {
		t.Fatalf("expected hashed FR IBAN, got %+v", mRes)
	}

	// 4. Cancel mandate + refund payment.
	cRes, err := gw.CancelMandate(ctx, contract.CancelMandateCommand{
		Version:            contract.ContractVersionV1,
		IdempotencyKey:     "idem-cancel-1",
		Provider:           contract.ProviderMock,
		ExternalMandateRef: mRes.ExternalMandateRef,
	})
	if err != nil || cRes.Status != contract.EventMandateCancelled {
		t.Fatalf("CancelMandate: %+v err=%v", cRes, err)
	}

	rRes, err := gw.CreateRefund(ctx, contract.RefundCommand{
		Version:            contract.ContractVersionV1,
		IdempotencyKey:     "idem-ref-1",
		Provider:           contract.ProviderMock,
		ExternalPaymentRef: sess1.ExternalRefID,
		AmountMinor:        500,
		Currency:           contract.CurrencyEUR,
	})
	if err != nil || rRes.Status != contract.StatusRefundSucceeded {
		t.Fatalf("CreateRefund: %+v err=%v", rRes, err)
	}
	rs, err := gw.QueryRefundStatus(ctx, rRes.ExternalRefundRef, sess1.ExternalRefID)
	if err != nil || rs.CanonicalStatus != contract.StatusRefundSucceeded || rs.AmountMinor != 500 {
		t.Fatalf("QueryRefundStatus: %+v err=%v", rs, err)
	}
	psPartial, err := gw.QueryPaymentStatus(ctx, sess1.ExternalRefID)
	if err != nil || psPartial.CanonicalStatus != contract.StatusPaymentPartiallyRefunded {
		t.Fatalf("expected partially_refunded after 500/999 refund, got %+v err=%v", psPartial, err)
	}

	// 5. Dual secret webhook verification + IBAN privacy.
	body := []byte(`{"event_id":"ev_mock_1","external_ref_id":"` + sess1.ExternalRefID + `","event_type":"payment.settled","amount_minor":999,"currency":"EUR","raw_iban":"DE89 3704 0044 0532 0130 00","occurred_at_ms":1770000000000}`)
	for _, secret := range []string{activeSec, prevSec} {
		hdr := make(http.Header)
		hdr.Set(HeaderMockSignature, signHMACSHA256Hex(secret, body))
		evts, err := gw.VerifyAndParseWebhook(ctx, hdr, body)
		if err != nil || len(evts) != 1 {
			t.Fatalf("VerifyAndParseWebhook with secret failed: len=%d err=%v", len(evts), err)
		}
		if evts[0].BankCountryCode != "DE" || !strings.HasPrefix(evts[0].IBANHash, "v1:") {
			t.Fatalf("expected DE IBAN hash, got %+v", evts[0])
		}
	}

	// Bad signature rejected.
	badHdr := make(http.Header)
	badHdr.Set(HeaderMockSignature, signHMACSHA256Hex("wrong-secret-00000000000", body))
	if _, err := gw.VerifyAndParseWebhook(ctx, badHdr, body); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature, got %v", err)
	}

	// Health toggle.
	gw.SetHealthy(false)
	if err := gw.HealthCheck(ctx); err == nil {
		t.Fatal("expected unhealthy error")
	}
	gw.SetHealthy(true)
	if err := gw.HealthCheck(ctx); err != nil {
		t.Fatalf("expected healthy, got %v", err)
	}
}
