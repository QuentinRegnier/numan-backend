package contract

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestGoldenJSONParityCheckoutCommand(t *testing.T) {
	golden := `{"version":"v1","idempotency_key":"idem-001","checkout_id":42,"user_id":1001,"provider":"gocardless","mode":"recurring","plan_code":"plus_monthly","amount_minor":999,"currency":"EUR","country_code":"FR","customer_email":"alice@numan.app","description":"Numan Plus Monthly","success_url":"https://numan.app/billing/success","cancel_url":"https://numan.app/billing/cancel","metadata":{"tier":"plus"}}`

	var cmd CheckoutCommand
	if err := json.Unmarshal([]byte(golden), &cmd); err != nil {
		t.Fatalf("unmarshal golden CheckoutCommand: %v", err)
	}
	if err := cmd.Validate(); err != nil {
		t.Fatalf("Validate golden CheckoutCommand: %v", err)
	}

	reencoded, err := json.Marshal(cmd)
	if err != nil {
		t.Fatalf("marshal CheckoutCommand: %v", err)
	}
	assertJSONEqual(t, golden, string(reencoded))
}

func TestGoldenJSONParityCanonicalWebhookEvent(t *testing.T) {
	golden := `{"version":"v1","event_id":"ev_12345","provider":"mollie","external_ref_id":"tr_98765","event_type":"payment.settled","amount_minor":1999,"currency":"EUR","bank_country_code":"FR","iban_hash":"v1:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","mandate_rum":"RUM-001","occurred_at_ms":1770000000000}`

	var evt CanonicalWebhookEvent
	if err := json.Unmarshal([]byte(golden), &evt); err != nil {
		t.Fatalf("unmarshal golden CanonicalWebhookEvent: %v", err)
	}
	if err := evt.Validate(); err != nil {
		t.Fatalf("Validate golden CanonicalWebhookEvent: %v", err)
	}
	reencoded, err := json.Marshal(evt)
	if err != nil {
		t.Fatalf("marshal CanonicalWebhookEvent: %v", err)
	}
	assertJSONEqual(t, golden, string(reencoded))
}

func TestGoldenJSONParityWebhookIngestAck(t *testing.T) {
	golden := `{"version":"v1","event_id":"ev_12345","provider":"mollie","status":"processed","applied_at_ms":1770000001234}`

	var ack WebhookIngestAck
	if err := json.Unmarshal([]byte(golden), &ack); err != nil {
		t.Fatalf("unmarshal golden WebhookIngestAck: %v", err)
	}
	if err := ack.Validate(); err != nil {
		t.Fatalf("Validate golden WebhookIngestAck: %v", err)
	}
	reencoded, err := json.Marshal(ack)
	if err != nil {
		t.Fatalf("marshal WebhookIngestAck: %v", err)
	}
	assertJSONEqual(t, golden, string(reencoded))
}

func TestGoldenJSONParityCommandsAndResults(t *testing.T) {
	sessionGolden := `{"version":"v1","provider":"gocardless","external_session_id":"BRF001","external_ref_id":"BRQ001","redirect_url":"https://pay.gocardless.com/flow/BRF001","mandate_id":"MD001","mandate_rum":"RUM001","status":"pending","expires_at_ms":1770003600000}`
	var sess CheckoutSession
	if err := json.Unmarshal([]byte(sessionGolden), &sess); err != nil {
		t.Fatalf("unmarshal CheckoutSession: %v", err)
	}
	if err := sess.Validate(); err != nil {
		t.Fatalf("validate CheckoutSession: %v", err)
	}
	b, _ := json.Marshal(sess)
	assertJSONEqual(t, sessionGolden, string(b))

	cancelGolden := `{"version":"v1","idempotency_key":"idem-cancel-1","provider":"gocardless","external_mandate_ref":"MD001","reason":"user_requested"}`
	var cancelCmd CancelMandateCommand
	if err := json.Unmarshal([]byte(cancelGolden), &cancelCmd); err != nil || cancelCmd.Validate() != nil {
		t.Fatalf("invalid CancelMandateCommand: %v", err)
	}
	b, _ = json.Marshal(cancelCmd)
	assertJSONEqual(t, cancelGolden, string(b))

	refundGolden := `{"version":"v1","idempotency_key":"idem-ref-1","provider":"mollie","external_payment_ref":"tr_123","amount_minor":500,"currency":"EUR","reason":"goodwill"}`
	var refCmd RefundCommand
	if err := json.Unmarshal([]byte(refundGolden), &refCmd); err != nil || refCmd.Validate() != nil {
		t.Fatalf("invalid RefundCommand: %v", err)
	}
	b, _ = json.Marshal(refCmd)
	assertJSONEqual(t, refundGolden, string(b))

	statusGolden := `{"version":"v1","provider":"novalnet","resource_type":"payment","external_ref_id":"14123456789012345"}`
	var sq StatusQuery
	if err := json.Unmarshal([]byte(statusGolden), &sq); err != nil || sq.Validate() != nil {
		t.Fatalf("invalid StatusQuery: %v", err)
	}
	b, _ = json.Marshal(sq)
	assertJSONEqual(t, statusGolden, string(b))

	healthGolden := `{"version":"v1","active_provider":"gocardless","providers":{"gocardless":"ok","mock":"ok"}}`
	var hr ProvidersHealthResponse
	if err := json.Unmarshal([]byte(healthGolden), &hr); err != nil {
		t.Fatalf("unmarshal ProvidersHealthResponse: %v", err)
	}
	b, _ = json.Marshal(hr)
	assertJSONEqual(t, healthGolden, string(b))
}

func TestValidationRejections(t *testing.T) {
	badCheckout := CheckoutCommand{
		Version:        "v2",
		IdempotencyKey: "k1",
		CheckoutID:     1,
		UserID:         1,
		Mode:           ModeRecurring,
		PlanCode:       "plus",
		AmountMinor:    100,
		Currency:       CurrencyEUR,
		CountryCode:    "FR",
		Description:    "test",
		SuccessURL:     "http://insecure.example.com",
		CancelURL:      "https://numan.app/cancel",
	}
	if err := badCheckout.Validate(); err == nil {
		t.Fatal("expected error for invalid version")
	}
	badCheckout.Version = ContractVersionV1
	if err := badCheckout.Validate(); err == nil {
		t.Fatal("expected error for non-HTTPS success_url")
	}

	badEvent := CanonicalWebhookEvent{
		Version:       ContractVersionV1,
		EventID:       "ev_1",
		Provider:      ProviderMock,
		ExternalRefID: "ref_1",
		EventType:     "payment.unknown",
		OccurredAtMs:  1770000000000,
	}
	if err := badEvent.Validate(); err == nil {
		t.Fatal("expected error for unknown event_type")
	}
}

func assertJSONEqual(t *testing.T, expected, actual string) {
	t.Helper()
	var m1, m2 map[string]any
	if err := json.Unmarshal([]byte(expected), &m1); err != nil {
		t.Fatalf("unmarshal expected: %v", err)
	}
	if err := json.Unmarshal([]byte(actual), &m2); err != nil {
		t.Fatalf("unmarshal actual: %v", err)
	}
	if !reflect.DeepEqual(m1, m2) {
		t.Fatalf("JSON mismatch:\nexpected: %s\nactual:   %s", expected, actual)
	}
}
