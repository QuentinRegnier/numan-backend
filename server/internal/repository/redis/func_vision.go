package redis

import (
	"context"
	"fmt"
	json "github.com/goccy/go-json"
	"net/http"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/vision_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
)

const (
	defaultVisionNonceTTL   = 180 * time.Second
	defaultVisualSessionTTL = 1 * time.Hour
)

// VerifyAndClaimVisionNonce réclame atomiquement un nonce HMAC v1 du worker vision C++ sur Redis Core (SET NX EX).
// Fail-closed HTTP 503 si Redis est indisponible. Retourne (true, nil) si frais, (false, nil) si rejoué.
func VerifyAndClaimVisionNonce(ctx context.Context, keyID, nonce string, ttl time.Duration) (bool, error) {
	trimmedKID := strings.TrimSpace(keyID)
	trimmedNonce := strings.TrimSpace(nonce)
	if trimmedKID == "" || trimmedNonce == "" {
		return false, numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"Valid key_id and nonce are required.",
			nil,
		)
	}
	if ttl <= 0 {
		ttl = defaultVisionNonceTTL
	}
	client := redisgo.CoreClient()
	if client == nil {
		return false, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeCacheError,
			"Redis core is unavailable for vision ingest replay protection.",
			numan_error.New("redis core client is nil"),
		)
	}
	key := fmt.Sprintf("vision:ingest:nonce:%s:%s", trimmedKID, trimmedNonce)
	ok, err := client.SetNX(ctx, key, "1", ttl).Result()
	if err != nil {
		return false, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeCacheError,
			"Redis error during vision ingest replay check.",
			err,
		)
	}
	return ok, nil
}

// SaveVisualSearchSession met en cache L1 Redis une session de recherche visuelle afin que /expand
// réutilise les empreintes source déjà calculées sans recalcul.
func SaveVisualSearchSession(ctx context.Context, sess vision_models.VisualSearchSession, ttl time.Duration) error {
	client := redisgo.CoreClient()
	if client == nil {
		return nil
	}
	if ttl <= 0 {
		ttl = defaultVisualSessionTTL
	}
	raw, err := json.Marshal(sess)
	if err != nil {
		return err
	}
	key := fmt.Sprintf("vision:search:session:%d", sess.SearchID)
	return client.Set(ctx, key, raw, ttl).Err()
}

// GetVisualSearchSession tente une lecture L1 Redis d'une session de recherche visuelle (retourne false en cache miss).
func GetVisualSearchSession(ctx context.Context, searchID int64) (vision_models.VisualSearchSession, bool, error) {
	client := redisgo.CoreClient()
	if client == nil {
		return vision_models.VisualSearchSession{}, false, nil
	}
	key := fmt.Sprintf("vision:search:session:%d", searchID)
	raw, err := client.Get(ctx, key).Bytes()
	if err != nil {
		return vision_models.VisualSearchSession{}, false, nil
	}
	var sess vision_models.VisualSearchSession
	if errUn := json.Unmarshal(raw, &sess); errUn != nil {
		return vision_models.VisualSearchSession{}, false, nil
	}
	return sess, true, nil
}
