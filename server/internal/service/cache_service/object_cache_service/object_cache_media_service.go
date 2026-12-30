package object_cache_service

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : OBJECT CACHE (MÉDIAS LFU)
// ############################################################################

// mediaNegativeCacheSentinelBytes représente la sentinelle MsgPack `nil` (1 octet 0xc0)
// stockée temporairement (variables.MinuteTTL = 60s) sur la clé `object_cache:media:{id}`
// lorsqu'un mediaID est confirmé inexistant en L1+L2+L3 afin d'éviter des cascades DB répétées.
// Toute écriture via SetMediaInObjectCache ou setMediaManyRaw écrase instantanément cette sentinelle.
var mediaNegativeCacheSentinelBytes = []byte{0xc0}

// IsMediaNegativeCacheRaw indique si la valeur brute lue depuis `redis.Media` est une sentinelle
// de cache négatif (média confirmé absent en L1+L2+L3).
func IsMediaNegativeCacheRaw(raw string) bool {
	return len(raw) == 1 && raw[0] == 0xc0
}

// IsMediaNegativeCacheBytes est la variante []byte de IsMediaNegativeCacheRaw.
func IsMediaNegativeCacheBytes(raw []byte) bool {
	return len(raw) == 1 && raw[0] == 0xc0
}

// SetMediaNegativeCache marque un mediaID comme temporairement introuvable en L1 (TTL = 60s).
func SetMediaNegativeCache(ctx context.Context, mediaID int64) error {
	if mediaID <= 0 || !redis.IsReady() || redis.Media == nil {
		return nil
	}
	return redis.Media.SetRawInt64WithTTL(ctx, mediaID, mediaNegativeCacheSentinelBytes, variables.MinuteTTL)
}

// SetMediaNegativeCacheBatch marque un lot de mediaIDs comme temporairement introuvables en L1 (TTL = 60s).
func SetMediaNegativeCacheBatch(ctx context.Context, mediaIDs []int64) error {
	if len(mediaIDs) == 0 || !redis.IsReady() || redis.Media == nil {
		return nil
	}
	if len(mediaIDs) == 1 {
		return SetMediaNegativeCache(ctx, mediaIDs[0])
	}
	items := make([]redis.EncodedInt64Item, 0, len(mediaIDs))
	for _, id := range mediaIDs {
		if id > 0 {
			items = append(items, redis.EncodedInt64Item{ID: id, Data: mediaNegativeCacheSentinelBytes})
		}
	}
	if len(items) == 0 {
		return nil
	}
	return redis.Media.SetManyRawWithTTL(ctx, items, variables.MinuteTTL)
}

// SetMediaInObjectCache place les métadonnées de l'image en RAM (Write-Behind).
func SetMediaInObjectCache(ctx context.Context, mediaPayload media_models.MediaPayload) error {
	// Le TTL (ex: 24h) est défini dans le manager Redis et se réinitialise à chaque GET
	errRedis := redis.Media.SetObject(ctx, mediaPayload.ID, mediaPayload)
	if errRedis != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de placer le média dans l'Object Cache.", errRedis)
	}
	return nil
}

// GetMediaFromObjectCacheWithNeg récupère un média depuis L1 en distinguant un cache miss normal
// d'un hit sur la sentinelle de cache négatif (`negHit == true`, évitant toute cascade L2/L3).
func GetMediaFromObjectCacheWithNeg(ctx context.Context, mediaID int64) (media_models.MediaPayload, bool, error) {
	raw, errRedis := redis.Media.GetRawStringInt64(ctx, mediaID)
	if errRedis != nil {
		if numan_error.Is(errRedis, redis.ErrNotFound) {
			return media_models.MediaPayload{}, false, numan_error.NewNotFound(numan_error.CodeNotFound, "Média introuvable dans le cache.", errRedis)
		}
		return media_models.MediaPayload{}, false, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de récupérer le média depuis l'Object Cache.", errRedis)
	}

	if IsMediaNegativeCacheRaw(raw) {
		return media_models.MediaPayload{}, true, numan_error.NewNotFound(numan_error.CodeNotFound, "Média introuvable ou expiré.", nil)
	}

	var mediaPayload media_models.MediaPayload
	if errDecode := redis.UnmarshalMsgPackString(raw, &mediaPayload); errDecode != nil {
		return media_models.MediaPayload{}, false, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de décoder le média depuis l'Object Cache.", errDecode)
	}

	// Rejet immédiat si le média est soft-deleted (-1)
	if mediaPayload.Visibility == variables.MediaVisibilitySoftDeleted {
		return media_models.MediaPayload{}, false, numan_error.NewNotFound(numan_error.CodeNotFound, "Ce média a été supprimé.", nil)
	}

	return mediaPayload, false, nil
}

// GetMediaFromObjectCache récupère instantanément les métadonnées en O(1)
// avec un rejet immédiat si le média est soft-deleted ou marqué absent (cache négatif).
func GetMediaFromObjectCache(ctx context.Context, mediaID int64) (media_models.MediaPayload, error) {
	mediaPayload, _, err := GetMediaFromObjectCacheWithNeg(ctx, mediaID)
	return mediaPayload, err
}

// mediaIAScoreLight décode uniquement (Visibility, IAScore) depuis un payload MsgPack MediaPayload
// sans allouer StoragePath ni les champs inutiles lors du calcul de priorité de signalement.
type mediaIAScoreLight struct {
	Visibility int     `msgpack:"visibility"`
	IAScore    float64 `msgpack:"ia_score"`
}

// GetMediaIAScoresFromObjectCacheBatch récupère en 1 seul MGET L1 les scores IA des médias demandés,
// en ignorant les sentinelles de cache négatif et les médias soft-deleted, sans allouer d'AppError sur miss.
func GetMediaIAScoresFromObjectCacheBatch(ctx context.Context, mediaIDs []int64) map[int64]float64 {
	if len(mediaIDs) == 0 || !redis.IsReady() || redis.Media == nil {
		return nil
	}
	raws, found, err := redis.Media.MGetInt64Strings(ctx, mediaIDs)
	if err != nil {
		return nil
	}
	var out map[int64]float64
	for i, id := range mediaIDs {
		if !found[i] || IsMediaNegativeCacheRaw(raws[i]) {
			continue
		}
		var m mediaIAScoreLight
		if errDec := redis.UnmarshalMsgPackString(raws[i], &m); errDec != nil {
			continue
		}
		if m.Visibility == variables.MediaVisibilitySoftDeleted || m.IAScore <= 0 {
			continue
		}
		if out == nil {
			out = make(map[int64]float64, len(mediaIDs))
		}
		out[id] = m.IAScore
	}
	return out
}

// GetMediaBatchFromObjectCache récupère en 1 seul MGET L1 un lot de MediaPayload complets
// (toutes visibilités sauf sentinelle négative) pour le shadowban préventif batché.
func GetMediaBatchFromObjectCache(ctx context.Context, mediaIDs []int64) map[int64]media_models.MediaPayload {
	if len(mediaIDs) == 0 || !redis.IsReady() || redis.Media == nil {
		return nil
	}
	raws, found, err := redis.Media.MGetInt64Strings(ctx, mediaIDs)
	if err != nil {
		return nil
	}
	var out map[int64]media_models.MediaPayload
	for i, id := range mediaIDs {
		if !found[i] || IsMediaNegativeCacheRaw(raws[i]) {
			continue
		}
		var m media_models.MediaPayload
		if errDec := redis.UnmarshalMsgPackString(raws[i], &m); errDec == nil && m.ID != 0 {
			if out == nil {
				out = make(map[int64]media_models.MediaPayload, len(mediaIDs))
			}
			out[id] = m
		}
	}
	return out
}

// GetPostsSliceFromObjectCache récupère un lot de PostPayload depuis L1 en 1 seul MGET
// aligné sur l'ordre de postIDs, sans allouer de slab Vector 224D inutilisé ni de map intermédiaire.
func GetPostsSliceFromObjectCache(ctx context.Context, postIDs []int64) ([]post_models.PostPayload, []bool, error) {
	n := len(postIDs)
	if n == 0 {
		return nil, nil, nil
	}
	posts := make([]post_models.PostPayload, n)
	foundFlags := make([]bool, n)
	if !redis.IsReady() || redis.Posts == nil {
		return posts, foundFlags, nil
	}
	raws, found, err := redis.Posts.MGetInt64Strings(ctx, postIDs)
	if err != nil {
		return posts, foundFlags, err
	}
	for i := range postIDs {
		if !found[i] {
			continue
		}
		if errDec := redis.UnmarshalMsgPackString(raws[i], &posts[i]); errDec == nil {
			foundFlags[i] = true
		}
	}
	return posts, foundFlags, nil
}

// DeleteMediaFromObjectCache purge les métadonnées de la RAM L1.
func DeleteMediaFromObjectCache(ctx context.Context, mediaID int64) error {
	errRedis := redis.Media.DeleteObject(ctx, mediaID)
	if errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de supprimer le média de l'Object Cache.",
			errRedis,
		)
	}
	return nil
}

// DeleteMediaBatchFromObjectCache purge en un seul lot les métadonnées de plusieurs médias de la RAM L1.
func DeleteMediaBatchFromObjectCache(ctx context.Context, mediaIDs []int64) error {
	if len(mediaIDs) == 0 {
		return nil
	}
	if len(mediaIDs) == 1 {
		return DeleteMediaFromObjectCache(ctx, mediaIDs[0])
	}
	if errRedis := redis.Media.DeleteMany(ctx, mediaIDs); errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de supprimer les médias de l'Object Cache.",
			errRedis,
		)
	}
	return nil
}
