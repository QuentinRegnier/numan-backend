// Package ingestclient implements the Direction-2 HMAC v1 authenticated HTTP
// client that forwards normalized CanonicalWebhookEvent records from
// serverless/payment/ to server/'s /internal/payment/v1/webhooks/ingest endpoint.
package ingestclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/auth"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/contract"
	"github.com/QuentinRegnier/numan-backend/serverless/payment/internal/observability"
)

const (
	// IngestPath is the canonical server/ internal webhook ingest endpoint path.
	IngestPath = "/internal/payment/v1/webhooks/ingest"

	maxAckBodyBytes = 64 * 1024 // 64 KiB cap on ingest responses
)

var (
	// ErrTransientIngest signals a retryable failure (network, timeout, 429, 5xx) so
	// serverless/payment returns HTTP 503 to the PSP and preserves at-least-once delivery.
	ErrTransientIngest = errors.New("transient ingest failure")
	// ErrPermanentIngest signals a non-retryable client/contract rejection (4xx != 429).
	ErrPermanentIngest = errors.New("permanent ingest rejection")
)

// Forwarder abstracts canonical webhook forwarding to server/ for unit testing.
type Forwarder interface {
	ForwardEvent(ctx context.Context, evt contract.CanonicalWebhookEvent) (contract.WebhookIngestAck, error)
}

// Client signs and dispatches CanonicalWebhookEvent payloads over Direction-2 HMAC v1.
type Client struct {
	baseURL    string
	signer     *auth.Signer
	httpClient *http.Client
}

// NewClient creates an authenticated Direction-2 ingest forwarder client with optional custom TLS CA.
func NewClient(baseURL string, signer *auth.Signer, timeout time.Duration, caFile string) (*Client, error) {
	trimmedURL := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmedURL == "" {
		return nil, errors.New("payment ingest base URL is required")
	}
	if signer == nil {
		return nil, errors.New("direction-2 HMAC signer is required")
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if strings.TrimSpace(caFile) != "" {
		pemBytes, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("read internal TLS CA file: %w", err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, errors.New("failed to parse PEM certificates from internal TLS CA file")
		}
		tlsCfg.RootCAs = pool
	}
	transport.TLSClientConfig = tlsCfg

	return &Client{
		baseURL: trimmedURL,
		signer:  signer,
		httpClient: &http.Client{
			Timeout:   timeout,
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// ForwardEvent validates, signs, and sends evt to server/'s ingest endpoint.
// Returns nil error ONLY when server/ responds 200 OK with a valid WebhookIngestAck
// confirming durable PostgreSQL commit.
func (c *Client) ForwardEvent(ctx context.Context, evt contract.CanonicalWebhookEvent) (contract.WebhookIngestAck, error) {
	if err := evt.Validate(); err != nil {
		return contract.WebhookIngestAck{}, fmt.Errorf("%w: %v", ErrPermanentIngest, err)
	}
	body, err := json.Marshal(evt)
	if err != nil {
		return contract.WebhookIngestAck{}, fmt.Errorf("%w: marshal event: %v", ErrPermanentIngest, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+IngestPath, bytes.NewReader(body))
	if err != nil {
		return contract.WebhookIngestAck{}, fmt.Errorf("%w: build request: %v", ErrPermanentIngest, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if traceID := observability.TraceIDFromContext(ctx); traceID != "" {
		req.Header.Set("X-Trace-ID", traceID)
	}
	if err := c.signer.SignRequest(req, body); err != nil {
		return contract.WebhookIngestAck{}, fmt.Errorf("%w: sign request: %v", ErrPermanentIngest, err)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return contract.WebhookIngestAck{}, fmt.Errorf("%w: %v", ErrTransientIngest, err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxAckBodyBytes))
	if err != nil {
		return contract.WebhookIngestAck{}, fmt.Errorf("%w: read ingest response: %v", ErrTransientIngest, err)
	}

	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return contract.WebhookIngestAck{}, fmt.Errorf("%w: ingest returned status %d", ErrTransientIngest, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return contract.WebhookIngestAck{}, fmt.Errorf("%w: ingest returned status %d", ErrPermanentIngest, resp.StatusCode)
	}

	var ack contract.WebhookIngestAck
	if err := json.Unmarshal(respBytes, &ack); err != nil {
		return contract.WebhookIngestAck{}, fmt.Errorf("%w: decode ingest ack: %v", ErrTransientIngest, err)
	}
	if err := ack.Validate(); err != nil {
		return contract.WebhookIngestAck{}, fmt.Errorf("%w: invalid ingest ack: %v", ErrTransientIngest, err)
	}
	if ack.EventID != evt.EventID {
		return contract.WebhookIngestAck{}, fmt.Errorf("%w: ingest ack event_id mismatch", ErrTransientIngest)
	}
	if ack.Provider != evt.Provider {
		return contract.WebhookIngestAck{}, fmt.Errorf("%w: ingest ack provider mismatch", ErrTransientIngest)
	}
	return ack, nil
}
