package object_cache_service

import (
	"bytes"
	"context"
	"net/http"
	"strconv"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/vmihailenco/msgpack/v5"
)

// ############################################################################
// # SERVICE : OBJECT CACHE (COMMENTAIRES LFU & ZSET DE TRI)
// ############################################################################

// GetCommentFromObjectCache récupère un commentaire depuis le cache L1.
func GetCommentFromObjectCache(ctx context.Context, commentID int64) (comment_models.CommentPayload, error) {
	var commentPayload comment_models.CommentPayload

	errRedis := redis.Comments.GetObject(ctx, commentID, &commentPayload)
	if errRedis != nil {
		if numan_error.Is(errRedis, redis.ErrNotFound) {
			return comment_models.CommentPayload{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Commentaire introuvable dans le cache.", errRedis)
		}
		return comment_models.CommentPayload{}, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de récupérer le commentaire depuis l'Object Cache.", errRedis)
	}

	return commentPayload, nil
}

var commentBatchBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 2048))
	},
}

// GetCommentsFromObjectCacheBatch récupère un lot de commentaires depuis le cache L1 en un seul MGET/pipeline
// sans allocation de map intermédiaire ni copie []byte.
// Retourne la map des commentaires décodés ainsi que la liste des IDs absents ou illisibles.
func GetCommentsFromObjectCacheBatch(ctx context.Context, commentIDs []int64) (map[int64]comment_models.CommentPayload, []int64, error) {
	if len(commentIDs) == 0 {
		return make(map[int64]comment_models.CommentPayload), nil, nil
	}

	raws, hits, errRedis := redis.Comments.MGetInt64Strings(ctx, commentIDs)
	if errRedis != nil {
		return nil, nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de récupérer le lot de commentaires depuis l'Object Cache.", errRedis)
	}

	found := make(map[int64]comment_models.CommentPayload, len(commentIDs))
	var missing []int64
	for i, id := range commentIDs {
		if !hits[i] {
			missing = append(missing, id)
			continue
		}
		var payload comment_models.CommentPayload
		if errUnmarshal := redis.UnmarshalMsgPackString(raws[i], &payload); errUnmarshal != nil {
			missing = append(missing, id)
			continue
		}
		found[id] = payload
	}
	return found, missing, nil
}

// SetCommentInObjectCache enregistre ou met à jour un commentaire dans le cache L1.
func SetCommentInObjectCache(ctx context.Context, commentPayload comment_models.CommentPayload) error {
	errRedis := redis.Comments.SetObject(ctx, commentPayload.ID, commentPayload)
	if errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de sauvegarder le commentaire dans l'Object Cache.",
			errRedis,
		)
	}
	return nil
}

// SetCommentsInObjectCacheBatch enregistre un lot de commentaires dans l'Object Cache L1 en un seul pipeline (SetManyRaw)
// avec encodage MsgPack dans un buffer poolé unique pour éliminer le boxing et les allocations répétées.
func SetCommentsInObjectCacheBatch(ctx context.Context, comments []comment_models.CommentPayload) error {
	if len(comments) == 0 {
		return nil
	}
	if len(comments) == 1 {
		return SetCommentInObjectCache(ctx, comments[0])
	}

	buf := commentBatchBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		if buf.Cap() <= 1<<20 {
			commentBatchBufPool.Put(buf)
		}
	}()

	enc := msgpack.GetEncoder()
	enc.Reset(buf)
	offsets := make([]int, len(comments))
	for i := range comments {
		offsets[i] = buf.Len()
		if err := enc.Encode(&comments[i]); err != nil {
			msgpack.PutEncoder(enc)
			return numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeCacheError,
				"Impossible d'encoder le lot de commentaires pour l'Object Cache.",
				err,
			)
		}
	}
	msgpack.PutEncoder(enc)

	allBytes := buf.Bytes()
	items := make([]redis.EncodedInt64Item, len(comments))
	for i := range comments {
		end := len(allBytes)
		if i+1 < len(comments) {
			end = offsets[i+1]
		}
		items[i] = redis.EncodedInt64Item{
			ID:   comments[i].ID,
			Data: allBytes[offsets[i]:end],
		}
	}

	if errRedis := redis.Comments.SetManyRaw(ctx, items); errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de sauvegarder le lot de commentaires dans l'Object Cache.",
			errRedis,
		)
	}
	return nil
}

// AddCommentsToZSETBatch réhydrate en 1 seul pipeline les ZSETs de commentaires de plusieurs posts.
func AddCommentsToZSETBatch(ctx context.Context, items []redis.ZSetCapBatchItem) error {
	if len(items) == 0 {
		return nil
	}
	if errRedis := redis.PostComments.ZAddWithCapBatch(ctx, items, variables.MaxZsetPostComment); errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible d'ajouter les commentaires aux ZSETs du cache.",
			errRedis,
		)
	}
	return nil
}

// DeleteCommentFromObjectCache purge instantanément un commentaire du cache L1.
func DeleteCommentFromObjectCache(ctx context.Context, commentID int64) error {
	errRedis := redis.Comments.DeleteObject(ctx, commentID)
	if errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de supprimer le commentaire de l'Object Cache.",
			errRedis,
		)
	}
	return nil
}

// ############################################################################
// # GESTION DU TRI HYBRIDE DES COMMENTAIRES (ZSET L1)
// ############################################################################

// GetTopCommentIDs récupère les IDs des meilleurs commentaires depuis le ZSET (O(log(N) + M)).
func GetTopCommentIDs(ctx context.Context, postID int64, paginationOffset int64, paginationLimit int64) ([]int64, error) {
	idStringsList, errRedis := redis.PostComments.ZRevRange(ctx, postID, paginationOffset, paginationOffset+paginationLimit-1)
	if errRedis != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de lire les identifiants de commentaires depuis le cache.",
			errRedis,
		)
	}

	parsedCommentIDsList := pkg.ParseInt64List(idStringsList)

	return parsedCommentIDsList, nil
}

// AddCommentToZSET ajoute un commentaire dans le ZSET associé à une publication, plafonné par configuration.
func AddCommentToZSET(ctx context.Context, postID int64, commentID int64, commentScore float64) error {
	commentIDString := strconv.FormatInt(commentID, 10)

	errZAdd := redis.PostComments.ZAddWithCap(ctx, postID, commentScore, commentIDString, variables.MaxZsetPostComment)
	if errZAdd != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible d'ajouter le commentaire au ZSET du cache.",
			errZAdd,
		)
	}

	// ZAddWithCap applique déjà le DefaultTTL atomiquement dans le script Lua (zaddCapScript).
	return nil
}

// RemoveCommentFromZSET retire un commentaire du ZSET d'une publication.
func RemoveCommentFromZSET(ctx context.Context, postID int64, commentID int64) error {
	commentIDString := strconv.FormatInt(commentID, 10)

	errZRem := redis.PostComments.ZRem(ctx, postID, commentIDString)
	if errZRem != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de supprimer le commentaire du ZSET du cache.",
			errZRem,
		)
	}

	return nil
}

// IncrementCommentScoreInZSET applique un delta de score sur un commentaire dans le ZSET.
func IncrementCommentScoreInZSET(ctx context.Context, postID int64, commentID int64, scoreIncrement float64) error {
	commentIDString := strconv.FormatInt(commentID, 10)

	errIncr := redis.PostComments.ZIncrBy(ctx, postID, scoreIncrement, commentIDString)
	if errIncr != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible d'incrémenter le score du commentaire dans le ZSET du cache.",
			errIncr,
		)
	}

	// ZAddWithCap applique déjà le DefaultTTL atomiquement dans le script Lua (zaddCapScript).
	return nil
}

// PurgePostCommentsFromL1 supprime à la fois tous les payloads de commentaires de l'Object Cache
// et atomise le ZSET de tri associé à la publication.
func PurgePostCommentsFromL1(ctx context.Context, postID int64) {
	idStringsList, errRedis := redis.PostComments.ZRevRange(ctx, postID, 0, -1)
	if errRedis != nil {
		numan_log.Warn(ctx).Err(errRedis).Dep(numan_log.DepRedis).PostID(postID).Action(numan_log.ActionEvict).Msg("post_comments_zset_list_for_purge_failed")
	} else {
		parsedCommentIDsList := pkg.ParseInt64List(idStringsList)
		if len(parsedCommentIDsList) > 0 {
			if errDel := redis.Comments.DeleteMany(ctx, parsedCommentIDsList); errDel != nil {
				numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).PostID(postID).Action(numan_log.ActionEvict).Msg("comment_object_cache_batch_purge_failed")
			}
		}
	}

	// Atomisation complète du ZSET de la publication
	if errDel := redis.PostComments.DeleteObject(ctx, postID); errDel != nil {
		numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).PostID(postID).Action(numan_log.ActionEvict).Msg("post_comments_zset_delete_failed")
	}
}
