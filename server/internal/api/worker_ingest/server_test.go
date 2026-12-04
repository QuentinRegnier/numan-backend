package worker_ingest

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/watermark_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/watermark_ingest_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubIngestRepo struct {
	mu     sync.Mutex
	nonces map[string]bool
	nextID int64
}

func newStubIngestRepo() *stubIngestRepo {
	return &stubIngestRepo{nonces: make(map[string]bool), nextID: 1}
}

func (r *stubIngestRepo) AllocateLeasePG(_ context.Context, leaseID, dc string, blockSize, ttlMs int64, _ string) (watermark_models.LeaseOutput, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	start := r.nextID
	end := start + blockSize - 1
	r.nextID = end + 1
	now := time.Now().UTC()
	return watermark_models.LeaseOutput{
		LeaseID: leaseID, DatacenterID: dc, StartID: start, EndID: end,
		IssuedAt: now.Format(time.RFC3339), ExpiresAt: now.Add(time.Duration(ttlMs) * time.Millisecond).Format(time.RFC3339),
	}, nil
}

func (r *stubIngestRepo) ResolveDeliveryPG(_ context.Context, in watermark_models.ResolveDeliveryInput) (watermark_models.ResolveDeliveryOutput, error) {
	return watermark_models.ResolveDeliveryOutput{
		WatermarkID: in.CandidateWatermarkID, MediaID: in.MediaID, MediaVersionOrETag: in.MediaVersionOrETag,
		AuthorID: in.AuthorID, RecipientID: in.RecipientID, ContextType: in.ContextType, ContextID: in.ContextID,
		Status: watermark_models.DeliveryStatusResolved, DatacenterID: in.DatacenterID, CreatedNew: true,
	}, nil
}

func (r *stubIngestRepo) GetCachedLease(_ context.Context, _, _ string) (*watermark_models.LeaseOutput, bool, error) {
	return nil, false, nil
}
func (r *stubIngestRepo) CacheLease(_ context.Context, _, _ string, _ watermark_models.LeaseOutput, _ time.Duration) error {
	return nil
}
func (r *stubIngestRepo) ClaimRenderRequest(_ context.Context, _, _ string, _ time.Duration) (bool, error) {
	return true, nil
}
func (r *stubIngestRepo) EnqueueRenderEvent(_ context.Context, _ watermark_models.WatermarkDeliveryRenderEventPayload) error {
	return nil
}
func (r *stubIngestRepo) ClaimNonce(_ context.Context, dc, nonce string, _ time.Duration) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	k := dc + ":" + nonce
	if r.nonces[k] {
		return false, nil
	}
	r.nonces[k] = true
	return true, nil
}

func makeSignedIngestRequest(t *testing.T, path, secret, kid, dc, nonce string, ts int64, body []byte) *http.Request {
	t.Helper()
	sum := sha256.Sum256(body)
	digest := hex.EncodeToString(sum[:])
	tsStr := strconv.FormatInt(ts, 10)
	canonical := BuildCanonicalSignatureInput(http.MethodPost, path, tsStr, nonce, dc, digest)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(canonical))
	sig := hex.EncodeToString(mac.Sum(nil))

	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderKeyID, kid)
	req.Header.Set(HeaderTimestamp, tsStr)
	req.Header.Set(HeaderNonce, nonce)
	req.Header.Set(HeaderBodySHA256, digest)
	req.Header.Set(HeaderDatacenter, dc)
	req.Header.Set(HeaderSignature, sig)
	return req
}

func TestWorkerIngestServer_AuthReplayTamperLocalityAndLimits(t *testing.T) {
	const secret = "dedicated-worker-ingest-secret-1234567890"
	repo := newStubIngestRepo()
	svc := watermark_ingest_service.NewService("fr-par", "worker-0", repo)
	srv := NewServer(svc, map[string][]byte{"ingest-v1": []byte(secret)})
	mux := srv.Handler()

	now := time.Now().UTC().Unix()
	leaseBody, _ := json.Marshal(watermark_models.AllocateLeaseInput{
		SchemaVersion: 1, RequestID: "req-1234567890", DatacenterID: "fr-par", BlockSize: 100,
	})

	// 1. Valid signed request -> 200 OK
	reqOK := makeSignedIngestRequest(t, PathIDLeases, secret, "ingest-v1", "fr-par", "nonce-0000000000000001", now, leaseBody)
	wOK := httptest.NewRecorder()
	mux.ServeHTTP(wOK, reqOK)
	require.Equal(t, http.StatusOK, wOK.Code)

	// 2. Replay of exact same nonce -> 403 Forbidden
	reqReplay := makeSignedIngestRequest(t, PathIDLeases, secret, "ingest-v1", "fr-par", "nonce-0000000000000001", now, leaseBody)
	wReplay := httptest.NewRecorder()
	mux.ServeHTTP(wReplay, reqReplay)
	assert.Equal(t, http.StatusForbidden, wReplay.Code)

	// 3. Tampered body (header digest mismatch) -> 401 Unauthorized
	reqTamper := makeSignedIngestRequest(t, PathIDLeases, secret, "ingest-v1", "fr-par", "nonce-0000000000000002", now, leaseBody)
	reqTamper.Body = httptest.NewRequest(http.MethodPost, PathIDLeases, strings.NewReader(`{"schema_version":1,"request_id":"tampered-1234","datacenter_id":"fr-par","block_size":999}`)).Body
	wTamper := httptest.NewRecorder()
	mux.ServeHTTP(wTamper, reqTamper)
	assert.Equal(t, http.StatusUnauthorized, wTamper.Code)

	// 4. Datacenter mismatch -> 403 Forbidden
	reqWrongDC := makeSignedIngestRequest(t, PathIDLeases, secret, "ingest-v1", "de-fra", "nonce-0000000000000003", now, leaseBody)
	wWrongDC := httptest.NewRecorder()
	mux.ServeHTTP(wWrongDC, reqWrongDC)
	assert.Equal(t, http.StatusForbidden, wWrongDC.Code)

	// 5. Expired timestamp -> 401 Unauthorized
	reqExpired := makeSignedIngestRequest(t, PathIDLeases, secret, "ingest-v1", "fr-par", "nonce-0000000000000004", now-120, leaseBody)
	wExpired := httptest.NewRecorder()
	mux.ServeHTTP(wExpired, reqExpired)
	assert.Equal(t, http.StatusUnauthorized, wExpired.Code)

	// 6. Unknown JSON field rejected -> 400 Bad Request
	unknownBody := []byte(`{"schema_version":1,"request_id":"req-unknown-1234","datacenter_id":"fr-par","block_size":10,"evil":"x"}`)
	reqUnknown := makeSignedIngestRequest(t, PathIDLeases, secret, "ingest-v1", "fr-par", "nonce-0000000000000005", now, unknownBody)
	wUnknown := httptest.NewRecorder()
	mux.ServeHTTP(wUnknown, reqUnknown)
	assert.Equal(t, http.StatusBadRequest, wUnknown.Code)

	// 7. Unknown schema_version rejected -> 400 Bad Request
	badSchemaBody := []byte(`{"schema_version":99,"request_id":"req-schema-1234","datacenter_id":"fr-par","block_size":10}`)
	reqBadSchema := makeSignedIngestRequest(t, PathIDLeases, secret, "ingest-v1", "fr-par", "nonce-0000000000000006", now, badSchemaBody)
	wBadSchema := httptest.NewRecorder()
	mux.ServeHTTP(wBadSchema, reqBadSchema)
	assert.Equal(t, http.StatusBadRequest, wBadSchema.Code)

	// 8. Normal public client REST API routes are NEVER mounted on worker-ingest
	wClient := httptest.NewRecorder()
	mux.ServeHTTP(wClient, httptest.NewRequest(http.MethodPost, "/api/v12/media/sign", nil))
	assert.Equal(t, http.StatusNotFound, wClient.Code)
}
