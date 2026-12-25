package object_cache_service

import (
	"bytes"
	"context"
	"net/http"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/vmihailenco/msgpack/v5"
)

var postBatchBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 2048))
	},
}

// ############################################################################
// # SERVICE : OBJECT CACHE (PUBLICATIONS / POSTS LFU)
// ############################################################################

// GetPostFromObjectCache récupère un post depuis le cache L1.
func GetPostFromObjectCache(ctx context.Context, postID int64) (post_models.PostPayload, error) {
	var postPayload post_models.PostPayload

	errRedis := redis.Posts.GetObjectInt64(ctx, postID, &postPayload)
	if errRedis != nil {
		if numan_error.Is(errRedis, redis.ErrNotFound) {
			return post_models.PostPayload{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Publication introuvable dans le cache.", errRedis)
		}
		return post_models.PostPayload{}, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de récupérer le post depuis l'Object Cache.", errRedis)
	}

	return postPayload, nil
}

// GetPostsFromObjectCacheBatch récupère un lot de posts depuis le cache L1 en un seul MGET.
// Utilise un slab []float32 contigu unique pour éliminer les growSliceValue répétés lors du décodage MsgPack des vecteurs.
func GetPostsFromObjectCacheBatch(ctx context.Context, postIDs []int64) (map[int64]post_models.PostPayload, error) {
	out := make(map[int64]post_models.PostPayload, len(postIDs))
	if len(postIDs) == 0 {
		return out, nil
	}
	res, err := redis.Posts.GetMany(ctx, postIDs)
	if err != nil {
		return out, err
	}
	if len(res.Found) == 0 {
		return out, nil
	}

	dim := variables.VectorDimTotal
	slab := make([]float32, len(res.Found)*dim)
	off := 0
	for id, raw := range res.Found {
		var p post_models.PostPayload
		p.Vector = slab[off : off : off+dim]
		if errDec := redis.UnmarshalMsgPackBytes(raw, &p); errDec == nil {
			out[id] = p
			off += dim
		}
	}
	return out, nil
}

// SetPostInObjectCache enregistre ou met à jour un post dans le cache L1.
func SetPostInObjectCache(ctx context.Context, postPayload post_models.PostPayload) error {
	errRedis := redis.Posts.SetObject(ctx, postPayload.ID, postPayload)
	if errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de sauvegarder le post dans l'Object Cache.",
			errRedis,
		)
	}
	return nil
}

// SetPostsInObjectCacheBatch enregistre un lot de posts dans le cache L1 en un seul pipeline (SetManyRaw)
// avec encodage MsgPack dans un buffer pré-alloué unique pour éviter les bytes.growSlice répétés.
func SetPostsInObjectCacheBatch(ctx context.Context, posts []post_models.PostPayload) error {
	if len(posts) == 0 {
		return nil
	}
	if len(posts) == 1 {
		return SetPostInObjectCache(ctx, posts[0])
	}

	buf := postBatchBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		if buf.Cap() <= 1<<20 {
			postBatchBufPool.Put(buf)
		}
	}()

	enc := msgpack.NewEncoder(buf)
	items := make([]redis.EncodedInt64Item, len(posts))
	// On mémorise les offsets dans le buffer unique pour un seul backing array.
	offsets := make([]int, len(posts))
	for i := range posts {
		start := buf.Len()
		if err := enc.Encode(&posts[i]); err != nil {
			return numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeCacheError,
				"Impossible d'encoder le lot de posts pour l'Object Cache.",
				err,
			)
		}
		offsets[i] = start
	}
	allBytes := buf.Bytes()
	for i := range posts {
		end := len(allBytes)
		if i+1 < len(posts) {
			end = offsets[i+1]
		}
		items[i] = redis.EncodedInt64Item{
			ID:   posts[i].ID,
			Data: allBytes[offsets[i]:end],
		}
	}

	if errRedis := redis.Posts.SetManyRaw(ctx, items); errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de sauvegarder le lot de posts dans l'Object Cache.",
			errRedis,
		)
	}
	return nil
}

// DeletePostFromObjectCache purge instantanément un post du cache L1.
func DeletePostFromObjectCache(ctx context.Context, postID int64) error {
	errRedis := redis.Posts.DeleteObject(ctx, postID)
	if errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de supprimer le post de l'Object Cache.",
			errRedis,
		)
	}
	return nil
}

// IsPostInObjectCache vérifie silencieusement et rapidement si un post est en RAM (O(1)).
func IsPostInObjectCache(ctx context.Context, postID int64) bool {
	isExists, errRedis := redis.Posts.ExistsInt64(ctx, postID)
	if errRedis != nil {
		numan_log.Warn(ctx).Err(errRedis).Dep(numan_log.DepRedis).PostID(postID).Msg("post_l1_exists_check_failed")
		return false
	}
	return isExists
}
