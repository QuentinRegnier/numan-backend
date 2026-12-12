package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/contract"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/iban"
)

func loadFixture(t *testing.T, provider, name string) []byte {
	t.Helper()
	_, currentFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("unable to locate test file path")
	}
	path := filepath.Join(filepath.Dir(currentFile), "..", "..", "tests", "fixtures", provider, name)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture %s/%s: %v", provider, name, err)
	}
	return raw
}

func newTestNoRedirectClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func TestGoCardlessAdapter_FixtureContractAndEdgeCases(t *testing.T) {
	hasher, err := iban.NewHasher("fixture-pepper-0123456789abcdef", "v1")
	if err != nil {
		t.Fatalf("NewHasher: %v", err)
	}

	brCreated := loadFixture(t, "gocardless", "billing_request_created.json")
	brFlowCreated := loadFixture(t, "gocardless", "billing_request_flow_created.json")
	payConfirmed := loadFixture(t, "gocardless", "payment_confirmed.json")
	payPending := loadFixture(t, "gocardless", "payment_pending.json")
	payFailed := loadFixture(t, "gocardless", "payment_failed.json")
	refundCreated := loadFixture(t, "gocardless", "refund_created.json")
	webhookEvents := loadFixture(t, "gocardless", "webhook_events.json")

	var sawTotalConfirmation int64
	var sawIdempotencyKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer gc-sandbox-token" {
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
			sawIdempotencyKey = r.Header.Get("Idempotency-Key")
			_, _ = w.Write(brCreated)
		case r.Method == http.MethodPost && r.URL.Path == "/billing_request_flows":
			_, _ = w.Write(brFlowCreated)
		case r.Method == http.MethodGet && r.URL.Path == "/payments/PM000123456789":
			_, _ = w.Write(payConfirmed)
		case r.Method == http.MethodGet && r.URL.Path == "/payments/PM_PENDING":
			_, _ = w.Write(payPending)
		case r.Method == http.MethodGet && r.URL.Path == "/payments/PM000999888777":
			_, _ = w.Write(payFailed)
		case r.Method == http.MethodPost && r.URL.Path == "/refunds":
			var body struct {
				Refunds struct {
					Amount                  int64 `json:"amount"`
					TotalAmountConfirmation int64 `json:"total_amount_confirmation"`
				} `json:"refunds"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			sawTotalConfirmation = body.Refunds.TotalAmountConfirmation
			_, _ = w.Write(refundCreated)
		case r.Method == http.MethodGet && r.URL.Path == "/payments/PM_404":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"type":"invalid_api_usage","message":"not found"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/payments/PM_429":
			w.WriteHeader(http.StatusTooManyRequests)
		case r.Method == http.MethodGet && r.URL.Path == "/payments/PM_BADJSON":
			_, _ = w.Write([]byte(`{"payments": invalid`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	adapter, err := NewGoCardlessAdapter(
		srv.URL,
		"gc-sandbox-token",
		"gc-active-secret-0123456789",
		"gc-prev-secret-9876543210",
		newTestNoRedirectClient(2*time.Second),
		hasher,
	)
	if err != nil {
		t.Fatalf("NewGoCardlessAdapter: %v", err)
	}

	ctx := context.Background()

	// 1. Checkout creates Billing Request + Billing Request Flow with deterministic Idempotency-Key.
	sess, err := adapter.CreateCheckout(ctx, contract.CheckoutCommand{
		Version:        contract.ContractVersionV1,
		IdempotencyKey: "idem-gc-fixture-1",
		CheckoutID:     1001,
		UserID:         42,
		Mode:           contract.ModeRecurring,
		PlanCode:       "plus_monthly",
		AmountMinor:    499,
		Currency:       contract.CurrencyEUR,
		CountryCode:    "FR",
		Description:    "Numan Plus Monthly",
		SuccessURL:     "https://numan.app/billing/success",
		CancelURL:      "https://numan.app/billing/cancel",
	})
	if err != nil {
		t.Fatalf("CreateCheckout: %v", err)
	}
	if sess.ExternalRefID != "BRQ000123456789" || sess.ExternalSessionID != "BRF000123456789" || sess.MandateID != "MRQ000123456789" {
		t.Fatalf("unexpected GoCardless session: %+v", sess)
	}
	if sawIdempotencyKey != "idem-gc-fixture-1-br" {
		t.Fatalf("expected Idempotency-Key idem-gc-fixture-1-br, got %q", sawIdempotencyKey)
	}

	// 2. Partial refund computes total_amount_confirmation = already_refunded(100) + new(200) = 300.
	refRes, err := adapter.CreateRefund(ctx, contract.RefundCommand{
		Version:            contract.ContractVersionV1,
		IdempotencyKey:     "idem-gc-ref-2",
		Provider:           contract.ProviderGoCardless,
		ExternalPaymentRef: "PM000123456789",
		AmountMinor:        200,
		Currency:           contract.CurrencyEUR,
		Reason:             "partial_refund",
	})
	if err != nil {
		t.Fatalf("CreateRefund: %v", err)
	}
	if sawTotalConfirmation != 300 {
		t.Fatalf("expected total_amount_confirmation=300, got %d", sawTotalConfirmation)
	}
	if refRes.ExternalRefundRef != "RF000123456789" {
		t.Fatalf("unexpected refund ref: %+v", refRes)
	}

	// 3. Status mapping from fixtures (pending_settlement, settled, failed_recoverable).
	stPending, err := adapter.QueryPaymentStatus(ctx, "PM_PENDING")
	if err != nil || stPending.CanonicalStatus != contract.StatusPaymentPending {
		t.Fatalf("expected pending_settlement, got %+v err=%v", stPending, err)
	}
	stConfirmed, err := adapter.QueryPaymentStatus(ctx, "PM000123456789")
	if err != nil || stConfirmed.CanonicalStatus != contract.StatusPaymentSettled {
		t.Fatalf("expected settled, got %+v err=%v", stConfirmed, err)
	}
	stFailed, err := adapter.QueryPaymentStatus(ctx, "PM000999888777")
	if err != nil || stFailed.CanonicalStatus != contract.StatusPaymentFailedRecover {
		t.Fatalf("expected failed_recoverable, got %+v err=%v", stFailed, err)
	}

	// 4. Error classification (404 -> ErrNotFound, 429 -> ErrProviderTransient, bad JSON -> ErrProviderTransient).
	if _, err := adapter.QueryPaymentStatus(ctx, "PM_404"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	if _, err := adapter.QueryPaymentStatus(ctx, "PM_429"); !errors.Is(err, ErrProviderTransient) {
		t.Fatalf("expected ErrProviderTransient on 429, got %v", err)
	}
	if _, err := adapter.QueryPaymentStatus(ctx, "PM_BADJSON"); !errors.Is(err, ErrProviderTransient) {
		t.Fatalf("expected ErrProviderTransient on malformed JSON, got %v", err)
	}

	// 5. Webhook parsing (using rotated previous secret): verifies billing_requests.fulfilled -> MD000123456789,
	//    IBAN hashing (zero raw IBAN), failure/chargeback mapping, and ignoring unknown resource types (payouts).
	mac := hmac.New(sha256.New, []byte("gc-prev-secret-9876543210"))
	_, _ = mac.Write(webhookEvents)
	hdrs := http.Header{}
	hdrs.Set(headerGoCardlessWebhookSig, hex.EncodeToString(mac.Sum(nil)))

	events, err := adapter.VerifyAndParseWebhook(ctx, hdrs, webhookEvents)
	if err != nil {
		t.Fatalf("VerifyAndParseWebhook with previous secret: %v", err)
	}
	// billing_requests.fulfilled emits both mandate.active (with CheckoutRefID=BRQ...) AND payment.pending (with CheckoutRefID=BRQ..., MandateRefID=MD...).
	if len(events) != 6 {
		t.Fatalf("expected 6 canonical events (payouts ignored, billing_request emits mandate+payment), got %d: %+v", len(events), events)
	}
	if events[0].EventType != contract.EventMandateActive || events[0].ExternalRefID != "MD000123456789" || events[0].CheckoutRefID != "BRQ000123456789" {
		t.Fatalf("billing_requests.fulfilled should correlate to MD000123456789 with CheckoutRefID=BRQ000123456789, got %+v", events[0])
	}
	if events[1].EventType != contract.EventPaymentPending || events[1].ExternalRefID != "PM000123456789" || events[1].CheckoutRefID != "BRQ000123456789" || events[1].MandateRefID != "MD000123456789" {
		t.Fatalf("billing_requests.fulfilled should also emit payment.pending correlation event, got %+v", events[1])
	}
	if events[2].BankCountryCode != "FR" || !strings.HasPrefix(events[2].IBANHash, "v1:") || strings.Contains(events[2].IBANHash, "FR76") {
		t.Fatalf("expected hashed FR IBAN with zero raw IBAN leakage, got %+v", events[2])
	}
	if events[5].EventType != contract.EventPaymentChargeback || events[5].FailureReason != "MD01" {
		t.Fatalf("expected chargeback MD01, got %+v", events[5])
	}

	// 6. Invalid signature rejected fail-closed.
	badHdrs := http.Header{}
	badHdrs.Set(headerGoCardlessWebhookSig, strings.Repeat("0", 64))
	if _, err := adapter.VerifyAndParseWebhook(ctx, badHdrs, webhookEvents); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature, got %v", err)
	}
}

func TestMollieAdapter_FixtureContractAndEdgeCases(t *testing.T) {
	hasher, _ := iban.NewHasher("fixture-pepper-0123456789abcdef", "v1")

	custCreated := loadFixture(t, "mollie", "customer_created.json")
	payCreated := loadFixture(t, "mollie", "payment_created.json")
	payPaid := loadFixture(t, "mollie", "payment_paid.json")
	payFailed := loadFixture(t, "mollie", "payment_failed.json")
	payCB := loadFixture(t, "mollie", "payment_charged_back.json")
	refCreated := loadFixture(t, "mollie", "refund_created.json")

	var customerCalls atomic.Int32
	var paymentBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test_mollie_key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/customers":
			customerCalls.Add(1)
			_, _ = w.Write(custCreated)
		case r.Method == http.MethodPost && r.URL.Path == "/payments":
			_ = json.NewDecoder(r.Body).Decode(&paymentBody)
			_, _ = w.Write(payCreated)
		case r.Method == http.MethodGet && r.URL.Path == "/payments/tr_WDqYK6vllg":
			_, _ = w.Write(payPaid)
		case r.Method == http.MethodGet && r.URL.Path == "/payments/tr_FAIL999":
			_, _ = w.Write(payFailed)
		case r.Method == http.MethodGet && r.URL.Path == "/payments/tr_CB":
			_, _ = w.Write(payCB)
		case r.Method == http.MethodPost && r.URL.Path == "/payments/tr_WDqYK6vllg/refunds":
			_, _ = w.Write(refCreated)
		case r.Method == http.MethodGet && r.URL.Path == "/payments/tr_500":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	adapter, err := NewMollieAdapter(
		srv.URL,
		"test_mollie_key",
		"mollie-secret-active-0123456789",
		"",
		newTestNoRedirectClient(2*time.Second),
		hasher,
	)
	if err != nil {
		t.Fatalf("NewMollieAdapter: %v", err)
	}

	ctx := context.Background()

	// 1. Recurring checkout auto-creates customer and sets sequenceType=first + customerId.
	sess, err := adapter.CreateCheckout(ctx, contract.CheckoutCommand{
		Version:        contract.ContractVersionV1,
		IdempotencyKey: "idem-mollie-1",
		CheckoutID:     2001,
		UserID:         42,
		Mode:           contract.ModeRecurring,
		PlanCode:       "plus_monthly",
		AmountMinor:    499,
		Currency:       contract.CurrencyEUR,
		CountryCode:    "NL",
		CustomerEmail:  "alice@numan.test",
		Description:    "Numan Plus Monthly",
		SuccessURL:     "https://numan.app/billing/success",
		CancelURL:      "https://numan.app/billing/cancel",
	})
	if err != nil {
		t.Fatalf("CreateCheckout: %v", err)
	}
	if customerCalls.Load() != 1 {
		t.Fatalf("expected 1 POST /customers call, got %d", customerCalls.Load())
	}
	if paymentBody["customerId"] != "cst_kEn1PlbGa" || paymentBody["sequenceType"] != "first" {
		t.Fatalf("expected customerId=cst_kEn1PlbGa & sequenceType=first, got %+v", paymentBody)
	}
	if sess.ExternalRefID != "tr_WDqYK6vllg" || sess.RedirectURL != "https://www.mollie.com/checkout/select-method/7UhSN1zuXS" {
		t.Fatalf("unexpected Mollie session: %+v", sess)
	}

	// 2. Classic form webhook `id=tr_WDqYK6vllg` with sha256= HMAC triggers authoritative GET /payments/{id}.
	whBody := []byte("id=tr_WDqYK6vllg")
	mac := hmac.New(sha256.New, []byte("mollie-secret-active-0123456789"))
	_, _ = mac.Write(whBody)
	whHdrs := http.Header{}
	whHdrs.Set(headerMollieSignature, "sha256="+hex.EncodeToString(mac.Sum(nil)))

	evts, err := adapter.VerifyAndParseWebhook(ctx, whHdrs, whBody)
	if err != nil || len(evts) != 1 {
		t.Fatalf("VerifyAndParseWebhook paid: evts=%+v err=%v", evts, err)
	}
	if evts[0].EventType != contract.EventPaymentSettled || evts[0].BankCountryCode != "NL" || strings.Contains(evts[0].IBANHash, "NL55") {
		t.Fatalf("unexpected paid event: %+v", evts[0])
	}

	// 3. Chargeback detection & failed payment mapping.
	stCB, err := adapter.QueryPaymentStatus(ctx, "tr_CB")
	if err != nil || stCB.CanonicalStatus != contract.StatusPaymentChargeback {
		t.Fatalf("expected chargeback, got %+v err=%v", stCB, err)
	}
	stFail, err := adapter.QueryPaymentStatus(ctx, "tr_FAIL999")
	if err != nil || stFail.CanonicalStatus != contract.StatusPaymentFailedRecover || stFail.BankCountryCode != "DE" {
		t.Fatalf("expected DE failed_recoverable, got %+v err=%v", stFail, err)
	}

	// 4. Refund fixture deserialization + 500 transient classification.
	ref, err := adapter.CreateRefund(ctx, contract.RefundCommand{
		Version: contract.ContractVersionV1, IdempotencyKey: "idem-mollie-ref",
		Provider: contract.ProviderMollie, ExternalPaymentRef: "tr_WDqYK6vllg",
		AmountMinor: 200, Currency: contract.CurrencyEUR, Reason: "partial",
	})
	if err != nil || ref.ExternalRefundRef != "re_4qqhO89gsT" {
		t.Fatalf("unexpected Mollie refund: %+v err=%v", ref, err)
	}
	if _, err := adapter.QueryPaymentStatus(ctx, "tr_500"); !errors.Is(err, ErrProviderTransient) {
		t.Fatalf("expected ErrProviderTransient on 500, got %v", err)
	}
}

func TestNovalnetAdapter_FixtureContractTimeoutAndRedirectProtection(t *testing.T) {
	hasher, _ := iban.NewHasher("fixture-pepper-0123456789abcdef", "v1")

	chkCreated := loadFixture(t, "novalnet", "checkout_created.json")
	payConfirmed := loadFixture(t, "novalnet", "payment_confirmed.json")
	payFailed := loadFixture(t, "novalnet", "payment_failed.json")
	refCreated := loadFixture(t, "novalnet", "refund_created.json")

	expectedAccessB64 := base64.StdEncoding.EncodeToString([]byte("nn-api-secret-key"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(headerNovalnetAccessKey) != expectedAccessB64 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/seamless/payment":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			if _, ok := req["hosted_page"]; !ok {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = w.Write(chkCreated)
		case "/transaction/details":
			var req struct {
				Transaction struct {
					TID string `json:"tid"`
				} `json:"transaction"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch req.Transaction.TID {
			case "17000000000000001":
				_, _ = w.Write(payConfirmed)
			case "17000000000000002":
				_, _ = w.Write(payFailed)
			case "REDIRECT":
				http.Redirect(w, r, "http://169.254.169.254/latest/meta-data", http.StatusFound)
			case "TIMEOUT":
				select {
				case <-time.After(300 * time.Millisecond):
				case <-r.Context().Done():
				}
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		case "/transaction/refund":
			_, _ = w.Write(refCreated)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	adapter, err := NewNovalnetAdapter(
		srv.URL,
		"nn-api-secret-key",
		"10004",
		"novalnet-secret-active-012345",
		"novalnet-secret-prev-98765432",
		newTestNoRedirectClient(60*time.Millisecond),
		hasher,
	)
	if err != nil {
		t.Fatalf("NewNovalnetAdapter: %v", err)
	}

	ctx := context.Background()

	// 1. Hosted checkout via POST /seamless/payment.
	sess, err := adapter.CreateCheckout(ctx, contract.CheckoutCommand{
		Version: contract.ContractVersionV1, IdempotencyKey: "idem-nn-1",
		CheckoutID: 7001, UserID: 42, Mode: contract.ModeRecurring, PlanCode: "plus_monthly",
		AmountMinor: 499, Currency: contract.CurrencyEUR, CountryCode: "DE",
		CustomerEmail: "alice@numan.test", Description: "Numan Plus Monthly",
		SuccessURL: "https://numan.app/billing/success", CancelURL: "https://numan.app/billing/cancel",
	})
	if err != nil || sess.ExternalRefID != "17000000000000001" {
		t.Fatalf("unexpected Novalnet checkout: %+v err=%v", sess, err)
	}

	// 2. Confirmed payment details extract DE country + hashed IBAN.
	st, err := adapter.QueryPaymentStatus(ctx, "17000000000000001")
	if err != nil || st.CanonicalStatus != contract.StatusPaymentSettled || st.BankCountryCode != "DE" || strings.Contains(st.IBANHash, "DE89") {
		t.Fatalf("unexpected Novalnet confirmed status: %+v err=%v", st, err)
	}

	// 3. Business failure status_code 106 (Insufficient funds) returns canonical failed_recoverable status (NOT ErrNotFound).
	stFailNN, err := adapter.QueryPaymentStatus(ctx, "17000000000000002")
	if err != nil || stFailNN.CanonicalStatus != contract.StatusPaymentFailedRecover || stFailNN.FailureReason != "Insufficient funds" {
		t.Fatalf("expected failed_recoverable on Novalnet FAILURE details, got %+v err=%v", stFailNN, err)
	}

	// 4. Refund fixture.
	ref, err := adapter.CreateRefund(ctx, contract.RefundCommand{
		Version: contract.ContractVersionV1, IdempotencyKey: "idem-nn-ref",
		Provider: contract.ProviderNovalnet, ExternalPaymentRef: "17000000000000001",
		AmountMinor: 200, Currency: contract.CurrencyEUR, Reason: "partial",
	})
	if err != nil || ref.ExternalRefundRef != "17000000000000099" {
		t.Fatalf("unexpected Novalnet refund: %+v err=%v", ref, err)
	}

	// 5. SSRF 302 redirect is NEVER followed (returns rejected non-2xx status).
	if _, err := adapter.QueryPaymentStatus(ctx, "REDIRECT"); err == nil {
		t.Fatalf("expected error on 302 redirect")
	}

	// 6. Client timeout classifies as ErrProviderTransient.
	if _, err := adapter.QueryPaymentStatus(ctx, "TIMEOUT"); !errors.Is(err, ErrProviderTransient) {
		t.Fatalf("expected ErrProviderTransient on timeout, got %v", err)
	}

	// 7. Novalnet webhook SHA-256 strrev(secret) verification for CHARGEBACK with parent_tid correlation.
	tokenBase := "17000000000000088CHARGEBACKSUCCESS499EUR"
	checksum := ComputeNovalnetChecksum(tokenBase, "novalnet-secret-prev-98765432")
	cbPayload := []byte(`{
		"event":{"type":"CHARGEBACK","tid":17000000000000088,"parent_tid":17000000000000001,"checksum":"` + checksum + `"},
		"result":{"status":"SUCCESS","status_code":100,"status_text":"Chargeback MD01"},
		"transaction":{"tid":17000000000000088,"status":"CONFIRMED","amount":499,"currency":"EUR","date":"2026-06-03 10:00:00","bank_details":{"iban":"DE89370400440532013000"}}
	}`)
	evts, err := adapter.VerifyAndParseWebhook(ctx, http.Header{}, cbPayload)
	if err != nil || len(evts) != 1 {
		t.Fatalf("Novalnet chargeback webhook: evts=%+v err=%v", evts, err)
	}
	if evts[0].EventType != contract.EventPaymentChargeback || evts[0].ExternalRefID != "17000000000000001" || evts[0].BankCountryCode != "DE" {
		t.Fatalf("unexpected Novalnet chargeback event: %+v", evts[0])
	}
}
