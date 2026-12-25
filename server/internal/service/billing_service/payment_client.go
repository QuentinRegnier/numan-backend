package billing_service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	json "github.com/goccy/go-json"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
)

// Direction-1 HMAC v1 protocol headers (server -> serverless/payment).
const (
	HeaderProtocolVersion = "X-Numan-Protocol-Version"
	HeaderKeyID           = "X-Numan-Key-Id"
	HeaderTimestamp       = "X-Numan-Timestamp"
	HeaderNonce           = "X-Numan-Nonce"
	HeaderBodySHA256      = "X-Numan-Body-SHA256"
	HeaderSignature       = "X-Numan-Signature"

	// Canonical internal payment service v1 endpoints.
	EndpointPaymentCheckouts       = "/internal/payment/v1/checkouts"
	EndpointPaymentMandatesCancel  = "/internal/payment/v1/mandates/cancel"
	EndpointPaymentCharges         = "/internal/payment/v1/charges"
	EndpointPaymentRefunds         = "/internal/payment/v1/refunds"
	EndpointPaymentStatus          = "/internal/payment/v1/status"
	EndpointPaymentProvidersHealth = "/internal/payment/v1/providers/health"

	minHMACSecretLength            = 16
	defaultPaymentClientTimeout    = 10 * time.Second
	defaultMaxResponseBodyBytes    = 256 * 1024 // 256 KiB per contract_freeze.md
	direction1NonceRandomByteCount = 16         // 32 lowercase hex chars
)

// PaymentGatewayClient abstracts Direction-1 authenticated RPCs from server/ to serverless/payment/.
// server/ NEVER imports PSP SDKs or handles PSP secrets directly.
type PaymentGatewayClient interface {
	CreateCheckout(ctx context.Context, cmd billing_models.CheckoutCommand) (billing_models.CheckoutSession, error)
	CancelMandate(ctx context.Context, cmd billing_models.CancelMandateCommand) (billing_models.CancelMandateResult, error)
	ChargeMandate(ctx context.Context, cmd billing_models.RecurringChargeCommand) (billing_models.RecurringChargeResult, error)
	CreateRefund(ctx context.Context, cmd billing_models.RefundCommand) (billing_models.RefundResult, error)
	QueryStatus(ctx context.Context, query billing_models.StatusQuery) (billing_models.StatusResult, error)
	ProvidersHealth(ctx context.Context) (billing_models.ProvidersHealthResponse, error)
}

// HTTPPaymentClientConfig configures HTTPPaymentClient for Direction-1 HMAC v1 calls.
type HTTPPaymentClientConfig struct {
	BaseURL              string
	ActiveKeyID          string
	KeyRing              map[string][]byte
	TLSCAFile            string
	TLSCAPEM             []byte
	Timeout              time.Duration
	MaxResponseBodyBytes int64
	NowFunc              func() time.Time
	HTTPClient           *http.Client
}

// HTTPPaymentClient implements PaymentGatewayClient over HTTPS/HTTP using Direction-1 HMAC v1 signatures.
type HTTPPaymentClient struct {
	baseURL              string
	activeKeyID          string
	activeSecret         []byte
	httpClient           *http.Client
	maxResponseBodyBytes int64
	nowFunc              func() time.Time
}

// ParseHMACKeyRing parses a comma-separated key ring string (`kid1:sec1,kid2:sec2`)
// and enforces minimum secret length (>= 16 bytes). Secret values are never echoed in errors.
func ParseHMACKeyRing(raw string) (map[string][]byte, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "HMAC key ring is empty.", nil)
	}

	ring := make(map[string][]byte)
	entries := strings.Split(trimmed, ",")
	for _, entry := range entries {
		part := strings.TrimSpace(entry)
		if part == "" {
			continue
		}
		kid, sec, ok := strings.Cut(part, ":")
		kid = strings.TrimSpace(kid)
		sec = strings.TrimSpace(sec)
		if !ok || kid == "" {
			return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Malformed HMAC key ring entry.", nil)
		}
		if len(sec) < minHMACSecretLength {
			return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "HMAC secret does not meet minimum length requirement.", nil)
		}
		if _, dup := ring[kid]; dup {
			return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Duplicate key ID in HMAC key ring.", nil)
		}
		secCopy := make([]byte, len(sec))
		copy(secCopy, sec)
		ring[kid] = secCopy
	}

	if len(ring) == 0 {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "HMAC key ring contains no valid keys.", nil)
	}
	return ring, nil
}

// NewHTTPPaymentClient constructs a validated Direction-1 HMAC v1 payment client.
func NewHTTPPaymentClient(cfg HTTPPaymentClientConfig) (*HTTPPaymentClient, error) {
	rawBase := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if rawBase == "" {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Payment service base URL is required.", nil)
	}
	parsedURL, err := url.Parse(rawBase)
	if err != nil || (parsedURL.Scheme != "https" && parsedURL.Scheme != "http") || parsedURL.Host == "" {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Payment service base URL must be a valid HTTP(S) URL.", nil)
	}
	if parsedURL.Path != "" || parsedURL.RawQuery != "" || parsedURL.Fragment != "" {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Payment service base URL must not contain a path prefix, query, or fragment.", nil)
	}
	requireTLS := strings.EqualFold(strings.TrimSpace(os.Getenv("INTERNAL_REQUIRE_TLS")), "true") ||
		strings.EqualFold(strings.TrimSpace(os.Getenv("APP_ENV")), "production")
	if requireTLS && parsedURL.Scheme != "https" {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Payment service base URL must use HTTPS in production or when INTERNAL_REQUIRE_TLS=true.", nil)
	}

	kid := strings.TrimSpace(cfg.ActiveKeyID)
	if kid == "" {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Active HMAC key ID is required.", nil)
	}
	secret, ok := cfg.KeyRing[kid]
	if !ok || len(secret) < minHMACSecretLength {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Active HMAC key ID is missing or secret is too short.", nil)
	}
	secretCopy := make([]byte, len(secret))
	copy(secretCopy, secret)

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultPaymentClientTimeout
	}

	maxBody := cfg.MaxResponseBodyBytes
	if maxBody <= 0 {
		maxBody = defaultMaxResponseBodyBytes
	}

	nowFunc := cfg.NowFunc
	if nowFunc == nil {
		nowFunc = time.Now
	}

	client := cfg.HTTPClient
	if client == nil {
		tlsCfg := &tls.Config{
			MinVersion: tls.VersionTLS12,
		}
		var caPEM []byte
		if len(cfg.TLSCAPEM) > 0 {
			caPEM = cfg.TLSCAPEM
		} else if strings.TrimSpace(cfg.TLSCAFile) != "" {
			pemBytes, readErr := os.ReadFile(strings.TrimSpace(cfg.TLSCAFile))
			if readErr != nil {
				return nil, numan_error.NewInternal(numan_error.Errorf("failed to load payment service TLS CA file: %w", readErr))
			}
			caPEM = pemBytes
		}
		if len(caPEM) > 0 {
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(caPEM) {
				return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid payment service TLS CA PEM.", nil)
			}
			tlsCfg.RootCAs = pool
		}

		transport := &http.Transport{
			TLSClientConfig:     tlsCfg,
			MaxIdleConns:        32,
			MaxIdleConnsPerHost: 16,
			IdleConnTimeout:     60 * time.Second,
		}
		client = &http.Client{
			Timeout:   timeout,
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}

	return &HTTPPaymentClient{
		baseURL:              rawBase,
		activeKeyID:          kid,
		activeSecret:         secretCopy,
		httpClient:           client,
		maxResponseBodyBytes: maxBody,
		nowFunc:              nowFunc,
	}, nil
}

// NewHTTPPaymentClientFromEnv builds an HTTPPaymentClient from standard server environment variables:
// PAYMENT_SERVICE_URL, PAYMENT_CMD_HMAC_ACTIVE_KEY_ID, PAYMENT_CMD_HMAC_KEYS,
// and optional PAYMENT_SERVICE_TLS_CA_FILE / PAYMENT_SERVICE_TIMEOUT_MS.
func NewHTTPPaymentClientFromEnv() (*HTTPPaymentClient, error) {
	keyRing, err := ParseHMACKeyRing(os.Getenv("PAYMENT_CMD_HMAC_KEYS"))
	if err != nil {
		return nil, err
	}

	timeout := defaultPaymentClientTimeout
	if rawTimeout := strings.TrimSpace(os.Getenv("PAYMENT_SERVICE_TIMEOUT_MS")); rawTimeout != "" {
		ms, parseErr := strconv.ParseInt(rawTimeout, 10, 64)
		if parseErr != nil || ms <= 0 {
			return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid PAYMENT_SERVICE_TIMEOUT_MS.", nil)
		}
		timeout = time.Duration(ms) * time.Millisecond
	}

	return NewHTTPPaymentClient(HTTPPaymentClientConfig{
		BaseURL:     os.Getenv("PAYMENT_SERVICE_URL"),
		ActiveKeyID: os.Getenv("PAYMENT_CMD_HMAC_ACTIVE_KEY_ID"),
		KeyRing:     keyRing,
		TLSCAFile:   os.Getenv("PAYMENT_SERVICE_TLS_CA_FILE"),
		Timeout:     timeout,
	})
}

// ComputeDirection1Signature computes the canonical v1 HMAC-SHA256 hex digest:
// v1\n<UPPER_METHOD>\n<CANONICAL_PATH>\n<KEY_ID>\n<TIMESTAMP>\n<NONCE>\n<BODY_SHA256>
func ComputeDirection1Signature(method, canonicalPath, keyID, timestamp, nonce, bodySHA256 string, secret []byte) string {
	canonical := fmt.Sprintf(
		"%s\n%s\n%s\n%s\n%s\n%s\n%s",
		billing_models.ContractVersionV1,
		strings.ToUpper(method),
		canonicalPath,
		keyID,
		timestamp,
		nonce,
		bodySHA256,
	)
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(canonical))
	return hex.EncodeToString(mac.Sum(nil))
}

// CreateCheckout initiates a PSP checkout session on serverless/payment/.
func (c *HTTPPaymentClient) CreateCheckout(ctx context.Context, cmd billing_models.CheckoutCommand) (billing_models.CheckoutSession, error) {
	if err := cmd.Validate(); err != nil {
		return billing_models.CheckoutSession{}, err
	}
	var resp billing_models.CheckoutSession
	if err := c.doSignedJSON(ctx, http.MethodPost, EndpointPaymentCheckouts, cmd, &resp); err != nil {
		return billing_models.CheckoutSession{}, err
	}
	if err := resp.Validate(); err != nil {
		return billing_models.CheckoutSession{}, numan_error.NewAppError(
			http.StatusBadGateway,
			numan_error.CodeBillingPaymentGatewayError,
			"Invalid checkout session returned by payment service.",
			err,
		)
	}
	return resp, nil
}

// CancelMandate instructs serverless/payment/ to cancel a mandate on its original provider.
func (c *HTTPPaymentClient) CancelMandate(ctx context.Context, cmd billing_models.CancelMandateCommand) (billing_models.CancelMandateResult, error) {
	if err := cmd.Validate(); err != nil {
		return billing_models.CancelMandateResult{}, err
	}
	var resp billing_models.CancelMandateResult
	if err := c.doSignedJSON(ctx, http.MethodPost, EndpointPaymentMandatesCancel, cmd, &resp); err != nil {
		return billing_models.CancelMandateResult{}, err
	}
	return resp, nil
}

// ChargeMandate initiates an off-session recurring debit against an active mandate on serverless/payment/.
func (c *HTTPPaymentClient) ChargeMandate(ctx context.Context, cmd billing_models.RecurringChargeCommand) (billing_models.RecurringChargeResult, error) {
	if err := cmd.Validate(); err != nil {
		return billing_models.RecurringChargeResult{}, err
	}
	var resp billing_models.RecurringChargeResult
	if err := c.doSignedJSON(ctx, http.MethodPost, EndpointPaymentCharges, cmd, &resp); err != nil {
		return billing_models.RecurringChargeResult{}, err
	}
	return resp, nil
}

// CreateRefund initiates a refund on serverless/payment/ routed to the payment's original provider.
func (c *HTTPPaymentClient) CreateRefund(ctx context.Context, cmd billing_models.RefundCommand) (billing_models.RefundResult, error) {
	if err := cmd.Validate(); err != nil {
		return billing_models.RefundResult{}, err
	}
	var resp billing_models.RefundResult
	if err := c.doSignedJSON(ctx, http.MethodPost, EndpointPaymentRefunds, cmd, &resp); err != nil {
		return billing_models.RefundResult{}, err
	}
	return resp, nil
}

// QueryStatus polls serverless/payment/ for canonical payment or mandate status during active reconciliation.
func (c *HTTPPaymentClient) QueryStatus(ctx context.Context, query billing_models.StatusQuery) (billing_models.StatusResult, error) {
	if err := query.Validate(); err != nil {
		return billing_models.StatusResult{}, err
	}
	var resp billing_models.StatusResult
	if err := c.doSignedJSON(ctx, http.MethodPost, EndpointPaymentStatus, query, &resp); err != nil {
		return billing_models.StatusResult{}, err
	}
	return resp, nil
}

// ProvidersHealth queries serverless/payment/ for provider health and active provider status.
func (c *HTTPPaymentClient) ProvidersHealth(ctx context.Context) (billing_models.ProvidersHealthResponse, error) {
	var resp billing_models.ProvidersHealthResponse
	if err := c.doSignedJSON(ctx, http.MethodGet, EndpointPaymentProvidersHealth, nil, &resp); err != nil {
		return billing_models.ProvidersHealthResponse{}, err
	}
	return resp, nil
}

type paymentServiceErrorEnvelope struct {
	Code    string `json:"code"`
	Error   string `json:"error"`
	Message string `json:"message"`
}

func (c *HTTPPaymentClient) doSignedJSON(ctx context.Context, method, canonicalPath string, payload any, out any) error {
	upperMethod := strings.ToUpper(method)

	var bodyBytes []byte
	if payload != nil {
		var err error
		bodyBytes, err = json.Marshal(payload)
		if err != nil {
			return numan_error.NewInternal(numan_error.Errorf("payment client json marshal failed: %w", err))
		}
	}

	nonceBytes := make([]byte, direction1NonceRandomByteCount)
	if _, err := rand.Read(nonceBytes); err != nil {
		return numan_error.NewInternal(numan_error.Errorf("payment client nonce generation failed: %w", err))
	}
	nonce := hex.EncodeToString(nonceBytes)
	timestamp := strconv.FormatInt(c.nowFunc().UTC().Unix(), 10)

	bodySum := sha256.Sum256(bodyBytes)
	bodySHA256 := hex.EncodeToString(bodySum[:])
	signature := ComputeDirection1Signature(
		upperMethod,
		canonicalPath,
		c.activeKeyID,
		timestamp,
		nonce,
		bodySHA256,
		c.activeSecret,
	)

	var bodyReader io.Reader
	if len(bodyBytes) > 0 {
		bodyReader = bytes.NewReader(bodyBytes)
	}

	req, err := http.NewRequestWithContext(ctx, upperMethod, c.baseURL+canonicalPath, bodyReader)
	if err != nil {
		return numan_error.NewInternal(numan_error.Errorf("payment client build request failed: %w", err))
	}

	if upperMethod == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set(HeaderProtocolVersion, billing_models.ContractVersionV1)
	req.Header.Set(HeaderKeyID, c.activeKeyID)
	req.Header.Set(HeaderTimestamp, timestamp)
	req.Header.Set(HeaderNonce, nonce)
	req.Header.Set(HeaderBodySHA256, bodySHA256)
	req.Header.Set(HeaderSignature, signature)

	start := time.Now()
	resp, err := c.httpClient.Do(req)
	if err != nil {
		numan_log.Error(ctx).
			Method(upperMethod).
			Route(canonicalPath).
			Latency(time.Since(start)).
			Err(err).
			Msg("payment_client_request_failed")
		return numan_error.NewAppError(
			http.StatusBadGateway,
			numan_error.CodeBillingPaymentGatewayError,
			"Payment service request failed.",
			err,
		)
	}
	defer func() { _ = resp.Body.Close() }()

	limited := io.LimitReader(resp.Body, c.maxResponseBodyBytes+1)
	respBytes, err := io.ReadAll(limited)
	if err != nil {
		numan_log.Error(ctx).
			HTTP(upperMethod, canonicalPath, resp.StatusCode).
			Latency(time.Since(start)).
			Err(err).
			Msg("payment_client_read_response_failed")
		return numan_error.NewAppError(
			http.StatusBadGateway,
			numan_error.CodeBillingPaymentGatewayError,
			"Failed to read payment service response.",
			err,
		)
	}
	if int64(len(respBytes)) > c.maxResponseBodyBytes {
		numan_log.Warn(ctx).
			HTTP(upperMethod, canonicalPath, resp.StatusCode).
			Latency(time.Since(start)).
			Msg("payment_client_response_too_large")
		return numan_error.NewAppError(
			http.StatusBadGateway,
			numan_error.CodeBillingPaymentGatewayError,
			"Payment service response exceeded maximum allowed size.",
			nil,
		)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return c.mapStatusError(ctx, upperMethod, canonicalPath, resp.StatusCode, respBytes, time.Since(start))
	}

	if out != nil {
		if err := decodeStrictJSON(respBytes, out); err != nil {
			numan_log.Error(ctx).
				HTTP(upperMethod, canonicalPath, resp.StatusCode).
				Latency(time.Since(start)).
				Err(err).
				Msg("payment_client_decode_response_failed")
			return numan_error.NewAppError(
				http.StatusBadGateway,
				numan_error.CodeBillingPaymentGatewayError,
				"Invalid JSON response from payment service.",
				err,
			)
		}
	}

	return nil
}

func (c *HTTPPaymentClient) mapStatusError(
	ctx context.Context,
	method, canonicalPath string,
	status int,
	respBytes []byte,
	latency time.Duration,
) error {
	var env paymentServiceErrorEnvelope
	_ = json.Unmarshal(respBytes, &env)

	// Log sanitized status & code ONLY; never log raw body, secrets, or signatures.
	numan_log.Warn(ctx).
		HTTP(method, canonicalPath, status).
		Latency(latency).
		Str("remote_error_code", env.Code).
		Msg("payment_client_status_error")

	if status >= 500 {
		return numan_error.NewAppError(
			http.StatusBadGateway,
			numan_error.CodeBillingPaymentGatewayError,
			"Payment service returned an upstream error.",
			nil,
		)
	}

	// Internal HMAC auth rejections (401/403) indicate an infrastructure mismatch, never user-level 401.
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return numan_error.NewAppError(
			http.StatusBadGateway,
			numan_error.CodeBillingPaymentGatewayError,
			"Payment service authentication failed.",
			nil,
		)
	}

	// Sanitized 4xx business error mapping.
	errCode := numan_error.CodeBillingPaymentGatewayError
	if env.Code == numan_error.CodeBillingInvalidProvider {
		errCode = numan_error.CodeBillingInvalidProvider
	}
	return numan_error.NewAppError(
		status,
		errCode,
		"Payment service rejected the billing request.",
		nil,
	)
}

func decodeStrictJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	// Ensure no trailing non-whitespace tokens follow the single JSON document.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return numan_error.New("unexpected trailing tokens in JSON response")
	}
	return nil
}
