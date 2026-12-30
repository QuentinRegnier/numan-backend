package object_cache_service

import (
	"bytes"
	"context"
	"net/http"
	"strconv"
	"unsafe"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/map_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/vmihailenco/msgpack/v5"
)

func encodePOIReviewsSlab(reviews []map_models.POIReviewPayload) ([]redis.EncodedInt64Item, error) {
	if len(reviews) == 0 {
		return nil, nil
	}
	buf := bytes.NewBuffer(make([]byte, 0, len(reviews)*160))
	ends := make([]int, len(reviews))
	enc := msgpack.GetEncoder()
	enc.Reset(buf)
	for i := range reviews {
		if errMarshal := enc.Encode(&reviews[i]); errMarshal != nil {
			msgpack.PutEncoder(enc)
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeCacheError,
				"Impossible de sérialiser l'avis POI pour l'Object Cache.",
				errMarshal,
			)
		}
		ends[i] = buf.Len()
	}
	msgpack.PutEncoder(enc)

	slab := buf.Bytes()
	encoded := make([]redis.EncodedInt64Item, len(reviews))
	start := 0
	for i, end := range ends {
		encoded[i] = redis.EncodedInt64Item{
			ID:   reviews[i].ID,
			Data: slab[start:end],
		}
		start = end
	}
	return encoded, nil
}

// ############################################################################
// # SERVICE : OBJECT & ZSET CACHE (AVIS & NOTES DE POI)
// ############################################################################

func userPOIReviewIndexKey(poiID, userID int64) string {
	var stack [48]byte
	buf := strconv.AppendInt(stack[:0], poiID, 10)
	buf = append(buf, ':')
	buf = strconv.AppendInt(buf, userID, 10)
	return string(buf)
}

// GetPOIReviewFromObjectCache récupère un avis/note POI unique depuis le cache objet Redis L1.
func GetPOIReviewFromObjectCache(ctx context.Context, reviewID int64) (map_models.POIReviewPayload, error) {
	var review map_models.POIReviewPayload
	errRedis := redis.POIReviews.GetObjectInt64(ctx, reviewID, &review)
	if errRedis != nil {
		if numan_error.Is(errRedis, redis.ErrNotFound) {
			return map_models.POIReviewPayload{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Avis POI introuvable dans le cache.", errRedis)
		}
		return map_models.POIReviewPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de récupérer l'avis POI depuis l'Object Cache.",
			errRedis,
		)
	}
	return review, nil
}

// GetPOIReviewsBatchFromObjectCache récupère un lot d'avis POI en un seul aller-retour MGET Redis L1.
func GetPOIReviewsBatchFromObjectCache(ctx context.Context, reviewIDs []int64) (map[int64]map_models.POIReviewPayload, []int64, error) {
	found := make(map[int64]map_models.POIReviewPayload, len(reviewIDs))
	if len(reviewIDs) == 0 {
		return found, nil, nil
	}

	raws, okFlags, err := redis.POIReviews.MGetInt64Strings(ctx, reviewIDs)
	if err != nil {
		return nil, reviewIDs, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de récupérer le lot d'avis POI depuis l'Object Cache.",
			err,
		)
	}

	var missingIDs []int64
	for i, id := range reviewIDs {
		if !okFlags[i] || len(raws[i]) == 0 {
			missingIDs = append(missingIDs, id)
			continue
		}
		var review map_models.POIReviewPayload
		if errUnmarshal := redis.UnmarshalMsgPackString(raws[i], &review); errUnmarshal != nil {
			numan_log.Warn(ctx).Err(errUnmarshal).Dep(numan_log.DepRedis).Entity("poi_review", id).Msg("poi_review_l1_unmarshal_failed")
			missingIDs = append(missingIDs, id)
			continue
		}
		found[id] = review
	}

	return found, missingIDs, nil
}

// SetPOIReviewInObjectCache enregistre ou met à jour un avis/note POI dans l'Object Cache Redis L1.
func SetPOIReviewInObjectCache(ctx context.Context, review map_models.POIReviewPayload) error {
	if err := redis.POIReviews.SetObjectInt64(ctx, review.ID, &review); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de sauvegarder l'avis POI dans l'Object Cache.",
			err,
		)
	}
	return nil
}

// SetPOIReviewsBatchInObjectCache enregistre un lot d'avis POI dans l'Object Cache L1 en un seul pipeline.
func SetPOIReviewsBatchInObjectCache(ctx context.Context, reviews []map_models.POIReviewPayload) error {
	if len(reviews) == 0 {
		return nil
	}

	encoded, errEnc := encodePOIReviewsSlab(reviews)
	if errEnc != nil {
		return errEnc
	}

	if err := redis.POIReviews.SetManyRaw(ctx, encoded); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de sauvegarder le lot d'avis POI dans l'Object Cache.",
			err,
		)
	}
	return nil
}

// DeletePOIReviewFromObjectCache supprime un avis/note POI de l'Object Cache L1.
func DeletePOIReviewFromObjectCache(ctx context.Context, reviewID int64) error {
	if err := redis.POIReviews.DeleteObject(ctx, reviewID); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de supprimer l'avis POI de l'Object Cache.",
			err,
		)
	}
	return nil
}

// GetUserPOIReviewID récupère l'identifiant de l'avis unique d'un utilisateur pour un POI donné depuis l'index L1.
func GetUserPOIReviewID(ctx context.Context, poiID, userID int64) (int64, error) {
	id, err := redis.POIReviewUserIndex.GetInt64(ctx, userPOIReviewIndexKey(poiID, userID))
	if err != nil {
		if numan_error.Is(err, redis.ErrNotFound) {
			return 0, numan_error.NewNotFound(numan_error.CodeNotFound, "Index utilisateur/avis POI introuvable dans le cache.", err)
		}
		return 0, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de lire l'index d'avis POI utilisateur dans le cache.",
			err,
		)
	}
	return id, nil
}

// SetUserPOIReviewID enregistre la correspondance (poi_id, user_id) -> review_id dans l'index L1.
func SetUserPOIReviewID(ctx context.Context, poiID, userID, reviewID int64) error {
	if err := redis.POIReviewUserIndex.SetPrimitive(ctx, userPOIReviewIndexKey(poiID, userID), reviewID); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible d'enregistrer l'index d'avis POI utilisateur dans le cache.",
			err,
		)
	}
	return nil
}

// DeleteUserPOIReviewID supprime la correspondance (poi_id, user_id) -> review_id de l'index L1.
func DeleteUserPOIReviewID(ctx context.Context, poiID, userID int64) error {
	if err := redis.POIReviewUserIndex.DeletePrimitive(ctx, userPOIReviewIndexKey(poiID, userID)); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de supprimer l'index d'avis POI utilisateur du cache.",
			err,
		)
	}
	return nil
}

// AddTextReviewToZSET indexe un avis textuel (Content != "") dans le ZSET du POI, plafonné à MaxZsetPOIReview.
// ZAddWithCap applique déjà le DefaultTTL atomiquement via Lua, aucun RefreshTTL supplémentaire n'est requis.
func AddTextReviewToZSET(ctx context.Context, poiID, reviewID, createdAt int64) error {
	member := strconv.FormatInt(reviewID, 10)
	if err := redis.POIReviewsByPOI.ZAddWithCap(ctx, poiID, float64(createdAt), member, variables.MaxZsetPOIReview); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible d'indexer l'avis textuel du POI dans le ZSET.",
			err,
		)
	}
	return nil
}

// RemoveTextReviewFromZSET retire un avis du ZSET des avis textuels d'un POI.
func RemoveTextReviewFromZSET(ctx context.Context, poiID, reviewID int64) error {
	member := strconv.FormatInt(reviewID, 10)
	if err := redis.POIReviewsByPOI.ZRem(ctx, poiID, member); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de retirer l'avis du ZSET du POI.",
			err,
		)
	}
	return nil
}

// GetPOIReviewIDsFromZSET récupère les identifiants des avis textuels récents d'un POI depuis le ZSET L1.
func GetPOIReviewIDsFromZSET(ctx context.Context, poiID int64, offset, limit int) ([]int64, error) {
	if limit <= 0 {
		return []int64{}, nil
	}
	idStrings, err := redis.POIReviewsByPOI.ZRevRange(ctx, poiID, int64(offset), int64(offset+limit-1))
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de lire les identifiants d'avis POI depuis le ZSET.",
			err,
		)
	}
	return pkg.ParseInt64List(idStrings), nil
}

// PurgePOIReviewsFromL1 supprime du cache L1 tous les avis textuels indexés d'un POI soft-deleted
// (objets avis, index utilisateur et ZSET du POI).
func PurgePOIReviewsFromL1(ctx context.Context, poiID int64) {
	if poiID <= 0 {
		return
	}
	idStrings, errRedis := redis.POIReviewsByPOI.ZRevRange(ctx, poiID, 0, -1)
	if errRedis != nil {
		numan_log.Warn(ctx).Err(errRedis).Dep(numan_log.DepRedis).Entity("poi", poiID).Action(numan_log.ActionEvict).Msg("poi_reviews_zset_list_for_purge_failed")
	} else if len(idStrings) > 0 {
		reviewIDs := pkg.ParseInt64List(idStrings)
		if foundMap, _, errBatch := GetPOIReviewsBatchFromObjectCache(ctx, reviewIDs); errBatch != nil {
			numan_log.Warn(ctx).Err(errBatch).Dep(numan_log.DepRedis).Entity("poi", poiID).Action(numan_log.ActionEvict).Msg("poi_reviews_batch_read_for_purge_failed")
		} else {
			for _, r := range foundMap {
				if errDelIdx := DeleteUserPOIReviewID(ctx, poiID, r.UserID); errDelIdx != nil {
					numan_log.Warn(ctx).Err(errDelIdx).Dep(numan_log.DepRedis).Entity("poi", poiID).TargetUserID(r.UserID).Action(numan_log.ActionEvict).Msg("poi_review_user_index_delete_failed")
				}
			}
		}
		if errDelBatch := redis.POIReviews.DeleteMany(ctx, reviewIDs); errDelBatch != nil {
			numan_log.Warn(ctx).Err(errDelBatch).Dep(numan_log.DepRedis).Entity("poi", poiID).Action(numan_log.ActionEvict).Msg("poi_reviews_objects_purge_failed")
		}
	}

	if errDelZ := redis.POIReviewsByPOI.DeleteObject(ctx, poiID); errDelZ != nil {
		numan_log.Warn(ctx).Err(errDelZ).Dep(numan_log.DepRedis).Entity("poi", poiID).Action(numan_log.ActionEvict).Msg("poi_reviews_zset_delete_failed")
	}
}

// PrefetchPOIAndUserReviewID récupère un POI et l'ID d'avis utilisateur en 1 seul pipeline L1.
func PrefetchPOIAndUserReviewID(ctx context.Context, poiID, userID int64) (map_models.POIPayload, bool, int64, bool, error) {
	var poi map_models.POIPayload
	poiFound, reviewID, idxFound, err := redis.PrefetchPOIAndUserReviewID(ctx, poiID, userID, &poi)
	if err != nil {
		return map_models.POIPayload{}, false, 0, false, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de précharger le POI et l'index d'avis utilisateur depuis Redis L1.",
			err,
		)
	}
	return poi, poiFound, reviewID, idxFound, nil
}

// PrefetchPOIAndReviewIDs récupère un POI et les IDs paginés du ZSET d'avis textuels en 1 seul pipeline L1.
func PrefetchPOIAndReviewIDs(ctx context.Context, poiID int64, offset, limit int) (map_models.POIPayload, bool, []int64, error) {
	var poi map_models.POIPayload
	poiFound, idStrings, zsetErr, err := redis.PrefetchPOIAndReviewZSET(ctx, poiID, offset, limit, &poi)
	if err != nil {
		return map_models.POIPayload{}, false, nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de précharger le POI et la liste d'avis depuis Redis L1.",
			err,
		)
	}
	if zsetErr != nil || len(idStrings) == 0 {
		return poi, poiFound, nil, nil
	}
	return poi, poiFound, pkg.ParseInt64List(idStrings), nil
}

// SavePOIReviewL1Pipeline écrit l'avis, l'index utilisateur, le POI et le ZSET en 1 seul pipeline L1.
func SavePOIReviewL1Pipeline(ctx context.Context, review map_models.POIReviewPayload, poi map_models.POIPayload, isUpdate, oldHadText bool) error {
	var addScore *float64
	removeZSET := false
	if review.Content != "" {
		s := float64(review.CreatedAt)
		addScore = &s
	} else if isUpdate && oldHadText {
		removeZSET = true
	}

	if err := redis.SavePOIReviewL1Pipeline(ctx, poi.ID, review.UserID, review.ID, &review, &poi, addScore, removeZSET, variables.MaxZsetPOIReview); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de sauvegarder l'avis POI en pipeline dans Redis L1.",
			err,
		)
	}
	return nil
}

// PrefetchPOIAndReviewsL1 récupère en 1 seul RTT L1 le POI, les IDs paginés du ZSET d'avis textuels
// et les payloads d'avis déjà présents en Object Cache sans allouer de map intermédiaire sur le hit path.
func PrefetchPOIAndReviewsL1(
	ctx context.Context,
	poiID int64,
	offset, limit int,
) (map_models.POIPayload, bool, []int64, []map_models.POIReviewPayload, []bool, []int64, error) {
	var poi map_models.POIPayload
	poiFound, reviewIDs, rawReviews, foundFlags, err := redis.PrefetchPOIAndReviewsL1(ctx, poiID, offset, limit, &poi)
	if err != nil {
		return map_models.POIPayload{}, false, nil, nil, nil, nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de précharger le POI et ses avis depuis Redis L1.",
			err,
		)
	}
	if len(reviewIDs) == 0 {
		return poi, poiFound, nil, nil, nil, nil, nil
	}

	reviews := make([]map_models.POIReviewPayload, len(reviewIDs))
	present := make([]bool, len(reviewIDs))
	var missingIDs []int64
	for i, id := range reviewIDs {
		if i >= len(foundFlags) || !foundFlags[i] || len(rawReviews[i]) == 0 {
			missingIDs = append(missingIDs, id)
			continue
		}
		if errUnmarshal := redis.UnmarshalMsgPackString(rawReviews[i], &reviews[i]); errUnmarshal != nil {
			numan_log.Warn(ctx).Err(errUnmarshal).Dep(numan_log.DepRedis).Entity("poi_review", id).Msg("poi_review_l1_unmarshal_failed")
			missingIDs = append(missingIDs, id)
			continue
		}
		present[i] = true
	}

	return poi, poiFound, reviewIDs, reviews, present, missingIDs, nil
}

// RehydratePOIAndReviewsL1 réhydrate en 1 seule passe Redis L1 le POI parent (optionnel),
// le lot d'avis actifs (Object Cache) et le ZSET des avis textuels (ZADD multi-membres + cap + TTL).
func RehydratePOIAndReviewsL1(
	ctx context.Context,
	poiID int64,
	poi *map_models.POIPayload,
	liveReviews []map_models.POIReviewPayload,
	zsetReviews []map_models.POIReviewPayload,
) error {
	if poi == nil && len(liveReviews) == 0 && len(zsetReviews) == 0 {
		return nil
	}

	encoded, errEnc := encodePOIReviewsSlab(liveReviews)
	if errEnc != nil {
		return errEnc
	}

	var zsetMembers []redis.ZSetScoreMember
	if len(zsetReviews) > 0 {
		zsetMembers = make([]redis.ZSetScoreMember, len(zsetReviews))
		buf := make([]byte, 0, len(zsetReviews)*20)
		ends := make([]int, len(zsetReviews))
		for i := range zsetReviews {
			buf = strconv.AppendInt(buf, zsetReviews[i].ID, 10)
			ends[i] = len(buf)
		}
		slab := unsafe.String(unsafe.SliceData(buf), len(buf))
		start := 0
		for i, end := range ends {
			zsetMembers[i] = redis.ZSetScoreMember{
				Score:  float64(zsetReviews[i].CreatedAt),
				Member: slab[start:end],
			}
			start = end
		}
	}

	var poiLon, poiLat float64
	hasPOI := poi != nil
	if hasPOI {
		poiLon = poi.Longitude
		poiLat = poi.Latitude
	}

	if err := redis.RehydratePOIAndReviewsL1Pipeline(
		ctx,
		poiID,
		poi,
		poiLon,
		poiLat,
		hasPOI,
		GlobalPOIGeoIndexKey,
		encoded,
		zsetMembers,
		variables.MaxZsetPOIReview,
	); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de réhydrater le POI et ses avis dans Redis L1.",
			err,
		)
	}
	return nil
}

// DeletePOIReviewL1Pipeline supprime l'avis, son index utilisateur, son entrée ZSET et met à jour le POI en 1 seul pipeline L1.
func DeletePOIReviewL1Pipeline(ctx context.Context, poi map_models.POIPayload, userID, reviewID int64) error {
	if err := redis.DeletePOIReviewL1Pipeline(ctx, poi.ID, userID, reviewID, &poi); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de supprimer l'avis POI en pipeline dans Redis L1.",
			err,
		)
	}
	return nil
}
