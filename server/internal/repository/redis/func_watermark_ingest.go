package redis

import (
	"context"
	"fmt"
	json "github.com/goccy/go-json"
	"net/http"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/watermark_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	goredis "github.com/redis/go-redis/v9"
)

const (
	watermarkIngestNoncePrefix     = "watermark:ingest:nonce:"
	watermarkIngestLeaseReqPrefix  = "watermark:ingest:lease_req:"
	watermarkIngestRenderReqPrefix = "watermark:ingest:render_req:"
)

// ClaimWatermarkIngestNonce atomically records an internal worker-ingest request nonce in Redis
// with a short TTL using SET NX EX. Returns true if the nonce is fresh (claimed), false if replayed.
func ClaimWatermarkIngestNonce(ctx context.Context, datacenterID, nonce string, ttl time.Duration) (bool, error) {
	client := redisgo.CoreClient()
	if client == nil {
		return false, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeCacheError,
			"Redis indisponible pour la protection anti-rejeu worker-ingest.",
			numan_error.New("redis core client not initialized"),
		)
	}
	if ttl <= 0 {
		ttl = 2 * time.Minute
	}
	key := fmt.Sprintf("%s%s:%s", watermarkIngestNoncePrefix, strings.ToLower(strings.TrimSpace(datacenterID)), strings.TrimSpace(nonce))
	ok, err := client.SetNX(ctx, key, "1", ttl).Result()
	if err != nil {
		return false, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeCacheError,
			"Erreur Redis lors du contrôle anti-rejeu worker-ingest.",
			err,
		)
	}
	return ok, nil
}

// GetCachedWatermarkLeaseResponse retrieves a previously allocated lease response for an
// idempotent request_id retry (prevents burning a second ID block on client timeout retries).
func GetCachedWatermarkLeaseResponse(ctx context.Context, datacenterID, requestID string) (*watermark_models.LeaseOutput, bool, error) {
	client := redisgo.CoreClient()
	if client == nil {
		return nil, false, nil
	}
	key := fmt.Sprintf("%s%s:%s", watermarkIngestLeaseReqPrefix, strings.ToLower(strings.TrimSpace(datacenterID)), strings.TrimSpace(requestID))
	raw, err := client.Get(ctx, key).Result()
	if err != nil {
		if numan_error.Is(err, goredis.Nil) {
			return nil, false, nil
		}
		return nil, false, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Erreur lecture cache idempotence bail watermark.", err)
	}
	var out watermark_models.LeaseOutput
	if errUn := json.Unmarshal([]byte(raw), &out); errUn != nil {
		return nil, false, nil
	}
	return &out, true, nil
}

// CacheWatermarkLeaseResponse stores a newly allocated lease response under its request_id for idempotent retries.
func CacheWatermarkLeaseResponse(ctx context.Context, datacenterID, requestID string, lease watermark_models.LeaseOutput, ttl time.Duration) error {
	client := redisgo.CoreClient()
	if client == nil {
		return nil
	}
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	raw, err := json.Marshal(lease)
	if err != nil {
		return numan_error.NewInternal(err)
	}
	key := fmt.Sprintf("%s%s:%s", watermarkIngestLeaseReqPrefix, strings.ToLower(strings.TrimSpace(datacenterID)), strings.TrimSpace(requestID))
	if errSet := client.Set(ctx, key, raw, ttl).Err(); errSet != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Erreur écriture cache idempotence bail watermark.", errSet)
	}
	return nil
}

// ClaimWatermarkRenderEventRequest deduplicates POST /internal/watermark/v1/render-events by request_id.
// Returns true if first seen, false if duplicate.
func ClaimWatermarkRenderEventRequest(ctx context.Context, datacenterID, requestID string, ttl time.Duration) (bool, error) {
	client := redisgo.CoreClient()
	if client == nil {
		return true, nil
	}
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	key := fmt.Sprintf("%s%s:%s", watermarkIngestRenderReqPrefix, strings.ToLower(strings.TrimSpace(datacenterID)), strings.TrimSpace(requestID))
	ok, err := client.SetNX(ctx, key, "1", ttl).Result()
	if err != nil {
		return false, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Erreur Redis déduplication render-event.", err)
	}
	return ok, nil
}
