package workerclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/serverless/watermark/internal/observability"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeIngestAPI struct {
	mu           sync.Mutex
	nextStart    int64
	leasesIssued int
	leaseErr     error
	resolveErr   error
	canonical    map[DeliveryScope]int64
	resolveCalls atomic.Int32
	renderEvents []RenderEventRequest
}

func newFakeIngestAPI() *fakeIngestAPI {
	return &fakeIngestAPI{
		nextStart: 100,
		canonical: make(map[DeliveryScope]int64),
	}
}

func (f *fakeIngestAPI) AllocateLease(_ context.Context, blockSize int64) (*LeaseResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.leaseErr != nil {
		return nil, f.leaseErr
	}
	start := f.nextStart
	end := start + blockSize - 1
	f.nextStart = end + 1
	f.leasesIssued++
	return &LeaseResponse{
		LeaseID:      "lease-test",
		DatacenterID: "fr-par",
		StartID:      start,
		EndID:        end,
		IssuedAt:     time.Now().UTC().Format(time.RFC3339),
		ExpiresAt:    time.Now().UTC().Add(1 * time.Hour).Format(time.RFC3339),
	}, nil
}

func (f *fakeIngestAPI) ResolveDelivery(_ context.Context, req ResolveRequest) (*ResolveResponse, error) {
	f.resolveCalls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.resolveErr != nil {
		return nil, f.resolveErr
	}
	scope := DeliveryScope{
		MediaID:            req.MediaID,
		MediaVersionOrETag: req.MediaVersionOrETag,
		RecipientID:        req.RecipientID,
		ContextType:        req.ContextType,
		ContextID:          req.ContextID,
	}
	if existing, ok := f.canonical[scope]; ok {
		return &ResolveResponse{WatermarkID: existing, DatacenterID: "fr-par", Status: 1, CreatedNew: false}, nil
	}
	f.canonical[scope] = req.CandidateWatermarkID
	return &ResolveResponse{WatermarkID: req.CandidateWatermarkID, DatacenterID: "fr-par", Status: 1, CreatedNew: true}, nil
}

func (f *fakeIngestAPI) SendRenderEvent(_ context.Context, req RenderEventRequest) error {
	f.mu.Lock()
	f.renderEvents = append(f.renderEvents, req)
	f.mu.Unlock()
	return nil
}

func TestCoordinator_NonOverlappingHiLoLeasesAndConcurrentCanonicalResolution(t *testing.T) {
	fake := newFakeIngestAPI()
	coord, err := NewCoordinator(fake, 5, 0.2, time.Minute, 100, 16, observability.NewMetrics("fr-par"), observability.NewLogger(nil, "error", "fr-par"))
	require.NoError(t, err)
	defer coord.Close()

	ctx := context.Background()

	// Allocate 12 candidate IDs across multiple lease blocks -> strictly unique, non-overlapping.
	seen := make(map[int64]bool)
	for i := 0; i < 12; i++ {
		id, errID := coord.NextCandidateID(ctx)
		require.NoError(t, errID)
		assert.False(t, seen[id], "duplicate candidate ID %d", id)
		assert.Greater(t, id, int64(0))
		assert.LessOrEqual(t, id, MaxWatermarkID61Bit)
		seen[id] = true
	}

	// Concurrent requests for the exact same DeliveryScope must coalesce and return ONE canonical ID.
	scope := DeliveryScope{MediaID: 555, MediaVersionOrETag: "v1:1", RecipientID: 77, ContextType: 1, ContextID: 88}
	const workers = 16
	results := make([]int64, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id, errRes := coord.ResolveCanonicalWatermarkID(ctx, scope, 42, "jti-1", time.Now().UnixMilli(), 0)
			require.NoError(t, errRes)
			results[idx] = id
		}(i)
	}
	wg.Wait()

	for i := 1; i < workers; i++ {
		assert.Equal(t, results[0], results[i], "all concurrent callers must receive the single canonical ID")
	}
	assert.Equal(t, int32(1), fake.resolveCalls.Load(), "single-flight must prevent redundant resolve RPCs")
}

func TestCoordinator_FailsClosedOnLeaseOrResolveFailure(t *testing.T) {
	fake := newFakeIngestAPI()
	fake.leaseErr = errors.New("worker-ingest unavailable")
	coord, err := NewCoordinator(fake, 10, 0.2, time.Minute, 100, 16, observability.NewMetrics("fr-par"), observability.NewLogger(nil, "error", "fr-par"))
	require.NoError(t, err)
	defer coord.Close()

	scope := DeliveryScope{MediaID: 1, MediaVersionOrETag: "v1:1", RecipientID: 2, ContextType: 0, ContextID: 0}
	_, errRes := coord.ResolveCanonicalWatermarkID(context.Background(), scope, 10, "jti-fail", time.Now().UnixMilli(), 0)
	assert.Error(t, errRes, "must fail closed when no lease is available")

	fake.leaseErr = nil
	fake.resolveErr = errors.New("postgres down")
	_, errRes = coord.ResolveCanonicalWatermarkID(context.Background(), scope, 10, "jti-fail-2", time.Now().UnixMilli(), 0)
	assert.Error(t, errRes, "must fail closed when canonical resolve fails (never return unresolved candidate)")
}

func TestCoordinator_ColdStartLeaseSingleFlight(t *testing.T) {
	fake := newFakeIngestAPI()
	coord, err := NewCoordinator(fake, 50, 0.2, time.Minute, 100, 16, observability.NewMetrics("fr-par"), observability.NewLogger(nil, "error", "fr-par"))
	require.NoError(t, err)
	defer coord.Close()

	const workers = 16
	ids := make([]int64, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id, errID := coord.NextCandidateID(context.Background())
			require.NoError(t, errID)
			ids[idx] = id
		}(i)
	}
	wg.Wait()

	seen := make(map[int64]bool, workers)
	for _, id := range ids {
		assert.False(t, seen[id], "duplicate candidate ID %d", id)
		seen[id] = true
	}
	fake.mu.Lock()
	issued := fake.leasesIssued
	fake.mu.Unlock()
	assert.Equal(t, 1, issued, "concurrent cold-start callers should coalesce into a single lease RPC")
}

func TestHTTPClient_SignedHeadersAndDatacenterMismatchRejection(t *testing.T) {
	const (
		secret = "super-secret-worker-ingest-key-01"
		keyID  = "ingest-v1"
		dc     = "fr-par"
	)

	var responseDC = dc
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)

		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, keyID, r.Header.Get(HeaderKeyID))
		assert.Equal(t, dc, r.Header.Get(HeaderDatacenter))
		assert.NotEmpty(t, r.Header.Get(HeaderTimestamp))
		assert.NotEmpty(t, r.Header.Get(HeaderNonce))
		assert.NotEmpty(t, r.Header.Get(HeaderBodySHA256))

		sum := sha256.Sum256(body)
		expectedHash := hex.EncodeToString(sum[:])
		expectedSig := SignRequest(
			[]byte(secret),
			r.Method,
			r.URL.Path,
			r.Header.Get(HeaderTimestamp),
			r.Header.Get(HeaderNonce),
			r.Header.Get(HeaderDatacenter),
			expectedHash,
		)
		assert.Equal(t, expectedHash, r.Header.Get(HeaderBodySHA256))
		assert.Equal(t, expectedSig, r.Header.Get(HeaderSignature))

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case PathIDLeases:
			_ = json.NewEncoder(w).Encode(LeaseResponse{
				LeaseID:      "lease-http-1",
				DatacenterID: responseDC,
				StartID:      1,
				EndID:        100,
				IssuedAt:     time.Now().UTC().Format(time.RFC3339),
				ExpiresAt:    time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			})
		case PathResolve:
			_ = json.NewEncoder(w).Encode(ResolveResponse{
				WatermarkID:  42,
				DatacenterID: responseDC,
				Status:       1,
				CreatedNew:   true,
			})
		case PathRenderEvents:
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli, err := NewHTTPClient(srv.URL, dc, keyID, secret, 2*time.Second)
	require.NoError(t, err)

	lease, err := cli.AllocateLease(context.Background(), 100)
	require.NoError(t, err)
	assert.Equal(t, int64(1), lease.StartID)

	res, err := cli.ResolveDelivery(context.Background(), ResolveRequest{
		CandidateWatermarkID: 42,
		MediaID:              10,
		MediaVersionOrETag:   "v1:1",
		AuthorID:             1,
		RecipientID:          2,
		ContextType:          1,
		ContextID:            3,
		IdempotencyKey:       "jti-http",
		IssuedAtMs:           time.Now().UnixMilli(),
	})
	require.NoError(t, err)
	assert.Equal(t, int64(42), res.WatermarkID)

	require.NoError(t, cli.SendRenderEvent(context.Background(), RenderEventRequest{
		WatermarkID:  42,
		MediaID:      10,
		RecipientID:  2,
		RenderedAtMs: time.Now().UnixMilli(),
		Status:       2,
	}))

	// Response from a mismatched datacenter must be rejected.
	responseDC = "de-ber"
	_, err = cli.AllocateLease(context.Background(), 100)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "datacenter")

	_, err = cli.ResolveDelivery(context.Background(), ResolveRequest{
		CandidateWatermarkID: 43,
		MediaID:              10,
		MediaVersionOrETag:   "v1:1",
		AuthorID:             1,
		RecipientID:          2,
		ContextType:          1,
		ContextID:            3,
		IdempotencyKey:       "jti-http-2",
		IssuedAtMs:           time.Now().UnixMilli(),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "datacenter")
}
