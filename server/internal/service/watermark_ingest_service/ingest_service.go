package watermark_ingest_service

import (
	"context"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/watermark_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/metrics"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/google/uuid"
)

const (
	leaseIdempotencyTTL  = 10 * time.Minute
	renderIdempotencyTTL = 10 * time.Minute
	nonceReplayTTL       = 2 * time.Minute
)

// Repository abstracts durable PostgreSQL operations and Redis QueueDB / idempotency helpers
// so unit tests can verify concurrency, retry idempotency, and failure modes cleanly.
type Repository interface {
	AllocateLeasePG(ctx context.Context, leaseID, datacenterID string, blockSize, ttlMs int64, issuedByPod string) (watermark_models.LeaseOutput, error)
	ResolveDeliveryPG(ctx context.Context, in watermark_models.ResolveDeliveryInput) (watermark_models.ResolveDeliveryOutput, error)
	GetCachedLease(ctx context.Context, datacenterID, requestID string) (*watermark_models.LeaseOutput, bool, error)
	CacheLease(ctx context.Context, datacenterID, requestID string, lease watermark_models.LeaseOutput, ttl time.Duration) error
	ClaimRenderRequest(ctx context.Context, datacenterID, requestID string, ttl time.Duration) (bool, error)
	EnqueueRenderEvent(ctx context.Context, payload watermark_models.WatermarkDeliveryRenderEventPayload) error
	ClaimNonce(ctx context.Context, datacenterID, nonce string, ttl time.Duration) (bool, error)
}

type defaultRepository struct{}

func (defaultRepository) AllocateLeasePG(ctx context.Context, leaseID, datacenterID string, blockSize, ttlMs int64, issuedByPod string) (watermark_models.LeaseOutput, error) {
	return postgres.FuncAllocateWatermarkIDLease(ctx, leaseID, datacenterID, blockSize, ttlMs, issuedByPod)
}

func (defaultRepository) ResolveDeliveryPG(ctx context.Context, in watermark_models.ResolveDeliveryInput) (watermark_models.ResolveDeliveryOutput, error) {
	return postgres.FuncResolveWatermarkDelivery(ctx, in)
}

func (defaultRepository) GetCachedLease(ctx context.Context, datacenterID, requestID string) (*watermark_models.LeaseOutput, bool, error) {
	return redis.GetCachedWatermarkLeaseResponse(ctx, datacenterID, requestID)
}

func (defaultRepository) CacheLease(ctx context.Context, datacenterID, requestID string, lease watermark_models.LeaseOutput, ttl time.Duration) error {
	return redis.CacheWatermarkLeaseResponse(ctx, datacenterID, requestID, lease, ttl)
}

func (defaultRepository) ClaimRenderRequest(ctx context.Context, datacenterID, requestID string, ttl time.Duration) (bool, error) {
	return redis.ClaimWatermarkRenderEventRequest(ctx, datacenterID, requestID, ttl)
}

func (defaultRepository) EnqueueRenderEvent(ctx context.Context, payload watermark_models.WatermarkDeliveryRenderEventPayload) error {
	return redis.EnqueueDB(
		ctx,
		payload.WatermarkID,
		payload.MediaID,
		redis.EntityWatermarkDelivery,
		redis.ActionUpdate,
		payload,
		redis.TargetPostgres,
	)
}

func (defaultRepository) ClaimNonce(ctx context.Context, datacenterID, nonce string, ttl time.Duration) (bool, error) {
	return redis.ClaimWatermarkIngestNonce(ctx, datacenterID, nonce, ttl)
}

// Service implements worker-owned watermark ingestion commands following DDD boundaries:
//
//   - CRITICAL PATH (AllocateLease, ResolveDelivery):
//     Uses synchronous transactional PostgreSQL operations (content.watermark_id_allocator,
//     content.watermark_id_leases, content.watermark_deliveries). A crash after queue pop
//     before PostgreSQL commit can NEVER produce an untraceable watermarked image.
//
//   - NON-CRITICAL PATH (IngestRenderEvent):
//     Enqueues an explicit versioned EntityWatermarkDelivery update into Redis QueueDB
//     so write-behind batch workers persist rendered_at / status / render_count / latency
//     asynchronously with full dichotomy and DLQ resilience.
type Service struct {
	localDatacenter string
	podName         string
	repo            Repository
}

// NewService constructs a watermark ingestion service pinned to the local datacenter identity.
func NewService(localDatacenter, podName string, repo Repository) *Service {
	if repo == nil {
		repo = defaultRepository{}
	}
	return &Service{
		localDatacenter: strings.ToLower(strings.TrimSpace(localDatacenter)),
		podName:         strings.TrimSpace(podName),
		repo:            repo,
	}
}

// LocalDatacenter returns the normalized local DATACENTER_ID owned by this worker deployment.
func (s *Service) LocalDatacenter() string {
	return s.localDatacenter
}

// VerifyAndClaimNonce enforces replay protection for internal worker-ingest requests.
func (s *Service) VerifyAndClaimNonce(ctx context.Context, datacenterID, nonce string) error {
	if err := s.enforceDatacenterLocality(datacenterID); err != nil {
		return err
	}
	claimed, err := s.repo.ClaimNonce(ctx, s.localDatacenter, nonce, nonceReplayTTL)
	if err != nil {
		return err
	}
	if !claimed {
		return numan_error.NewForbidden(
			numan_error.CodeReplayDetected,
			"Rejeu de requête worker-ingest détecté.",
			nil,
		)
	}
	return nil
}

// AllocateLease allocates a durable, non-overlapping 61-bit HiLo lease range in PostgreSQL.
// Idempotent by request_id so client retries after timeouts receive the same lease without leaking blocks.
func (s *Service) AllocateLease(ctx context.Context, in watermark_models.AllocateLeaseInput) (watermark_models.LeaseOutput, error) {
	if err := in.Validate(); err != nil {
		return watermark_models.LeaseOutput{}, err
	}
	if err := s.enforceDatacenterLocality(in.DatacenterID); err != nil {
		return watermark_models.LeaseOutput{}, err
	}

	if cached, found, errCache := s.repo.GetCachedLease(ctx, s.localDatacenter, in.RequestID); errCache == nil && found && cached != nil {
		metrics.Default().RecordWatermarkLeaseAllocated(true)
		return *cached, nil
	}

	ttlSec := in.TTLSeconds
	if ttlSec <= 0 {
		ttlSec = watermark_models.DefaultLeaseTTLSecs
	}
	leaseID := uuid.NewString()

	lease, err := s.repo.AllocateLeasePG(ctx, leaseID, s.localDatacenter, in.BlockSize, ttlSec*1000, s.podName)
	if err != nil {
		return watermark_models.LeaseOutput{}, err
	}

	if errCache := s.repo.CacheLease(ctx, s.localDatacenter, in.RequestID, lease, leaseIdempotencyTTL); errCache != nil {
		numan_log.Warn(ctx).Err(errCache).Dep(numan_log.DepRedis).Datacenter(s.localDatacenter).Msg("watermark_lease_idempotency_cache_failed")
	}

	numan_log.Info(ctx).
		Dep(numan_log.DepPostgres).
		Datacenter(s.localDatacenter).
		Str("lease_id", lease.LeaseID).
		Int64("start_id", lease.StartID).
		Int64("end_id", lease.EndID).
		Msg("watermark_hilo_lease_allocated")

	metrics.Default().RecordWatermarkLeaseAllocated(false)
	return lease, nil
}

// ResolveDelivery atomically resolves or creates the canonical durable watermark delivery record
// in PostgreSQL before the standalone watermark service embeds the ID into an AVIF image.
func (s *Service) ResolveDelivery(ctx context.Context, in watermark_models.ResolveDeliveryInput) (watermark_models.ResolveDeliveryOutput, error) {
	if err := in.Validate(); err != nil {
		return watermark_models.ResolveDeliveryOutput{}, err
	}
	if err := s.enforceDatacenterLocality(in.DatacenterID); err != nil {
		return watermark_models.ResolveDeliveryOutput{}, err
	}
	// NL-10 : Empêche la résolution/téléchargement média pour un destinataire bloqué (même avec un lien émis avant le blocage)
	if redis.UserBlockState != nil && redis.UserBlockState.IsReady() {
		if errBlock := cache_service.CheckUserBlockedFailClosed(ctx, in.RecipientID); errBlock != nil {
			return watermark_models.ResolveDeliveryOutput{}, errBlock
		}
	}
	if in.IssuedAtMs == 0 {
		in.IssuedAtMs = domain.NowMillis()
	}

	out, err := s.repo.ResolveDeliveryPG(ctx, in)
	if err != nil {
		return watermark_models.ResolveDeliveryOutput{}, err
	}
	metrics.Default().RecordWatermarkResolve(out.CreatedNew)
	return out, nil
}

// IngestRenderEvent validates and enqueues a non-critical post-render telemetry update into Redis QueueDB
// for asynchronous batch persistence in PostgreSQL.
func (s *Service) IngestRenderEvent(ctx context.Context, in watermark_models.RenderEventInput) (watermark_models.RenderEventOutput, error) {
	if err := in.Validate(); err != nil {
		return watermark_models.RenderEventOutput{}, err
	}
	if err := s.enforceDatacenterLocality(in.DatacenterID); err != nil {
		return watermark_models.RenderEventOutput{}, err
	}

	firstSeen, errClaim := s.repo.ClaimRenderRequest(ctx, s.localDatacenter, in.RequestID, renderIdempotencyTTL)
	if errClaim != nil {
		numan_log.Warn(ctx).Err(errClaim).Dep(numan_log.DepRedis).Datacenter(s.localDatacenter).Msg("watermark_render_dedup_unavailable")
		firstSeen = true
	}
	if !firstSeen {
		metrics.Default().RecordWatermarkRenderEvent(true)
		return watermark_models.RenderEventOutput{Accepted: true, Duplicate: true, Queued: false}, nil
	}

	renderedAt := in.RenderedAtMs
	if renderedAt <= 0 {
		renderedAt = domain.NowMillis()
	}

	payload := watermark_models.WatermarkDeliveryRenderEventPayload{
		SchemaVersion: watermark_models.SchemaVersionV1,
		WatermarkID:   in.WatermarkID,
		MediaID:       in.MediaID,
		RecipientID:   in.RecipientID,
		DatacenterID:  s.localDatacenter,
		RenderedAtMs:  renderedAt,
		DurationMs:    in.DurationMs,
		Status:        in.Status,
		ErrorCode:     in.ErrorCode,
	}

	if err := s.repo.EnqueueRenderEvent(ctx, payload); err != nil {
		return watermark_models.RenderEventOutput{}, err
	}

	metrics.Default().RecordWatermarkRenderEvent(false)
	return watermark_models.RenderEventOutput{
		Accepted: true,
		Queued:   true,
	}, nil
}

func (s *Service) enforceDatacenterLocality(requestDC string) error {
	normalized := strings.ToLower(strings.TrimSpace(requestDC))
	if s.localDatacenter == "" || normalized == "" || normalized != s.localDatacenter {
		return numan_error.NewForbidden(
			numan_error.CodeDatacenterMismatch,
			"La commande worker-ingest cible un autre datacenter que cette instance locale.",
			nil,
		)
	}
	return nil
}
