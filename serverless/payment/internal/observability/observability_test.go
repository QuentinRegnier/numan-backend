package observability

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLoggerRedactsRawIBANs(t *testing.T) {
	var buf bytes.Buffer
	logger := NewLogger(&buf, "info")
	logger.Info("payment_webhook_received", "detail", "failed for FR76 3000 6000 0112 3456 7890 189")

	out := buf.String()
	if strings.Contains(out, "FR76") || strings.Contains(out, "3000") {
		t.Fatalf("logger leaked raw IBAN: %s", out)
	}
	if !strings.Contains(out, "[REDACTED_IBAN]") {
		t.Fatalf("expected [REDACTED_IBAN] placeholder in log: %s", out)
	}
}

func TestMetricsPrometheusOutput(t *testing.T) {
	m := NewMetrics()
	m.IncRequest("/internal/payment/v1/checkouts", 200)
	m.IncAuthFailure("signature_mismatch")
	m.IncWebhook("mollie", "committed")
	m.IncProviderCall("mollie", "create_checkout")
	m.IncProviderError("mollie", "create_checkout")
	m.IncInFlight()
	m.DecInFlight()

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	expectedMetrics := []string{
		`numan_payment_http_requests_total{route="/internal/payment/v1/checkouts",status="200"} 1`,
		`numan_payment_auth_failures_total{reason="signature_mismatch"} 1`,
		`numan_payment_webhooks_total{provider="mollie",outcome="committed"} 1`,
		`numan_payment_provider_calls_total{provider="mollie",operation="create_checkout"} 1`,
		`numan_payment_provider_errors_total{provider="mollie",operation="create_checkout"} 1`,
		`numan_payment_in_flight_requests 0`,
	}
	for _, line := range expectedMetrics {
		if !strings.Contains(body, line) {
			t.Errorf("missing expected metric line %q in output:\n%s", line, body)
		}
	}
}
