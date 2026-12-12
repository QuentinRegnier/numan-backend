// Package gateway defines the canonical PaymentGateway interface and provider
// adapters (Mock, GoCardless, Mollie, Novalnet) isolated inside numan-payment.
package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/contract"
)

const maxUpstreamResponseBytes = 2 << 20 // 2 MiB safety cap on PSP API responses

var (
	// ErrInvalidSignature indicates PSP webhook cryptographic verification failed.
	ErrInvalidSignature = errors.New("invalid webhook signature")
	// ErrInvalidWebhookPayload indicates a malformed or unparseable PSP webhook body.
	ErrInvalidWebhookPayload = errors.New("invalid webhook payload")
	// ErrNotFound indicates the requested payment or mandate was not found on the provider.
	ErrNotFound = errors.New("provider resource not found")
	// ErrProviderTransient indicates a retryable upstream network/5xx/429 failure.
	ErrProviderTransient = errors.New("provider transient failure")
	// ErrProviderRejected indicates a non-retryable 4xx rejection by the provider.
	ErrProviderRejected = errors.New("provider rejected request")
	// ErrUnsupportedOperation indicates an operation is unsupported by a specific adapter.
	ErrUnsupportedOperation = errors.New("unsupported gateway operation")
)

// PaymentGateway is the uniform abstraction implemented by every European PSP adapter.
type PaymentGateway interface {
	Name() string
	CreateCheckout(ctx context.Context, cmd contract.CheckoutCommand) (contract.CheckoutSession, error)
	CreateMandate(ctx context.Context, cmd contract.MandateCommand) (contract.MandateResult, error)
	CancelMandate(ctx context.Context, cmd contract.CancelMandateCommand) (contract.CancelMandateResult, error)
	ChargeMandate(ctx context.Context, cmd contract.RecurringChargeCommand) (contract.RecurringChargeResult, error)
	CreateRefund(ctx context.Context, cmd contract.RefundCommand) (contract.RefundResult, error)
	QueryPaymentStatus(ctx context.Context, externalRefID string) (contract.StatusResult, error)
	QueryMandateStatus(ctx context.Context, externalRefID string) (contract.StatusResult, error)
	QueryRefundStatus(ctx context.Context, externalRefID, parentPaymentRef string) (contract.StatusResult, error)
	VerifyAndParseWebhook(ctx context.Context, headers http.Header, body []byte) ([]contract.CanonicalWebhookEvent, error)
	HealthCheck(ctx context.Context) error
}

// verifyDualHMACSHA256Hex validates a hex-encoded HMAC-SHA256 signature against
// activeSecret first, then previousSecret (if non-empty) for zero-downtime secret rotation.
func verifyDualHMACSHA256Hex(providedHex string, body []byte, activeSecret, previousSecret string) bool {
	trimmed := strings.TrimSpace(providedHex)
	trimmed = strings.TrimPrefix(trimmed, "sha256=")
	provided, err := hex.DecodeString(trimmed)
	if err != nil || len(provided) != sha256.Size {
		return false
	}
	if activeSecret != "" {
		mac := hmac.New(sha256.New, []byte(activeSecret))
		_, _ = mac.Write(body)
		if hmac.Equal(provided, mac.Sum(nil)) {
			return true
		}
	}
	if previousSecret != "" {
		mac := hmac.New(sha256.New, []byte(previousSecret))
		_, _ = mac.Write(body)
		if hmac.Equal(provided, mac.Sum(nil)) {
			return true
		}
	}
	return false
}

// formatMinorUnitsToDecimal formats positive integer minor units (e.g. 1999) into "19.99"
// using pure integer arithmetic (zero IEEE-754 floating-point drift).
func formatMinorUnitsToDecimal(minor int64) string {
	neg := minor < 0
	if neg {
		minor = -minor
	}
	major := minor / 100
	frac := minor % 100
	if neg {
		return fmt.Sprintf("-%d.%02d", major, frac)
	}
	return fmt.Sprintf("%d.%02d", major, frac)
}

// parseDecimalToMinorUnits converts a decimal string like "19.99" into integer minor units (1999)
// using pure integer arithmetic.
func parseDecimalToMinorUnits(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, nil
	}
	neg := false
	if strings.HasPrefix(s, "-") {
		neg = true
		s = s[1:]
	}
	parts := strings.Split(s, ".")
	if len(parts) > 2 || parts[0] == "" || !isAllASCIIDigits(parts[0]) {
		return 0, fmt.Errorf("invalid decimal amount %q", raw)
	}
	major, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || major < 0 {
		return 0, fmt.Errorf("invalid decimal major part %q", raw)
	}
	var frac int64
	if len(parts) == 2 {
		f := parts[1]
		if !isAllASCIIDigits(f) {
			return 0, fmt.Errorf("invalid decimal frac part %q", raw)
		}
		switch len(f) {
		case 0:
			frac = 0
		case 1:
			v, err := strconv.ParseInt(f, 10, 64)
			if err != nil || v < 0 {
				return 0, fmt.Errorf("invalid decimal frac part %q", raw)
			}
			frac = v * 10
		case 2:
			v, err := strconv.ParseInt(f, 10, 64)
			if err != nil || v < 0 {
				return 0, fmt.Errorf("invalid decimal frac part %q", raw)
			}
			frac = v
		default:
			return 0, fmt.Errorf("too many decimal digits in %q", raw)
		}
	}
	if major > (math.MaxInt64-frac)/100 {
		return 0, fmt.Errorf("decimal amount overflows int64: %q", raw)
	}
	total := major*100 + frac
	if neg {
		total = -total
	}
	return total, nil
}

func isAllASCIIDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func readBoundedBody(r io.Reader) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, maxUpstreamResponseBytes))
}

func classifyHTTPStatusError(provider string, statusCode int, detail string) error {
	switch {
	case statusCode == http.StatusNotFound:
		return fmt.Errorf("%w: %s status %d", ErrNotFound, provider, statusCode)
	case statusCode == http.StatusTooManyRequests || statusCode >= 500:
		return fmt.Errorf("%w: %s status %d", ErrProviderTransient, provider, statusCode)
	default:
		if detail != "" {
			return fmt.Errorf("%w: %s status %d (%s)", ErrProviderRejected, provider, statusCode, detail)
		}
		return fmt.Errorf("%w: %s status %d", ErrProviderRejected, provider, statusCode)
	}
}
