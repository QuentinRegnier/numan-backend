package watermark_ingest_service

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/watermark_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type scopeKey struct {
	mediaID     int64
	version     string
	recipientID int64
	contextType int16
	contextID   int64
}

type fakeRepo struct {
	mu           sync.Mutex
	nextID       int64
	leases       map[string]watermark_models.LeaseOutput
	deliveries   map[scopeKey]watermark_models.ResolveDeliveryOutput
	nonces       map[string]bool
	renderReqs   map[string]bool
	enqueued     []watermark_models.WatermarkDeliveryRenderEventPayload
	pgLeaseCalls int
}

func newFakeRepo(startID int64) *fakeRepo {
	return &fakeRepo{
		nextID:     startID,
		leases:     make(map[string]watermark_models.LeaseOutput),
		deliveries: make(map[scopeKey]watermark_models.ResolveDeliveryOutput),
		nonces:     make(map[string]bool),
		renderReqs: make(map[string]bool),
	}
}

func (f *fakeRepo) AllocateLeasePG(_ context.Context, leaseID, dc string, blockSize, ttlMs int64, _ string) (watermark_models.LeaseOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pgLeaseCalls++
	start := f.nextID
	end := start + blockSize - 1
	if end > watermark_models.MaxWatermarkID61Bit || end < start {
		return watermark_models.LeaseOutput{}, numan_error.NewAppError(http.StatusServiceUnavailable, numan_error.CodeWatermarkLeaseExhausted, "exhausted", nil)
	}
	f.nextID = end + 1
	now := time.Now().UTC()
	return watermark_models.LeaseOutput{
		LeaseID:      leaseID,
		DatacenterID: dc,
		StartID:      start,
		EndID:        end,
		IssuedAt:     now.Format(time.RFC3339),
		ExpiresAt:    now.Add(time.Duration(ttlMs) * time.Millisecond).Format(time.RFC3339),
	}, nil
}

func (f *fakeRepo) ResolveDeliveryPG(_ context.Context, in watermark_models.ResolveDeliveryInput) (watermark_models.ResolveDeliveryOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := scopeKey{in.MediaID, in.MediaVersionOrETag, in.RecipientID, in.ContextType, in.ContextID}
	if existing, ok := f.deliveries[k]; ok {
		existing.CreatedNew = false
		return existing, nil
	}
	rec := watermark_models.ResolveDeliveryOutput{
		WatermarkID:        in.CandidateWatermarkID,
		MediaID:            in.MediaID,
		MediaVersionOrETag: in.MediaVersionOrETag,
		AuthorID:           in.AuthorID,
		RecipientID:        in.RecipientID,
		ContextType:        in.ContextType,
		ContextID:          in.ContextID,
		Status:             watermark_models.DeliveryStatusResolved,
		DatacenterID:       in.DatacenterID,
		CreatedNew:         true,
	}
	f.deliveries[k] = rec
	return rec, nil
}

func (f *fakeRepo) GetCachedLease(_ context.Context, dc, reqID string) (*watermark_models.LeaseOutput, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.leases[dc+":"+reqID]
	if !ok {
		return nil, false, nil
	}
	return &v, true, nil
}

func (f *fakeRepo) CacheLease(_ context.Context, dc, reqID string, lease watermark_models.LeaseOutput, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.leases[dc+":"+reqID] = lease
	return nil
}

func (f *fakeRepo) ClaimRenderRequest(_ context.Context, dc, reqID string, _ time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := dc + ":" + reqID
	if f.renderReqs[k] {
		return false, nil
	}
	f.renderReqs[k] = true
	return true, nil
}

func (f *fakeRepo) EnqueueRenderEvent(_ context.Context, payload watermark_models.WatermarkDeliveryRenderEventPayload) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.enqueued = append(f.enqueued, payload)
	return nil
}

func (f *fakeRepo) ClaimNonce(_ context.Context, dc, nonce string, _ time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := dc + ":" + nonce
	if f.nonces[k] {
		return false, nil
	}
	f.nonces[k] = true
	return true, nil
}

func TestService_LeaseIdempotencyNonOverlapAnd61BitCeiling(t *testing.T) {
	ctx := context.Background()
	repo := newFakeRepo(1)
	svc := NewService("fr-par", "worker-0", repo)

	// 1. Same request_id retry returns exact same lease without allocating a second range.
	l1, err := svc.AllocateLease(ctx, watermark_models.AllocateLeaseInput{
		SchemaVersion: 1, RequestID: "req-lease-0001", DatacenterID: "fr-par", BlockSize: 1000,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1), l1.StartID)
	assert.Equal(t, int64(1000), l1.EndID)

	l1Retry, err := svc.AllocateLease(ctx, watermark_models.AllocateLeaseInput{
		SchemaVersion: 1, RequestID: "req-lease-0001", DatacenterID: "fr-par", BlockSize: 1000,
	})
	require.NoError(t, err)
	assert.Equal(t, l1, l1Retry)
	assert.Equal(t, 1, repo.pgLeaseCalls)

	// 2. Different request_id allocates strictly non-overlapping range.
	l2, err := svc.AllocateLease(ctx, watermark_models.AllocateLeaseInput{
		SchemaVersion: 1, RequestID: "req-lease-0002", DatacenterID: "fr-par", BlockSize: 500,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1001), l2.StartID)
	assert.Equal(t, int64(1500), l2.EndID)

	// 3. Datacenter mismatch rejected with 403 DATACENTER_MISMATCH.
	_, errDC := svc.AllocateLease(ctx, watermark_models.AllocateLeaseInput{
		SchemaVersion: 1, RequestID: "req-lease-0003", DatacenterID: "de-fra", BlockSize: 500,
	})
	require.Error(t, errDC)
	appErr, ok := numan_error.AsAppError(errDC)
	require.True(t, ok)
	assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeDatacenterMismatch, appErr.Code)

	// 4. Exhaustion past 2^61 - 1 fails closed.
	nearMaxRepo := newFakeRepo(watermark_models.MaxWatermarkID61Bit - 5)
	nearMaxSvc := NewService("fr-par", "worker-0", nearMaxRepo)
	_, errExhaust := nearMaxSvc.AllocateLease(ctx, watermark_models.AllocateLeaseInput{
		SchemaVersion: 1, RequestID: "req-lease-exhaust", DatacenterID: "fr-par", BlockSize: 100,
	})
	require.Error(t, errExhaust)
	appErrEx, ok := numan_error.AsAppError(errExhaust)
	require.True(t, ok)
	assert.Equal(t, numan_error.CodeWatermarkLeaseExhausted, appErrEx.Code)
}

func TestService_ConcurrentResolveReturnsSingleCanonicalID(t *testing.T) {
	ctx := context.Background()
	repo := newFakeRepo(1)
	svc := NewService("fr-par", "worker-0", repo)

	const goroutines = 20
	results := make([]int64, goroutines)
	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			out, err := svc.ResolveDelivery(ctx, watermark_models.ResolveDeliveryInput{
				SchemaVersion:        1,
				RequestID:            "req-resolve-concurrent",
				DatacenterID:         "fr-par",
				CandidateWatermarkID: int64(5000 + idx),
				MediaID:              777,
				MediaVersionOrETag:   "v1:99",
				AuthorID:             10,
				RecipientID:          20,
				ContextType:          watermark_models.ContextTypePost,
				ContextID:            30,
				IdempotencyKey:       "jti-concurrent",
				IssuedAtMs:           time.Now().UnixMilli(),
			})
			require.NoError(t, err)
			results[idx] = out.WatermarkID
		}(i)
	}
	wg.Wait()

	for i := 1; i < goroutines; i++ {
		assert.Equal(t, results[0], results[i], "every concurrent request must receive the single canonical ID")
	}
}

func TestService_RenderEventEnqueuedAndDeduplicated(t *testing.T) {
	ctx := context.Background()
	repo := newFakeRepo(1)
	svc := NewService("fr-par", "worker-0", repo)

	in := watermark_models.RenderEventInput{
		SchemaVersion: 1,
		RequestID:     "req-render-0001",
		DatacenterID:  "fr-par",
		WatermarkID:   42,
		MediaID:       100,
		RecipientID:   200,
		RenderedAtMs:  time.Now().UnixMilli(),
		DurationMs:    18,
		Status:        watermark_models.DeliveryStatusRendered,
	}

	out1, err := svc.IngestRenderEvent(ctx, in)
	require.NoError(t, err)
	assert.True(t, out1.Accepted)
	assert.True(t, out1.Queued)
	assert.False(t, out1.Duplicate)

	out2, err := svc.IngestRenderEvent(ctx, in)
	require.NoError(t, err)
	assert.True(t, out2.Accepted)
	assert.True(t, out2.Duplicate)
	assert.False(t, out2.Queued)
	assert.Len(t, repo.enqueued, 1)
}
