package cache_service

import (
	"context"
	"net/http"
	"strconv"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : GESTION DE LA TIMELINE UTILISATEUR (ZSET)
// ############################################################################

// GetTopUserPostIDs récupère la timeline, gère les profils vides, et prévient
// de manière déterministe les cache misses vers MongoDB/Postgres.
func GetTopUserPostIDs(ctx context.Context, userID int64, offset int64, limit int64) ([]int64, error) {
	// ── ÉTAPE 1+2 : EXISTENCE + EXTRACTION PAGINÉE EN 1 RTT (PIPELINE) ──────
	isZSetPresent, idStringsList, errRedis := redis.UserTimeline.ZRevRangeInt64WithExists(ctx, userID, offset, offset+limit-1)
	if errRedis != nil {
		if !isZSetPresent {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeCacheError,
				"Erreur lors de la vérification de l'existence de la timeline utilisateur",
				errRedis,
			)
		}
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Échec de lecture de la timeline utilisateur",
			errRedis,
		)
	}

	if !isZSetPresent {
		// Le retour d'une erreur déclenchera le fallback (L2 -> L3) par la couche appelante
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Timeline utilisateur non présente dans le cache",
			nil,
		)
	}
	parsedPostIDs := make([]int64, 0, len(idStringsList))
	for _, idString := range idStringsList {
		if idString == variables.UserTimelineEmptyMarker {
			continue
		}
		if id, err := strconv.ParseInt(idString, 10, 64); err == nil {
			parsedPostIDs = append(parsedPostIDs, id)
		}
	}

	return parsedPostIDs, nil
}

// MarkUserTimelineEmpty injecte un marqueur fictif pour sceller le Cache Hit
// et indiquer qu'un utilisateur n'a réellement aucune publication à son actif (1 RTT atomique).
func MarkUserTimelineEmpty(ctx context.Context, userID int64) error {
	members := [1]redis.ZMember{{Score: 0, Member: variables.UserTimelineEmptyMarker}}
	errRedis := redis.UserTimeline.ZSetReplaceAtomic(ctx, userID, members[:], 0)
	if errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de marquer la timeline comme vide",
			errRedis,
		)
	}
	return nil
}

// ReplaceUserTimeline reconstruit atomiquement la timeline ZSET d'un utilisateur en 1 seul RTT (DEL + ZADD + EXPIRE).
func ReplaceUserTimeline(ctx context.Context, userID int64, posts []post_models.PostPayload) error {
	if len(posts) == 0 {
		return MarkUserTimelineEmpty(ctx, userID)
	}
	if redis.UserTimeline == nil || !redis.UserTimeline.IsReady() {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Timeline cache non initialisée", nil)
	}
	members := make([]redis.ZMember, len(posts))
	for i, p := range posts {
		members[i] = redis.ZMember{Score: float64(p.CreatedAt), Member: strconv.FormatInt(p.ID, 10)}
	}
	if err := redis.UserTimeline.ZSetReplaceAtomic(ctx, userID, members, 0); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Échec de la reconstruction atomique de la timeline utilisateur",
			err,
		)
	}
	return nil
}

// AddPostsToUserProfileBatch insère en lot une liste de posts dans la timeline ZSET d'un utilisateur (1 seul pipeline Redis).
func AddPostsToUserProfileBatch(ctx context.Context, userID int64, posts []post_models.PostPayload) error {
	if len(posts) == 0 {
		return nil
	}
	if len(posts) == 1 {
		return AddPostToUserProfile(ctx, userID, posts[0].ID, float64(posts[0].CreatedAt))
	}
	if redis.UserTimeline == nil || !redis.UserTimeline.IsReady() {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Timeline cache non initialisée", nil)
	}
	members := make([]redis.ZAddItem, len(posts))
	for i, p := range posts {
		members[i] = redis.ZAddItem{Score: float64(p.CreatedAt), Member: strconv.FormatInt(p.ID, 10)}
	}
	if err := redis.UserTimeline.ZRemAndAddMany(ctx, userID, variables.UserTimelineEmptyMarker, members); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Échec de l'ajout batch des posts dans la timeline utilisateur",
			err,
		)
	}
	return nil
}

// PurgeUserTimeline détruit totalement le ZSET associé à l'utilisateur.
func PurgeUserTimeline(ctx context.Context, userID int64) error {
	// DeleteObject encapsule le DEL physique de la clé Redis (Pur DDD)
	errRedis := redis.UserTimeline.DeleteObject(ctx, userID)
	if errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Erreur lors de la purge de la timeline utilisateur",
			errRedis,
		)
	}
	return nil
}

// AddPostToUserProfile insère un nouveau post au sommet de la timeline et retire
// automatiquement le marqueur "profil vide" s'il existait.
func AddPostToUserProfile(ctx context.Context, userID int64, postID int64, timestampScore float64) error {

	// Nettoyage préventif
	if errRem := redis.UserTimeline.ZRem(ctx, userID, variables.UserTimelineEmptyMarker); errRem != nil {
		numan_log.Warn(ctx).Err(errRem).Dep(numan_log.DepRedis).TargetUserID(userID).PostID(postID).Msg("user_timeline_empty_marker_remove_failed")
	}

	postIDString := strconv.FormatInt(postID, 10)
	errRedis := redis.UserTimeline.ZAdd(ctx, userID, timestampScore, postIDString)
	if errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Échec de l'ajout du post dans la timeline utilisateur",
			errRedis,
		)
	}

	return nil
}

// RemovePostFromUserProfile expulse l'ID d'une publication de la timeline (ex: Soft Delete).
func RemovePostFromUserProfile(ctx context.Context, userID int64, postID int64) error {
	postIDString := strconv.FormatInt(postID, 10)
	errRedis := redis.UserTimeline.ZRem(ctx, userID, postIDString)
	if errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Échec du retrait du post dans la timeline utilisateur",
			errRedis,
		)
	}
	return nil
}
