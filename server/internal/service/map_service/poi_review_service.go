package map_service

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/map_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/QuentinRegnier/numan-backend/server/internal/worker"
)

// ############################################################################
// # SERVICE : AVIS & NOTES DES POINTS D'INTÉRÊT (UNIFIÉ + COMPTEURS BATCH)
// ############################################################################

// CreatePOIReviewService crée ou met à jour l'avis/note unique d'un utilisateur pour un POI.
// Une note sans texte est stockée de manière unifiée avec Content = "".
// Ne déclenche JAMAIS de mise à jour complète de POIPayload en base :
// - Met à jour instantanément le POIPayload en RAM (L1)
// - Enregistre le delta (rating_sum, review_count) dans Interaction Worker pour flush batché
// - Envoie le POIReviewPayload en Write-Behind vers PostgreSQL L3
func CreatePOIReviewService(
	ctx context.Context,
	callerID int64,
	input map_models.CreatePOIReviewInput,
) (map_models.CreatePOIReviewOutput, error) {
	if callerID <= 0 {
		return map_models.CreatePOIReviewOutput{}, numan_error.NewUnauthorized(
			numan_error.CodeUnauthorized,
			"Authentification requise pour noter un point d'intérêt.",
			nil,
		)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by map_models.CreatePOIReviewInput.Validate; propagate it without wrapping again.
		return map_models.CreatePOIReviewOutput{}, err
	}

	content := strings.TrimSpace(input.Content)

	// 1. Préchargement pipeline L1 : POI parent + index avis utilisateur en 1 RTT
	poi, poiFound, prefetchedReviewID, idxFound, errPrefetch := object_cache_service.PrefetchPOIAndUserReviewID(ctx, input.POIID, callerID)
	if errPrefetch != nil {
		return map_models.CreatePOIReviewOutput{}, errPrefetch
	}
	if poiFound {
		if poi.Visibility < variables.POIVisibilityPublic {
			if errDel := object_cache_service.DeletePOIsFromObjectCache(ctx, []int64{input.POIID}); errDel != nil {
				numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).Entity("poi", input.POIID).Action(numan_log.ActionEvict).Msg("poi_soft_deleted_l1_evict_failed")
			}
			return map_models.CreatePOIReviewOutput{}, numan_error.NewNotFound(
				numan_error.CodeNotFound,
				fmt.Sprintf("Le point d'intérêt %d est introuvable.", input.POIID),
				nil,
			)
		}
	} else {
		var errPOI error
		poi, errPOI = getPOIFromL3AndRehydrate(ctx, input.POIID)
		if errPOI != nil {
			return map_models.CreatePOIReviewOutput{}, errPOI
		}
	}

	// 2. Vérification d'existence d'un avis/note précédent (contrainte 1 avis par utilisateur et par POI)
	existing, exists, errFind := resolveUserPOIReviewWithPrefetch(ctx, input.POIID, callerID, prefetchedReviewID, idxFound)
	if errFind != nil {
		// Error already wrapped by resolveUserPOIReviewWithPrefetch; propagate it without wrapping again.
		return map_models.CreatePOIReviewOutput{}, errFind
	}

	now := domain.NowMillis()
	var (
		review      map_models.POIReviewPayload
		isUpdate    bool
		oldHadText  bool
		ratingDelta int64
		countDelta  int
	)

	if exists {
		isUpdate = true
		oldHadText = strings.TrimSpace(existing.Content) != ""
		ratingDelta = int64(input.Rating) - int64(existing.Rating)
		countDelta = 0

		review = existing
		review.Rating = input.Rating
		review.Content = content
		review.Visibility = variables.POIReviewVisibilityPublic
		review.UpdatedAt = now
	} else {
		reviewID := pkg.GenerateID()
		if reviewID == 0 {
			reviewID = now
		}
		ratingDelta = int64(input.Rating)
		countDelta = 1

		review = map_models.POIReviewPayload{
			ID:         reviewID,
			POIID:      input.POIID,
			UserID:     callerID,
			Rating:     input.Rating,
			Content:    content,
			Visibility: variables.POIReviewVisibilityPublic,
			CreatedAt:  now,
			UpdatedAt:  now,
		}
	}

	if errVal := review.Validate(); errVal != nil {
		// Error already wrapped by map_models.POIReviewPayload.Validate; propagate it without wrapping again.
		return map_models.CreatePOIReviewOutput{}, errVal
	}

	// 3 & 4. Mise à jour synchrone L1 en 1 seul pipeline (Avis + Index + ZSET textuel + POI sans GEOADD)
	applyPOICounterDelta(&poi, ratingDelta, countDelta, now)
	if errPipe := object_cache_service.SavePOIReviewL1Pipeline(ctx, review, poi, isUpdate, oldHadText); errPipe != nil {
		// Error already wrapped by object_cache_service.SavePOIReviewL1Pipeline; propagate it without wrapping again.
		return map_models.CreatePOIReviewOutput{}, errPipe
	}

	// 5. Persistance asynchrone Write-Behind de l'avis + LCEN en un seul pipeline
	lcenAction := compliance_models.LCENActionCreate
	if isUpdate {
		lcenAction = compliance_models.LCENActionUpdate
	}
	enqueueItems := make([]redis.EnqueueItem, 0, 2)
	enqueueItems = append(enqueueItems, redis.EnqueueItem{
		ID:           review.ID,
		PartitionKey: input.POIID,
		Entity:       redis.EntityPOIReview,
		Action:       redis.ActionCreate,
		Data:         review,
		Target:       redis.TargetPostgres,
	})
	lcenItem, lcenLabel, hasLCEN := compliance_service.BuildLCENEnqueueItem(ctx, callerID, 0, lcenAction, compliance_models.LCENEntityPOIReview, review.ID)
	if hasLCEN {
		enqueueItems = append(enqueueItems, lcenItem)
	}
	if errQ := redis.EnqueueDBBatch(ctx, enqueueItems); errQ != nil {
		numan_log.Error(ctx).Err(errQ).Dep(numan_log.DepRedis).Entity("poi_review", review.ID).Int64("poi_id", input.POIID).Action(numan_log.ActionCreate).Msg("poi_review_upsert_enqueue_failed")
		// Error already wrapped by redis.EnqueueDBBatch; propagate it without wrapping again.
		return map_models.CreatePOIReviewOutput{}, errQ
	}
	if hasLCEN {
		compliance_service.RecordLCENMetric(lcenLabel)
	}

	// 6. Enregistrement du delta de compteurs dans l'Interaction Worker (flush batché unique par POI)
	if ratingDelta != 0 || countDelta != 0 {
		worker.RegisterPOIReview(input.POIID, ratingDelta, countDelta)
	}

	numan_log.Info(ctx).
		Entity("poi_review", review.ID).
		Int64("poi_id", input.POIID).
		Bool("is_update", isUpdate).
		Msg("poi_review_saved")

	return map_models.CreatePOIReviewOutput{
		Review:          hydratePOIReviewView(ctx, callerID, review),
		POIRating:       poi.Rating,
		POICommentCount: poi.CommentCount,
		IsUpdate:        isUpdate,
	}, nil
}

// GetPOIReviewsService récupère les avis textuels paginés d'un POI (L1 ZSET -> L3 PostgreSQL).
// RÈGLE CRITIQUE : Seuls les avis contenant du texte (Content != "") sont retournés ;
// les notes pures sans texte sont strictement ignorées à l'affichage.
func GetPOIReviewsService(
	ctx context.Context,
	callerID int64,
	input map_models.GetPOIReviewsInput,
) (map_models.GetPOIReviewsOutput, error) {
	if err := input.Validate(); err != nil {
		// Error already wrapped by map_models.GetPOIReviewsInput.Validate; propagate it without wrapping again.
		return map_models.GetPOIReviewsOutput{}, err
	}

	limit := input.Limit
	if limit == 0 {
		limit = variables.DefaultPOIReviewLimit
	} else if limit > variables.MaxPOIReviewLimit {
		limit = variables.MaxPOIReviewLimit
	}

	// 1. Préchargement atomique L1 : POI parent + ZSET IDs + payloads avis en 1 RTT
	if input.Offset < variables.MaxZsetPOIReview {
		poi, poiFound, zsetIDs, prefetchedReviews, presentFlags, missingIDs, errPrefetch := object_cache_service.PrefetchPOIAndReviewsL1(ctx, input.POIID, input.Offset, limit)
		if errPrefetch != nil {
			return map_models.GetPOIReviewsOutput{}, errPrefetch
		}
		if poiFound && poi.Visibility < variables.POIVisibilityPublic {
			if errDel := object_cache_service.DeletePOIsFromObjectCache(ctx, []int64{input.POIID}); errDel != nil {
				numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).Entity("poi", input.POIID).Action(numan_log.ActionEvict).Msg("poi_soft_deleted_l1_evict_failed")
			}
			return map_models.GetPOIReviewsOutput{}, numan_error.NewNotFound(
				numan_error.CodeNotFound,
				fmt.Sprintf("Le point d'intérêt %d est introuvable.", input.POIID),
				nil,
			)
		}

		// 2. Fast Path L1 (ZSET des avis textuels non vide)
		if len(zsetIDs) > 0 {
			if !poiFound {
				if _, errPOI := getPOIFromL3AndRehydrate(ctx, input.POIID); errPOI != nil {
					return map_models.GetPOIReviewsOutput{}, errPOI
				}
			}

			if len(missingIDs) > 0 && infradb.PostgresDB != nil {
				l3Missing, errL3 := postgres.FuncGetPOIReviewsByIDs(ctx, missingIDs)
				if errL3 != nil {
					numan_log.Warn(ctx).Err(errL3).Dep(numan_log.DepPostgres).Int64("poi_id", input.POIID).Msg("poi_reviews_l3_missing_fetch_failed")
				} else if len(l3Missing) > 0 {
					if errRehydrate := object_cache_service.SetPOIReviewsBatchInObjectCache(ctx, l3Missing); errRehydrate != nil {
						numan_log.Warn(ctx).Err(errRehydrate).Dep(numan_log.DepRedis).Int64("poi_id", input.POIID).Action(numan_log.ActionHydrate).Msg("poi_reviews_l1_missing_rehydrate_failed")
					}
					missingMap := make(map[int64]map_models.POIReviewPayload, len(l3Missing))
					for i := range l3Missing {
						missingMap[l3Missing[i].ID] = l3Missing[i]
					}
					for i, id := range zsetIDs {
						if !presentFlags[i] {
							if r, ok := missingMap[id]; ok {
								prefetchedReviews[i] = r
								presentFlags[i] = true
							}
						}
					}
				}
			}

			reviews := make([]map_models.POIReviewPayload, 0, len(zsetIDs))
			for i := range zsetIDs {
				if presentFlags[i] && prefetchedReviews[i].Visibility >= variables.POIReviewVisibilityPublic && strings.TrimSpace(prefetchedReviews[i].Content) != "" {
					reviews = append(reviews, prefetchedReviews[i])
				}
			}
			return map_models.GetPOIReviewsOutput{Reviews: hydratePOIReviewViewsBatch(ctx, callerID, reviews)}, nil
		}

		// 3. Fallback PostgreSQL L3 (ZSET vide) : si le POI est aussi absent de L1,
		// exécuter en parallèle FuncGetPOIsByIDs et FuncGetPOIReviewsPaginated puis réhydrater en 1 seul RTT L1.
		if infradb.PostgresDB == nil {
			if !poiFound {
				return map_models.GetPOIReviewsOutput{}, numan_error.NewNotFound(
					numan_error.CodeNotFound,
					fmt.Sprintf("Le point d'intérêt %d est introuvable.", input.POIID),
					nil,
				)
			}
			return map_models.GetPOIReviewsOutput{Reviews: make([]map_models.POIReviewView, 0)}, nil
		}

		var (
			l3Reviews  []map_models.POIReviewPayload
			errRevL3   error
			poiToCache *map_models.POIPayload
		)
		if !poiFound {
			var (
				l3POIs   []map_models.POIPayload
				errPOIL3 error
				wg       sync.WaitGroup
			)
			wg.Add(1)
			go func() {
				defer wg.Done()
				l3POIs, errPOIL3 = postgres.FuncGetPOIsByIDs(ctx, []int64{input.POIID})
			}()
			l3Reviews, errRevL3 = postgres.FuncGetPOIReviewsPaginated(ctx, input.POIID, limit, input.Offset)
			wg.Wait()

			if errPOIL3 != nil {
				return map_models.GetPOIReviewsOutput{}, errPOIL3
			}
			if len(l3POIs) == 0 || l3POIs[0].Visibility < variables.POIVisibilityPublic {
				return map_models.GetPOIReviewsOutput{}, numan_error.NewNotFound(
					numan_error.CodeNotFound,
					fmt.Sprintf("Le point d'intérêt %d est introuvable.", input.POIID),
					nil,
				)
			}
			poi = l3POIs[0]
			poiToCache = &poi
		} else {
			l3Reviews, errRevL3 = postgres.FuncGetPOIReviewsPaginated(ctx, input.POIID, limit, input.Offset)
		}
		if errRevL3 != nil {
			// Error already wrapped by postgres.FuncGetPOIReviewsPaginated; propagate it without wrapping again.
			return map_models.GetPOIReviewsOutput{}, errRevL3
		}

		liveReviews := make([]map_models.POIReviewPayload, 0, len(l3Reviews))
		reviews := make([]map_models.POIReviewPayload, 0, len(l3Reviews))
		for i := range l3Reviews {
			if l3Reviews[i].Visibility < variables.POIReviewVisibilityPublic {
				continue
			}
			liveReviews = append(liveReviews, l3Reviews[i])
			if strings.TrimSpace(l3Reviews[i].Content) != "" {
				reviews = append(reviews, l3Reviews[i])
			}
		}
		if poiToCache != nil || len(liveReviews) > 0 {
			if errRehydrate := object_cache_service.RehydratePOIAndReviewsL1(ctx, input.POIID, poiToCache, liveReviews, reviews); errRehydrate != nil {
				numan_log.Warn(ctx).Err(errRehydrate).Dep(numan_log.DepRedis).Int64("poi_id", input.POIID).Action(numan_log.ActionHydrate).Msg("poi_reviews_object_cache_l1_rehydrate_failed")
			}
		}

		return map_models.GetPOIReviewsOutput{Reviews: hydratePOIReviewViewsBatch(ctx, callerID, reviews)}, nil
	}

	// 4. Offset au-delà du plafond ZSET L1 : contrôle POI + lecture paginée directe L3
	if _, errPOI := getPOIWithFallback(ctx, input.POIID); errPOI != nil {
		return map_models.GetPOIReviewsOutput{}, errPOI
	}

	var reviews []map_models.POIReviewPayload
	if infradb.PostgresDB != nil {
		l3Reviews, errL3 := postgres.FuncGetPOIReviewsPaginated(ctx, input.POIID, limit, input.Offset)
		if errL3 != nil {
			// Error already wrapped by postgres.FuncGetPOIReviewsPaginated; propagate it without wrapping again.
			return map_models.GetPOIReviewsOutput{}, errL3
		}
		if len(l3Reviews) > 0 {
			liveReviews := make([]map_models.POIReviewPayload, 0, len(l3Reviews))
			reviews = make([]map_models.POIReviewPayload, 0, len(l3Reviews))
			for i := range l3Reviews {
				if l3Reviews[i].Visibility < variables.POIReviewVisibilityPublic {
					continue
				}
				liveReviews = append(liveReviews, l3Reviews[i])
				if strings.TrimSpace(l3Reviews[i].Content) != "" {
					reviews = append(reviews, l3Reviews[i])
				}
			}
			if len(liveReviews) > 0 {
				if errRehydrate := object_cache_service.SetPOIReviewsBatchInObjectCache(ctx, liveReviews); errRehydrate != nil {
					numan_log.Warn(ctx).Err(errRehydrate).Dep(numan_log.DepRedis).Int64("poi_id", input.POIID).Action(numan_log.ActionHydrate).Msg("poi_reviews_object_cache_l1_rehydrate_failed")
				}
			}
		}
	}

	return map_models.GetPOIReviewsOutput{Reviews: hydratePOIReviewViewsBatch(ctx, callerID, reviews)}, nil
}

// DeletePOIReviewService supprime l'avis/note de l'utilisateur appelant sur un POI,
// purge L1 instantanément, recalcule la note moyenne et le compteur en RAM,
// et programme la suppression asynchrone + décrémentation batchée vers PostgreSQL L3.
func DeletePOIReviewService(
	ctx context.Context,
	callerID int64,
	input map_models.DeletePOIReviewInput,
) (map_models.DeletePOIReviewOutput, error) {
	if callerID <= 0 {
		return map_models.DeletePOIReviewOutput{}, numan_error.NewUnauthorized(
			numan_error.CodeUnauthorized,
			"Authentification requise pour supprimer un avis.",
			nil,
		)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by map_models.DeletePOIReviewInput.Validate; propagate it without wrapping again.
		return map_models.DeletePOIReviewOutput{}, err
	}

	poi, poiFound, prefetchedReviewID, idxFound, errPrefetch := object_cache_service.PrefetchPOIAndUserReviewID(ctx, input.POIID, callerID)
	if errPrefetch != nil {
		return map_models.DeletePOIReviewOutput{}, errPrefetch
	}
	if poiFound {
		if poi.Visibility < variables.POIVisibilityPublic {
			if errDel := object_cache_service.DeletePOIsFromObjectCache(ctx, []int64{input.POIID}); errDel != nil {
				numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).Entity("poi", input.POIID).Action(numan_log.ActionEvict).Msg("poi_soft_deleted_l1_evict_failed")
			}
			return map_models.DeletePOIReviewOutput{}, numan_error.NewNotFound(
				numan_error.CodeNotFound,
				fmt.Sprintf("Le point d'intérêt %d est introuvable.", input.POIID),
				nil,
			)
		}
	} else {
		var errPOI error
		poi, errPOI = getPOIFromL3AndRehydrate(ctx, input.POIID)
		if errPOI != nil {
			return map_models.DeletePOIReviewOutput{}, errPOI
		}
	}

	existing, exists, errFind := resolveUserPOIReviewWithPrefetch(ctx, input.POIID, callerID, prefetchedReviewID, idxFound)
	if errFind != nil {
		// Error already wrapped by resolveUserPOIReviewWithPrefetch; propagate it without wrapping again.
		return map_models.DeletePOIReviewOutput{}, errFind
	}
	if !exists {
		return map_models.DeletePOIReviewOutput{}, numan_error.NewNotFound(
			numan_error.CodeNotFound,
			"Aucun avis trouvé pour cet utilisateur sur ce point d'intérêt.",
			nil,
		)
	}

	ratingDelta := -int64(existing.Rating)
	countDelta := -1
	now := domain.NowMillis()
	existing.Visibility = variables.POIReviewVisibilitySoftDeleted
	existing.UpdatedAt = now

	// 1 & 2. Purge synchrone L1 + recalcul POI en 1 seul pipeline Redis (1 RTT)
	applyPOICounterDelta(&poi, ratingDelta, countDelta, now)
	if errPipe := object_cache_service.DeletePOIReviewL1Pipeline(ctx, poi, callerID, existing.ID); errPipe != nil {
		// Error already wrapped by object_cache_service.DeletePOIReviewL1Pipeline; propagate it without wrapping again.
		return map_models.DeletePOIReviewOutput{}, errPipe
	}

	// 3. Persistance Write-Behind (Soft Delete + LCEN en un seul pipeline + batching du compteur)
	delPayload := poiReviewSoftDeletePayload{
		POIID:      input.POIID,
		UserID:     callerID,
		Visibility: variables.POIReviewVisibilitySoftDeleted,
		UpdatedAt:  now,
	}
	enqueueItems := make([]redis.EnqueueItem, 0, 2)
	enqueueItems = append(enqueueItems, redis.EnqueueItem{
		ID:           existing.ID,
		PartitionKey: input.POIID,
		Entity:       redis.EntityPOIReview,
		Action:       redis.ActionDelete,
		Data:         delPayload,
		Target:       redis.TargetPostgres,
	})
	lcenItem, lcenLabel, hasLCEN := compliance_service.BuildLCENEnqueueItem(ctx, callerID, 0, compliance_models.LCENActionDelete, compliance_models.LCENEntityPOIReview, existing.ID)
	if hasLCEN {
		enqueueItems = append(enqueueItems, lcenItem)
	}
	if errQ := redis.EnqueueDBBatch(ctx, enqueueItems); errQ != nil {
		numan_log.Error(ctx).Err(errQ).Dep(numan_log.DepRedis).Entity("poi_review", existing.ID).Int64("poi_id", input.POIID).Action(numan_log.ActionSoftDelete).Msg("poi_review_delete_enqueue_failed")
		// Error already wrapped by redis.EnqueueDBBatch; propagate it without wrapping again.
		return map_models.DeletePOIReviewOutput{}, errQ
	}
	if hasLCEN {
		compliance_service.RecordLCENMetric(lcenLabel)
	}

	worker.RegisterPOIReview(input.POIID, ratingDelta, countDelta)

	numan_log.Info(ctx).
		Entity("poi_review", existing.ID).
		Int64("poi_id", input.POIID).
		Action(numan_log.ActionSoftDelete).
		Msg("poi_review_soft_deleted")

	return map_models.DeletePOIReviewOutput{
		POIID:           input.POIID,
		Deleted:         true,
		POIRating:       poi.Rating,
		POICommentCount: poi.CommentCount,
	}, nil
}

// ############################################################################
// # HELPERS INTERNES
// ############################################################################

func isNotFoundError(err error) bool {
	appErr, ok := numan_error.AsAppError(err)
	return ok && appErr.HTTPStatus == http.StatusNotFound
}

func getPOIWithFallback(ctx context.Context, poiID int64) (map_models.POIPayload, error) {
	poi, errL1 := object_cache_service.GetPOIFromObjectCache(ctx, poiID)
	if errL1 == nil {
		if poi.Visibility < variables.POIVisibilityPublic {
			if errDel := object_cache_service.DeletePOIsFromObjectCache(ctx, []int64{poiID}); errDel != nil {
				numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).Entity("poi", poiID).Action(numan_log.ActionEvict).Msg("poi_soft_deleted_l1_evict_failed")
			}
			return map_models.POIPayload{}, numan_error.NewNotFound(
				numan_error.CodeNotFound,
				fmt.Sprintf("Le point d'intérêt %d est introuvable.", poiID),
				nil,
			)
		}
		return poi, nil
	}

	if infradb.PostgresDB == nil {
		if isNotFoundError(errL1) {
			return map_models.POIPayload{}, numan_error.NewNotFound(
				numan_error.CodeNotFound,
				fmt.Sprintf("Le point d'intérêt %d est introuvable.", poiID),
				nil,
			)
		}
		// Error already wrapped by object_cache_service.GetPOIFromObjectCache; propagate it without wrapping again.
		return map_models.POIPayload{}, errL1
	}

	return getPOIFromL3AndRehydrate(ctx, poiID)
}

func getPOIFromL3AndRehydrate(ctx context.Context, poiID int64) (map_models.POIPayload, error) {
	if infradb.PostgresDB == nil {
		return map_models.POIPayload{}, numan_error.NewNotFound(
			numan_error.CodeNotFound,
			fmt.Sprintf("Le point d'intérêt %d est introuvable.", poiID),
			nil,
		)
	}

	l3POIs, errL3 := postgres.FuncGetPOIsByIDs(ctx, []int64{poiID})
	if errL3 != nil {
		// Error already wrapped by postgres.FuncGetPOIsByIDs; propagate it without wrapping again.
		return map_models.POIPayload{}, errL3
	}
	if len(l3POIs) == 0 || l3POIs[0].Visibility < variables.POIVisibilityPublic {
		return map_models.POIPayload{}, numan_error.NewNotFound(
			numan_error.CodeNotFound,
			fmt.Sprintf("Le point d'intérêt %d est introuvable.", poiID),
			nil,
		)
	}

	poi := l3POIs[0]
	if errSet := object_cache_service.RehydratePOIAndReviewsL1(ctx, poiID, &poi, nil, nil); errSet != nil {
		numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).Entity("poi", poiID).Action(numan_log.ActionHydrate).Msg("poi_l1_rehydrate_from_l3_failed")
	}
	return poi, nil
}

func resolveUserPOIReviewWithPrefetch(ctx context.Context, poiID, userID, prefetchedReviewID int64, idxFound bool) (map_models.POIReviewPayload, bool, error) {
	if idxFound && prefetchedReviewID > 0 {
		review, errObj := object_cache_service.GetPOIReviewFromObjectCache(ctx, prefetchedReviewID)
		if errObj == nil {
			if review.Visibility < variables.POIReviewVisibilityPublic {
				if errDel := object_cache_service.DeletePOIReviewFromObjectCache(ctx, review.ID); errDel != nil {
					numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).Entity("poi_review", review.ID).Int64("poi_id", poiID).Action(numan_log.ActionEvict).Msg("poi_review_soft_deleted_l1_evict_failed")
				}
				if errDelIdx := object_cache_service.DeleteUserPOIReviewID(ctx, poiID, userID); errDelIdx != nil {
					numan_log.Warn(ctx).Err(errDelIdx).Dep(numan_log.DepRedis).Int64("poi_id", poiID).Action(numan_log.ActionEvict).Msg("poi_review_user_index_evict_failed")
				}
			} else {
				return review, true, nil
			}
		} else if !isNotFoundError(errObj) {
			return map_models.POIReviewPayload{}, false, errObj
		}
	}

	if infradb.PostgresDB == nil {
		return map_models.POIReviewPayload{}, false, nil
	}

	existing, found, errL3 := postgres.FuncGetPOIReviewByUser(ctx, poiID, userID)
	if errL3 != nil {
		return map_models.POIReviewPayload{}, false, errL3
	}
	if !found || existing.Visibility < variables.POIReviewVisibilityPublic {
		return map_models.POIReviewPayload{}, false, nil
	}

	if errSet := object_cache_service.SetPOIReviewInObjectCache(ctx, existing); errSet != nil {
		numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).Entity("poi_review", existing.ID).Int64("poi_id", poiID).Action(numan_log.ActionHydrate).Msg("poi_review_l1_rehydrate_from_l3_failed")
	}
	if errSetIdx := object_cache_service.SetUserPOIReviewID(ctx, poiID, userID, existing.ID); errSetIdx != nil {
		numan_log.Warn(ctx).Err(errSetIdx).Dep(numan_log.DepRedis).Int64("poi_id", poiID).Action(numan_log.ActionHydrate).Msg("poi_review_user_index_rehydrate_failed")
	}
	return existing, true, nil
}

// applyPOICounterDelta recalcule la moyenne pondérée et le nombre total d'avis en RAM de façon déterministe.
func applyPOICounterDelta(poi *map_models.POIPayload, ratingDelta int64, countDelta int, updatedAt int64) {
	newCount := poi.CommentCount + countDelta
	if newCount <= 0 {
		poi.CommentCount = 0
		poi.Rating = 0.0
		poi.UpdatedAt = updatedAt
		return
	}

	totalSum := (poi.Rating * float64(poi.CommentCount)) + float64(ratingDelta)
	newAvg := totalSum / float64(newCount)
	if newAvg < 0.0 {
		newAvg = 0.0
	} else if newAvg > 5.0 {
		newAvg = 5.0
	}

	poi.CommentCount = newCount
	poi.Rating = newAvg
	poi.UpdatedAt = updatedAt
}

type poiReviewSoftDeletePayload struct {
	POIID      int64 `json:"poi_id"`
	UserID     int64 `json:"user_id"`
	Visibility int   `json:"visibility"`
	UpdatedAt  int64 `json:"updated_at"`
}

func hydratePOIReviewView(ctx context.Context, callerID int64, r map_models.POIReviewPayload) map_models.POIReviewView {
	var authorUsername string
	var avatarView media_models.MediaView

	if authorLite, errLite := cache_service.GetUserLite(ctx, r.UserID); errLite == nil {
		authorUsername = authorLite.Username
		if authorLite.ProfilePictureID > 0 {
			if view, errMedia := media_service.GenerateMediaViewCascade(ctx, authorLite.ProfilePictureID, authorLite.ID, 0, callerID); errMedia == nil {
				avatarView = view
			}
		}
	}

	return r.ToView(authorUsername, avatarView)
}

func hydratePOIReviewViewsBatch(ctx context.Context, callerID int64, reviews []map_models.POIReviewPayload) []map_models.POIReviewView {
	if len(reviews) == 0 {
		return make([]map_models.POIReviewView, 0)
	}
	if len(reviews) == 1 {
		return []map_models.POIReviewView{hydratePOIReviewView(ctx, callerID, reviews[0])}
	}

	uniqueUserIDs := make([]int64, 0, len(reviews))
	userSeen := make(map[int64]struct{}, len(reviews))
	for i := range reviews {
		uid := reviews[i].UserID
		if uid > 0 {
			if _, ok := userSeen[uid]; !ok {
				userSeen[uid] = struct{}{}
				uniqueUserIDs = append(uniqueUserIDs, uid)
			}
		}
	}

	usersMap, errUsers := cache_service.GetUsersLiteBatch(ctx, uniqueUserIDs)
	if errUsers != nil {
		usersMap = nil
	}

	var avatarIDs []int64
	if len(usersMap) > 0 {
		avatarIDs = make([]int64, 0, len(usersMap))
		var avatarSeen map[int64]struct{}
		for _, u := range usersMap {
			if u.ProfilePictureID > 0 {
				if avatarSeen == nil {
					avatarSeen = make(map[int64]struct{}, len(usersMap))
				}
				if _, dup := avatarSeen[u.ProfilePictureID]; !dup {
					avatarSeen[u.ProfilePictureID] = struct{}{}
					avatarIDs = append(avatarIDs, u.ProfilePictureID)
				}
			}
		}
	}

	var mediaMap map[int64]media_models.MediaView
	if len(avatarIDs) > 0 {
		mediaViews := media_service.FormatMediaViewsCascade(ctx, avatarIDs, 0, 0, callerID)
		if len(mediaViews) > 0 {
			mediaMap = make(map[int64]media_models.MediaView, len(mediaViews))
			for _, mv := range mediaViews {
				mediaMap[mv.MediaID] = mv
			}
		}
	}

	views := make([]map_models.POIReviewView, 0, len(reviews))
	for i := range reviews {
		var authorUsername string
		var avatarView media_models.MediaView
		if u, ok := usersMap[reviews[i].UserID]; ok {
			authorUsername = u.Username
			if u.ProfilePictureID > 0 && len(mediaMap) > 0 {
				if mv, okM := mediaMap[u.ProfilePictureID]; okM {
					avatarView = mv
				}
			}
		}
		views = append(views, reviews[i].ToView(authorUsername, avatarView))
	}
	return views
}
