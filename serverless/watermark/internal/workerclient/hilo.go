package workerclient

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/QuentinRegnier/numan-backend/serverless/watermark/internal/observability"
)

const (
	MaxWatermarkID61Bit = int64((1 << 61) - 1) // 2^61 - 1 = 2305843009213693951
	minPrefetchHorizon  = 60 * time.Second
)

// DeliveryScope uniquely identifies a canonical watermark delivery.
// Two concurrent or retried requests sharing the same DeliveryScope MUST always
// resolve to the exact same canonical watermark_id from PostgreSQL.
type DeliveryScope struct {
	MediaID            int64
	MediaVersionOrETag string
	RecipientID        int64
	ContextType        int16
	ContextID          int64
}

type leaseRange struct {
	nextID    int64
	endID     int64
	expiresAt time.Time
}

func (l *leaseRange) valid(now time.Time) bool {
	if l == nil {
		return false
	}
	if l.nextID <= 0 || l.nextID > l.endID || l.endID > MaxWatermarkID61Bit {
		return false
	}
	if !l.expiresAt.IsZero() && !now.Before(l.expiresAt) {
		return false
	}
	return true
}

func (l *leaseRange) remaining() int64 {
	if l == nil || l.nextID > l.endID {
		return 0
	}
	return l.endID - l.nextID + 1
}

type cachedCanonical struct {
	watermarkID int64
	expiresAt   time.Time
}

// Coordinator manages:
//  1. HiLo ID leases allocated from the local worker-ingest Service (fail-closed if unavailable).
//  2. Atomic canonical watermark resolution via POST /internal/watermark/v1/resolve with single-flight
//     deduplication and a bounded TTL cache of ALREADY-RESOLVED canonical IDs (never unresolved candidates).
//  3. Non-blocking async dispatch of post-render telemetry events.
type Coordinator struct {
	api         IngestAPI
	blockSize   int64
	refillRatio float64
	cacheTTL    time.Duration
	cacheMax    int
	metrics     *observability.Metrics
	logger      *observability.Logger
	nowFn       func() time.Time

	leaseMu     sync.Mutex
	active      *leaseRange
	standby     *leaseRange
	prefetching bool
	refillCh    chan struct{}
	refillErr   error

	cacheMu sync.RWMutex
	cache   map[DeliveryScope]cachedCanonical

	inflightMu sync.Mutex
	inflight   map[DeliveryScope]*inflightCall

	asyncCh   chan RenderEventRequest
	asyncStop chan struct{}
	asyncWG   sync.WaitGroup
	closeOnce sync.Once
}

type inflightCall struct {
	done chan struct{}
	id   int64
	err  error
}

// NewCoordinator constructs a HiLo lease & canonical resolution coordinator.
func NewCoordinator(
	api IngestAPI,
	blockSize int64,
	refillRatio float64,
	cacheTTL time.Duration,
	cacheMax int,
	asyncQueueSize int,
	metrics *observability.Metrics,
	logger *observability.Logger,
) (*Coordinator, error) {
	if api == nil {
		return nil, errors.New("worker ingest API is required")
	}
	if blockSize <= 0 {
		blockSize = 1000
	}
	if refillRatio <= 0 || refillRatio >= 1 {
		refillRatio = 0.20
	}
	if cacheTTL <= 0 {
		cacheTTL = 5 * time.Minute
	}
	if cacheMax <= 0 {
		cacheMax = 50000
	}
	if asyncQueueSize <= 0 {
		asyncQueueSize = 1024
	}

	c := &Coordinator{
		api:         api,
		blockSize:   blockSize,
		refillRatio: refillRatio,
		cacheTTL:    cacheTTL,
		cacheMax:    cacheMax,
		metrics:     metrics,
		logger:      logger,
		nowFn:       time.Now,
		cache:       make(map[DeliveryScope]cachedCanonical),
		inflight:    make(map[DeliveryScope]*inflightCall),
		asyncCh:     make(chan RenderEventRequest, asyncQueueSize),
		asyncStop:   make(chan struct{}),
	}

	c.asyncWG.Add(1)
	go c.runAsyncRenderDispatcher()
	return c, nil
}

// NextCandidateID allocates a single 61-bit candidate ID from an active durable HiLo lease.
// Fails closed if no valid lease can be acquired from the local worker-ingest Service.
func (c *Coordinator) NextCandidateID(ctx context.Context) (int64, error) {
	now := c.nowFn().UTC()

	c.leaseMu.Lock()
	if !c.active.valid(now) {
		if c.standby.valid(now) {
			c.active = c.standby
			c.standby = nil
		} else {
			c.active = nil
		}
	}

	if c.active.valid(now) {
		id := c.active.nextID
		c.active.nextID++
		rem := c.active.remaining()
		needsPrefetch := c.shouldPrefetchLocked(now, rem)
		if needsPrefetch {
			c.prefetching = true
			c.asyncWG.Add(1)
		}
		c.leaseMu.Unlock()

		c.metrics.SetLeaseRemaining(rem)
		if needsPrefetch {
			go c.prefetchLease()
		}
		return id, nil
	}

	// Single-flight cold-start / exhausted lease refill so N concurrent requests do not waste N HiLo blocks.
	if c.refillCh != nil {
		waitCh := c.refillCh
		c.leaseMu.Unlock()
		select {
		case <-waitCh:
			// Retry from the newly installed lease (or surface refill error if still unavailable).
			return c.consumeOrFailAfterRefill(ctx)
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	waitCh := make(chan struct{})
	c.refillCh = waitCh
	c.refillErr = nil
	c.leaseMu.Unlock()

	lease, err := c.fetchLease(ctx)

	c.leaseMu.Lock()
	c.refillErr = err
	c.refillCh = nil
	if err == nil {
		now = c.nowFn().UTC()
		if !c.active.valid(now) {
			c.active = lease
		} else if c.standby == nil {
			c.standby = lease
		}
	}
	close(waitCh)

	if err != nil {
		c.leaseMu.Unlock()
		return 0, err
	}
	now = c.nowFn().UTC()
	if !c.active.valid(now) {
		c.leaseMu.Unlock()
		return 0, errors.New("allocated HiLo lease is already invalid or expired")
	}
	id := c.active.nextID
	c.active.nextID++
	rem := c.active.remaining()
	c.leaseMu.Unlock()
	c.metrics.SetLeaseRemaining(rem)
	return id, nil
}

func (c *Coordinator) consumeOrFailAfterRefill(ctx context.Context) (int64, error) {
	c.leaseMu.Lock()
	now := c.nowFn().UTC()
	if c.active.valid(now) {
		id := c.active.nextID
		c.active.nextID++
		rem := c.active.remaining()
		c.leaseMu.Unlock()
		c.metrics.SetLeaseRemaining(rem)
		return id, nil
	}
	lastErr := c.refillErr
	c.leaseMu.Unlock()
	if lastErr != nil {
		return 0, lastErr
	}
	// Lease was exhausted again before this waiter ran; recurse once with caller ctx.
	return c.NextCandidateID(ctx)
}

func (c *Coordinator) shouldPrefetchLocked(now time.Time, rem int64) bool {
	if c.prefetching || c.standby.valid(now) {
		return false
	}
	threshold := max(int64(float64(c.blockSize)*c.refillRatio), 1)
	if rem <= threshold {
		return true
	}
	if c.active != nil && !c.active.expiresAt.IsZero() && c.active.expiresAt.Sub(now) <= minPrefetchHorizon {
		return true
	}
	return false
}

func (c *Coordinator) prefetchLease() {
	defer c.asyncWG.Done()
	defer func() {
		c.leaseMu.Lock()
		c.prefetching = false
		c.leaseMu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	lease, err := c.fetchLease(ctx)
	if err != nil {
		if c.logger != nil {
			c.logger.Warn("hilo_lease_prefetch_failed",
				observability.KeyWorkerName, "hilo_coordinator",
				observability.KeyOperation, "prefetch_lease",
				"error", err.Error(),
			)
		}
		return
	}

	c.leaseMu.Lock()
	c.standby = lease
	c.leaseMu.Unlock()
}

func (c *Coordinator) fetchLease(ctx context.Context) (*leaseRange, error) {
	resp, err := c.api.AllocateLease(ctx, c.blockSize)
	if err != nil {
		c.metrics.IncWorkerError("id_leases")
		return nil, fmt.Errorf("allocate HiLo lease: %w", err)
	}
	if resp.StartID <= 0 || resp.EndID < resp.StartID || resp.EndID > MaxWatermarkID61Bit {
		c.metrics.IncWorkerError("id_leases_bounds")
		return nil, fmt.Errorf("invalid HiLo lease bounds [%d..%d]", resp.StartID, resp.EndID)
	}
	exp, err := time.Parse(time.RFC3339, resp.ExpiresAt)
	if err != nil {
		c.metrics.IncWorkerError("id_leases_expiry")
		return nil, fmt.Errorf("invalid HiLo lease expires_at: %w", err)
	}
	if !c.nowFn().UTC().Before(exp) {
		return nil, errors.New("received already-expired HiLo lease")
	}
	c.metrics.IncLeaseAllocated()
	return &leaseRange{
		nextID:    resp.StartID,
		endID:     resp.EndID,
		expiresAt: exp,
	}, nil
}

// ResolveCanonicalWatermarkID returns the authoritative durable canonical 61-bit watermark ID
// for the given delivery scope. It NEVER returns an unresolved candidate ID.
// Concurrent requests for the exact same scope coalesce via single-flight and both receive
// the canonical ID returned by PostgreSQL through worker-ingest.
func (c *Coordinator) ResolveCanonicalWatermarkID(
	ctx context.Context,
	scope DeliveryScope,
	authorID int64,
	idempotencyKey string,
	issuedAtMs int64,
	preferredCandidateID int64,
) (int64, error) {
	now := c.nowFn().UTC()

	// 1. Check bounded canonical cache (contains ONLY previously confirmed durable IDs).
	if id, ok := c.getCachedCanonical(scope, now); ok {
		c.metrics.IncCanonicalCacheHit()
		return id, nil
	}
	c.metrics.IncCanonicalCacheMiss()

	// 2. Single-flight per DeliveryScope to avoid wasting candidate IDs under burst concurrency.
	c.inflightMu.Lock()
	if id, ok := c.getCachedCanonical(scope, c.nowFn().UTC()); ok {
		c.inflightMu.Unlock()
		c.metrics.IncCanonicalCacheHit()
		return id, nil
	}
	if call, exists := c.inflight[scope]; exists {
		c.inflightMu.Unlock()
		select {
		case <-call.done:
			return call.id, call.err
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	call := &inflightCall{done: make(chan struct{})}
	c.inflight[scope] = call
	c.inflightMu.Unlock()

	defer func() {
		close(call.done)
		c.inflightMu.Lock()
		delete(c.inflight, scope)
		c.inflightMu.Unlock()
	}()

	// 3. Allocate a local HiLo candidate ID (fail-closed if no durable lease is available),
	//    unless the signed capability already carries a valid 61-bit preferred candidate ID
	//    which still MUST be verified/persisted atomically in PostgreSQL via /resolve.
	candidateID := preferredCandidateID
	if candidateID <= 0 || candidateID > MaxWatermarkID61Bit {
		var err error
		candidateID, err = c.NextCandidateID(ctx)
		if err != nil {
			call.err = err
			return 0, err
		}
	}

	// 4. Atomically resolve/persist in PostgreSQL via local worker-ingest BEFORE rendering.
	resp, err := c.api.ResolveDelivery(ctx, ResolveRequest{
		CandidateWatermarkID: candidateID,
		MediaID:              scope.MediaID,
		MediaVersionOrETag:   scope.MediaVersionOrETag,
		AuthorID:             authorID,
		RecipientID:          scope.RecipientID,
		ContextType:          scope.ContextType,
		ContextID:            scope.ContextID,
		IdempotencyKey:       idempotencyKey,
		IssuedAtMs:           issuedAtMs,
	})
	if err != nil {
		c.metrics.IncWorkerError("resolve")
		call.err = fmt.Errorf("resolve canonical watermark id: %w", err)
		return 0, call.err
	}
	if resp.WatermarkID <= 0 || resp.WatermarkID > MaxWatermarkID61Bit {
		c.metrics.IncWorkerError("resolve_bounds")
		call.err = fmt.Errorf("worker returned invalid canonical watermark_id %d", resp.WatermarkID)
		return 0, call.err
	}

	c.putCachedCanonical(scope, resp.WatermarkID, c.nowFn().UTC())
	call.id = resp.WatermarkID
	return resp.WatermarkID, nil
}

// EmitRenderEventAsync queues a non-critical post-render telemetry event without blocking the image response.
func (c *Coordinator) EmitRenderEventAsync(evt RenderEventRequest) {
	select {
	case c.asyncCh <- evt:
	default:
		c.metrics.IncAsyncEventDropped()
	}
}

func (c *Coordinator) runAsyncRenderDispatcher() {
	defer c.asyncWG.Done()
	sendWithRetry := func(evt RenderEventRequest, perAttempt time.Duration) {
		for attempt := range 2 {
			ctx, cancel := context.WithTimeout(context.Background(), perAttempt)
			err := c.api.SendRenderEvent(ctx, evt)
			cancel()
			if err == nil {
				return
			}
			if attempt == 0 {
				time.Sleep(200 * time.Millisecond)
				continue
			}
			c.metrics.IncWorkerError("render_events")
			if c.logger != nil {
				c.logger.Warn("render_event_async_delivery_failed",
					observability.KeyWorkerName, "hilo_coordinator",
					observability.KeyOperation, "send_render_event",
					"error", err.Error(),
				)
			}
		}
	}

	for {
		select {
		case evt := <-c.asyncCh:
			sendWithRetry(evt, 3*time.Second)
		case <-c.asyncStop:
			// Bounded best-effort drain of queued telemetry events during graceful shutdown (10s max).
			deadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(deadline) {
				select {
				case evt := <-c.asyncCh:
					rem := min(time.Until(deadline), 2*time.Second)
					ctx, cancel := context.WithTimeout(context.Background(), rem)
					if err := c.api.SendRenderEvent(ctx, evt); err != nil {
						c.metrics.IncWorkerError("render_events")
					}
					cancel()
				default:
					return
				}
			}
			return
		}
	}
}

// Close flushes queued async render events and stops background goroutines cleanly.
func (c *Coordinator) Close() {
	c.closeOnce.Do(func() {
		close(c.asyncStop)
	})
	c.asyncWG.Wait()
}

func (c *Coordinator) getCachedCanonical(scope DeliveryScope, now time.Time) (int64, bool) {
	c.cacheMu.RLock()
	entry, ok := c.cache[scope]
	c.cacheMu.RUnlock()
	if !ok || now.After(entry.expiresAt) {
		return 0, false
	}
	return entry.watermarkID, true
}

func (c *Coordinator) putCachedCanonical(scope DeliveryScope, watermarkID int64, now time.Time) {
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	if len(c.cache) >= c.cacheMax {
		// Evict expired entries first; if still full, reset map to keep memory strictly bounded.
		for k, v := range c.cache {
			if now.After(v.expiresAt) {
				delete(c.cache, k)
			}
		}
		if len(c.cache) >= c.cacheMax {
			c.cache = make(map[DeliveryScope]cachedCanonical)
		}
	}
	c.cache[scope] = cachedCanonical{
		watermarkID: watermarkID,
		expiresAt:   now.Add(c.cacheTTL),
	}
}
