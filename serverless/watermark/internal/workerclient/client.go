package workerclient

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	SchemaVersionV1      = 1
	PathIDLeases         = "/internal/watermark/v1/id-leases"
	PathResolve          = "/internal/watermark/v1/resolve"
	PathRenderEvents     = "/internal/watermark/v1/render-events"
	HeaderKeyID          = "X-Numan-Key-Id"
	HeaderTimestamp      = "X-Numan-Timestamp"
	HeaderNonce          = "X-Numan-Nonce"
	HeaderBodySHA256     = "X-Numan-Body-SHA256"
	HeaderDatacenter     = "X-Numan-Datacenter"
	HeaderSignature      = "X-Numan-Signature"
	maxResponseBodyBytes = 64 << 10 // 64 KiB
)

// LeaseRequest requests a bounded, non-overlapping 61-bit HiLo ID range from the local worker.
type LeaseRequest struct {
	SchemaVersion int    `json:"schema_version"`
	RequestID     string `json:"request_id"`
	DatacenterID  string `json:"datacenter_id"`
	BlockSize     int64  `json:"block_size"`
	TTLSeconds    int64  `json:"ttl_seconds,omitempty"`
}

// LeaseResponse is returned by POST /internal/watermark/v1/id-leases.
type LeaseResponse struct {
	LeaseID      string `json:"lease_id"`
	DatacenterID string `json:"datacenter_id"`
	StartID      int64  `json:"start_id"`
	EndID        int64  `json:"end_id"`
	IssuedAt     string `json:"issued_at"`
	ExpiresAt    string `json:"expires_at"`
}

// ResolveRequest resolves a stable canonical delivery identity against a candidate 61-bit ID.
type ResolveRequest struct {
	SchemaVersion        int    `json:"schema_version"`
	RequestID            string `json:"request_id"`
	DatacenterID         string `json:"datacenter_id"`
	CandidateWatermarkID int64  `json:"candidate_watermark_id"`
	MediaID              int64  `json:"media_id"`
	MediaVersionOrETag   string `json:"media_version_or_etag"`
	AuthorID             int64  `json:"author_id"`
	RecipientID          int64  `json:"recipient_id"`
	ContextType          int16  `json:"context_type"`
	ContextID            int64  `json:"context_id"`
	IdempotencyKey       string `json:"idempotency_key"`
	IssuedAtMs           int64  `json:"issued_at_ms"`
}

// ResolveResponse contains the authoritative PostgreSQL-backed canonical watermark ID.
type ResolveResponse struct {
	WatermarkID  int64  `json:"watermark_id"`
	DatacenterID string `json:"datacenter_id"`
	Status       int16  `json:"status"`
	CreatedNew   bool   `json:"created_new"`
}

// RenderEventRequest reports non-critical post-render telemetry asynchronously to the local worker.
type RenderEventRequest struct {
	SchemaVersion int    `json:"schema_version"`
	RequestID     string `json:"request_id"`
	DatacenterID  string `json:"datacenter_id"`
	WatermarkID   int64  `json:"watermark_id"`
	MediaID       int64  `json:"media_id"`
	RecipientID   int64  `json:"recipient_id"`
	RenderedAtMs  int64  `json:"rendered_at_ms"`
	DurationMs    int32  `json:"duration_ms"`
	Status        int16  `json:"status"` // 2=rendered, 3=failed
	ErrorCode     string `json:"error_code,omitempty"`
}

// IngestAPI abstracts worker-ingest operations for clean testing.
type IngestAPI interface {
	AllocateLease(ctx context.Context, blockSize int64) (*LeaseResponse, error)
	ResolveDelivery(ctx context.Context, req ResolveRequest) (*ResolveResponse, error)
	SendRenderEvent(ctx context.Context, req RenderEventRequest) error
}

// HTTPClient sends authenticated, replay-protected, datacenter-bound commands to the local
// ClusterIP worker-ingest Service (never routed through public Traefik).
type HTTPClient struct {
	baseURL      string
	datacenterID string
	keyID        string
	secret       []byte
	httpClient   *http.Client
	nowFn        func() time.Time
}

// NewHTTPClient creates a new authenticated local worker-ingest HTTP client.
func NewHTTPClient(baseURL, datacenterID, keyID, secret string, timeout time.Duration) (*HTTPClient, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	datacenterID = strings.ToLower(strings.TrimSpace(datacenterID))
	keyID = strings.TrimSpace(keyID)
	if baseURL == "" || datacenterID == "" || keyID == "" || len(secret) < 16 {
		return nil, errors.New("workerclient requires baseURL, datacenterID, keyID, and secret (>=16 chars)")
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return &HTTPClient{
		baseURL:      baseURL,
		datacenterID: datacenterID,
		keyID:        keyID,
		secret:       []byte(secret),
		httpClient: &http.Client{
			Timeout: timeout,
		},
		nowFn: time.Now,
	}, nil
}

// BuildCanonicalSignatureInput constructs the exact string signed by both watermark and worker-ingest.
func BuildCanonicalSignatureInput(method, path, timestamp, nonce, datacenter, bodySHA256 string) string {
	return fmt.Sprintf("v1\n%s\n%s\n%s\n%s\n%s\n%s",
		strings.ToUpper(method),
		path,
		timestamp,
		nonce,
		strings.ToLower(strings.TrimSpace(datacenter)),
		strings.ToLower(strings.TrimSpace(bodySHA256)),
	)
}

// SignRequest computes the HMAC-SHA256 hex digest over the canonical request fields.
func SignRequest(secret []byte, method, path, timestamp, nonce, datacenter, bodySHA256 string) string {
	canonical := BuildCanonicalSignatureInput(method, path, timestamp, nonce, datacenter, bodySHA256)
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(canonical))
	return hex.EncodeToString(mac.Sum(nil))
}

func (c *HTTPClient) AllocateLease(ctx context.Context, blockSize int64) (*LeaseResponse, error) {
	reqPayload := LeaseRequest{
		SchemaVersion: SchemaVersionV1,
		RequestID:     newRandomHex(16),
		DatacenterID:  c.datacenterID,
		BlockSize:     blockSize,
		TTLSeconds:    3600,
	}
	var resp LeaseResponse
	if err := c.postJSON(ctx, PathIDLeases, reqPayload, &resp); err != nil {
		return nil, err
	}
	if !strings.EqualFold(resp.DatacenterID, c.datacenterID) {
		return nil, fmt.Errorf("worker lease datacenter mismatch: got %q, want %q", resp.DatacenterID, c.datacenterID)
	}
	return &resp, nil
}

func (c *HTTPClient) ResolveDelivery(ctx context.Context, req ResolveRequest) (*ResolveResponse, error) {
	req.SchemaVersion = SchemaVersionV1
	req.DatacenterID = c.datacenterID
	if req.RequestID == "" {
		req.RequestID = newRandomHex(16)
	}
	var resp ResolveResponse
	if err := c.postJSON(ctx, PathResolve, req, &resp); err != nil {
		return nil, err
	}
	if !strings.EqualFold(resp.DatacenterID, c.datacenterID) {
		return nil, fmt.Errorf("worker resolve datacenter mismatch: got %q, want %q", resp.DatacenterID, c.datacenterID)
	}
	return &resp, nil
}

func (c *HTTPClient) SendRenderEvent(ctx context.Context, req RenderEventRequest) error {
	req.SchemaVersion = SchemaVersionV1
	req.DatacenterID = c.datacenterID
	if req.RequestID == "" {
		req.RequestID = newRandomHex(16)
	}
	return c.postJSON(ctx, PathRenderEvents, req, nil)
}

func (c *HTTPClient) postJSON(ctx context.Context, path string, payload any, out any) error {
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal worker request: %w", err)
	}

	sum := sha256.Sum256(bodyBytes)
	bodyDigest := hex.EncodeToString(sum[:])
	ts := strconv.FormatInt(c.nowFn().UTC().Unix(), 10)
	nonce := newRandomHex(16)
	sig := SignRequest(c.secret, http.MethodPost, path, ts, nonce, c.datacenterID, bodyDigest)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(bodyBytes))
	if err != nil {
		return fmt.Errorf("build worker request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderKeyID, c.keyID)
	req.Header.Set(HeaderTimestamp, ts)
	req.Header.Set(HeaderNonce, nonce)
	req.Header.Set(HeaderBodySHA256, bodyDigest)
	req.Header.Set(HeaderDatacenter, c.datacenterID)
	req.Header.Set(HeaderSignature, sig)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("worker-ingest %s failed: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
	if err != nil {
		return fmt.Errorf("read worker-ingest response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("worker-ingest %s returned status %d", path, resp.StatusCode)
	}
	if out != nil {
		if err := json.Unmarshal(respBody, out); err != nil {
			return fmt.Errorf("decode worker-ingest %s response: %w", path, err)
		}
	}
	return nil
}

func newRandomHex(numBytes int) string {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b)
}
