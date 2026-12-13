package object_cache_service

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
)

// ############################################################################
// # SERVICE : OBJECT CACHE (MEDIA BLOBS PHYSIQUES DÉDUPLIQUÉS L1)
// ############################################################################

func mediaBlobUploadLockKey(sha256Hex string) string {
	return fmt.Sprintf("lock:media_blob:upload:%s", strings.ToLower(strings.TrimSpace(sha256Hex)))
}

// SetMediaBlobInObjectCache enregistre un MediaBlobPayload (par blob_id)
// ainsi que son index secondaire (sha256 -> blob_id).
func SetMediaBlobInObjectCache(ctx context.Context, blob media_models.MediaBlobPayload) error {
	if redis.MediaBlobs == nil || redis.MediaBlobBySHA256 == nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Le cache des blobs média n'est pas initialisé.",
			redis.ErrNotInitialized,
		)
	}
	if err := redis.MediaBlobs.SetObject(ctx, blob.ID, blob); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de placer le blob média dans l'Object Cache.",
			err,
		)
	}
	normSHA := strings.ToLower(strings.TrimSpace(blob.SHA256))
	if normSHA != "" {
		if err := redis.MediaBlobBySHA256.SetPrimitive(ctx, normSHA, blob.ID); err != nil {
			return numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeCacheError,
				"Impossible d'indexer le SHA-256 du blob média dans l'Object Cache.",
				err,
			)
		}
	}
	return nil
}

// GetMediaBlobFromObjectCache récupère un MediaBlobPayload par son blob_id en O(1).
func GetMediaBlobFromObjectCache(ctx context.Context, blobID int64) (media_models.MediaBlobPayload, error) {
	if redis.MediaBlobs == nil {
		return media_models.MediaBlobPayload{}, numan_error.NewNotFound(
			numan_error.CodeNotFound,
			"Blob média introuvable dans le cache.",
			redis.ErrNotInitialized,
		)
	}
	var blob media_models.MediaBlobPayload
	errRedis := redis.MediaBlobs.GetObject(ctx, blobID, &blob)
	if errRedis != nil {
		if numan_error.Is(errRedis, redis.ErrNotFound) {
			return media_models.MediaBlobPayload{}, numan_error.NewNotFound(
				numan_error.CodeNotFound,
				"Blob média introuvable dans le cache.",
				errRedis,
			)
		}
		return media_models.MediaBlobPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de récupérer le blob média depuis l'Object Cache.",
			errRedis,
		)
	}
	return blob, nil
}

// GetMediaBlobBySHA256FromObjectCache résout sha256 -> blob_id puis charge le MediaBlobPayload depuis L1.
func GetMediaBlobBySHA256FromObjectCache(ctx context.Context, sha256Hex string) (media_models.MediaBlobPayload, error) {
	normSHA := strings.ToLower(strings.TrimSpace(sha256Hex))
	if normSHA == "" || redis.MediaBlobBySHA256 == nil {
		return media_models.MediaBlobPayload{}, numan_error.NewNotFound(
			numan_error.CodeNotFound,
			"Blob média introuvable dans le cache.",
			redis.ErrNotFound,
		)
	}
	blobID, errIdx := redis.MediaBlobBySHA256.GetInt64(ctx, normSHA)
	if errIdx != nil {
		if numan_error.Is(errIdx, redis.ErrNotFound) {
			return media_models.MediaBlobPayload{}, numan_error.NewNotFound(
				numan_error.CodeNotFound,
				"Blob média introuvable dans le cache.",
				errIdx,
			)
		}
		return media_models.MediaBlobPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de résoudre l'index SHA-256 du blob média.",
			errIdx,
		)
	}
	if blobID <= 0 {
		return media_models.MediaBlobPayload{}, numan_error.NewNotFound(
			numan_error.CodeNotFound,
			"Blob média introuvable dans le cache.",
			nil,
		)
	}
	return GetMediaBlobFromObjectCache(ctx, blobID)
}

// ClaimMediaBlobSHA256InObjectCache réserve atomiquement l'association sha256 -> candidateBlobID dans L1 (SETNX).
// Si un autre uploader a déjà revendiqué le même SHA-256, retourne (false, existingBlobID, nil).
func ClaimMediaBlobSHA256InObjectCache(
	ctx context.Context,
	sha256Hex string,
	candidateBlobID int64,
) (bool, int64, error) {
	normSHA := strings.ToLower(strings.TrimSpace(sha256Hex))
	if normSHA == "" || candidateBlobID <= 0 || redis.MediaBlobBySHA256 == nil {
		return false, 0, numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"Paramètres invalides pour la réservation du blob média.",
			nil,
		)
	}
	claimed, errSet := redis.MediaBlobBySHA256.SetNX(ctx, normSHA, candidateBlobID, 0)
	if errSet != nil {
		return false, 0, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de réserver l'empreinte SHA-256 du blob en cache.",
			errSet,
		)
	}
	if claimed {
		return true, candidateBlobID, nil
	}
	existingID, errGet := redis.MediaBlobBySHA256.GetInt64(ctx, normSHA)
	if errGet != nil {
		if numan_error.Is(errGet, redis.ErrNotFound) {
			return false, 0, nil
		}
		return false, 0, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de lire le blob existant après conflit SHA-256.",
			errGet,
		)
	}
	return false, existingID, nil
}

// DeleteMediaBlobFromObjectCache évince le blob physique et son index SHA-256 du cache L1.
func DeleteMediaBlobFromObjectCache(ctx context.Context, blobID int64, sha256Hex string) error {
	var firstErr error
	if blobID > 0 && redis.MediaBlobs != nil {
		if err := redis.MediaBlobs.DeleteObject(ctx, blobID); err != nil {
			firstErr = err
		}
	}
	normSHA := strings.ToLower(strings.TrimSpace(sha256Hex))
	if normSHA != "" && redis.MediaBlobBySHA256 != nil {
		if err := redis.MediaBlobBySHA256.DeleteObject(ctx, normSHA); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible d'évincer le blob média de l'Object Cache.",
			firstErr,
		)
	}
	return nil
}

// AcquireMediaBlobUploadLock pose un verrou court de coordination sur un SHA-256
// pour éviter les PutObject S3 redondants.
func AcquireMediaBlobUploadLock(ctx context.Context, sha256Hex string, ttl time.Duration) (bool, error) {
	if strings.TrimSpace(sha256Hex) == "" {
		return false, nil
	}
	if ttl <= 0 {
		ttl = 10 * time.Second
	}
	return redis.AcquireRawLockOnCore(ctx, mediaBlobUploadLockKey(sha256Hex), ttl)
}

// ReleaseMediaBlobUploadLock libère le verrou court de coordination sur un SHA-256.
func ReleaseMediaBlobUploadLock(ctx context.Context, sha256Hex string) error {
	if strings.TrimSpace(sha256Hex) == "" {
		return nil
	}
	return redis.ReleaseRawLockOnCore(ctx, mediaBlobUploadLockKey(sha256Hex))
}
