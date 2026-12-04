package workerclient

import (
	"context"
	"errors"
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
			id, errRes := coord.ResolveCanonicalWatermarkID(ctx, scope, 42, "jti-1", time.Now().UnixMilli())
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
	_, errRes := coord.ResolveCanonicalWatermarkID(context.Background(), scope, 10, "jti-fail", time.Now().UnixMilli())
	assert.Error(t, errRes, "must fail closed when no lease is available")

	fake.leaseErr = nil
	fake.resolveErr = errors.New("postgres down")
	_, errRes = coord.ResolveCanonicalWatermarkID(context.Background(), scope, 10, "jti-fail-2", time.Now().UnixMilli())
	assert.Error(t, errRes, "must fail closed when canonical resolve fails (never return unresolved candidate)")
}
