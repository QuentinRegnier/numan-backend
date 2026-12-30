package like_service

import (
	"context"
	"sync"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/like_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/moderation_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/notification_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : AIMER OU DÉSAIMER UN POST (TOGGLE)
// ############################################################################

// TogglePostLike exécute une mutation de like/unlike avec idempotence, journal FIFO atomique Redis Core,
// Write-Behind L2/L3 (sans jamais avaler les erreurs) et diffusion live WSEnvelope (NL-7).
func TogglePostLike(ctx context.Context, callerID int64, input like_models.LikePostInput) error {
	_, err := TogglePostLikeWithResult(ctx, callerID, input)
	return err
}

// TogglePostLikeWithResult retourne la révision NL-7 attribuée (`interactions_rev`) après validation.
func TogglePostLikeWithResult(ctx context.Context, callerID int64, input like_models.LikePostInput) (sync_models.InteractionMutationResponse, error) {

	// ── ÉTAPE 0 : VALIDATION DU PAYLOAD D'ENTRÉE ────────────────────────────
	if err := input.Validate(); err != nil {
		return sync_models.InteractionMutationResponse{}, err
	}
	if callerID <= 0 {
		return sync_models.InteractionMutationResponse{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de l'utilisateur doit être strictement positif.", nil)
	}

	opCode := variables.InteractionOpLikeAdd
	if input.Action == "unlike" {
		opCode = variables.InteractionOpLikeRemove
	}

	// ── ÉTAPE 1 : JOURNAL FIFO ATOMIQUE & IDEMPOTENCE CLIENT_MUTATION_ID (NL-7) ──
	mutResp, errJournal := cache_service.RecordInteractionEventAndBroadcast(ctx, callerID, opCode, input.PostID, input.ClientMutationID)
	if errJournal != nil {
		return sync_models.InteractionMutationResponse{}, errJournal
	}
	if mutResp.Replayed {
		return mutResp, nil
	}

	// ── ÉTAPE 2 : IDEMPOTENCE DE COMPTEUR EN RAM (O(1)) ─────────────────────

	if input.Action == "like" {
		if !cache_service.TryAddLikeIdempotency(ctx, variables.LikeTargetTypePost, input.PostID, callerID) {
			return mutResp, nil
		}
	} else {
		if !cache_service.TryRemoveLikeIdempotency(ctx, variables.LikeTargetTypePost, input.PostID, callerID) {
			return mutResp, nil
		}
	}

	// ── ÉTAPE 3 : PRÉPARATION WRITE-BEHIND + MISE À JOUR L1 PARALLÈLE ───

	deltaValue := 1
	redisActionType := redis.ActionCreate

	if input.Action == "unlike" {
		deltaValue = -1
		redisActionType = redis.ActionDelete
	}

	likeRecordPayload := like_models.LikePayload{
		ID:          pkg.SafeGenerateID(),
		TargetType:  variables.LikeTargetTypePost,
		TargetID:    input.PostID,
		UserID:      callerID,
		ViaRepostID: input.ViaRepostID,
		CreatedAt:   domain.NowTime().Format(time.RFC3339),
	}

	if err := likeRecordPayload.Validate(); err != nil {
		return sync_models.InteractionMutationResponse{}, err
	}

	// Lecture opportuniste en L1 et enfilement persistance Write-Behind en parallèle (1 RTT mur au lieu de 2)
	var (
		postPayload post_models.PostPayload
		errCache    error
		errQueue    error
		wgReadQueue sync.WaitGroup
	)
	wgReadQueue.Add(2)
	go func() {
		defer wgReadQueue.Done()
		postPayload, errCache = object_cache_service.GetPostFromObjectCache(ctx, input.PostID)
	}()
	go func() {
		defer wgReadQueue.Done()
		errQueue = redis.EnqueueDB(ctx, likeRecordPayload.ID, 0, redis.EntityLike, redisActionType, likeRecordPayload, redis.TargetAll)
	}()
	wgReadQueue.Wait()

	var (
		postAuthorID int64
		callerLite   lite_models.UserLiteRequest
		errLite      error
		hasCaller    bool
	)
	if errCache == nil {
		postAuthorID = postPayload.UserID
		postPayload.LikeCount += deltaValue
		if postPayload.LikeCount < 0 {
			postPayload.LikeCount = 0
		}

		// Écriture L1 + réévaluation MOST Cache (+ lecture grade appelant si post tiers) en parallèle (clés Redis indépendantes)
		if input.Action == "like" {
			var wgPost sync.WaitGroup
			wgPost.Add(2)
			go func() {
				defer wgPost.Done()
				if errSet := object_cache_service.SetPostInObjectCache(ctx, postPayload); errSet != nil {
					numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).PostID(input.PostID).Msg("post_like_counter_cache_update_failed")
				}
			}()
			go func() {
				defer wgPost.Done()
				cache_service.EvaluatePostAfterLike(ctx, postPayload)
			}()
			if postAuthorID != 0 && postAuthorID != callerID {
				hasCaller = true
				wgPost.Add(1)
				go func() {
					defer wgPost.Done()
					callerLite, errLite = cache_service.GetUserLite(ctx, callerID)
				}()
			}
			wgPost.Wait()
		} else {
			if errSet := object_cache_service.SetPostInObjectCache(ctx, postPayload); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).PostID(input.PostID).Msg("post_like_counter_cache_update_failed")
			}
		}
	}

	if errQueue != nil {
		// NL-7 : ne jamais avaler silencieusement une erreur de mise en file de persistance.
		numan_log.Error(ctx).Err(errQueue).Dep(numan_log.DepRedis).PostID(input.PostID).Msg("post_like_enqueue_failed")
		return sync_models.InteractionMutationResponse{}, errQueue
	}

	// ── ÉTAPE 4 : NOTIFICATION TEMPS RÉEL & BONUS TRUST SCORE ──────────────

	if input.Action == "like" && postAuthorID != 0 && postAuthorID != callerID {
		// Bonus Trust Score si le contenu est aimé par un Modérateur ou Administrateur (§C.13 : +0.04)
		if !hasCaller {
			callerLite, errLite = cache_service.GetUserLite(ctx, callerID)
		}
		if errLite == nil && callerLite.Grade >= variables.UserGradeModerator {
			if errTrust := moderation_service.PublishTrustScoreEvent(
				ctx,
				postAuthorID,
				variables.TrustTriggerLikedByAdmin,
				input.PostID,
				"Publication aimée par un modérateur ou administrateur",
			); errTrust != nil {
				numan_log.Warn(ctx).Err(errTrust).PostID(input.PostID).TargetUserID(postAuthorID).Msg("post_like_trust_score_publish_failed")
			}
		}

		bgCtx := numan_log.DetachContext(ctx)
		go func(authorID int64) {
			errNotif := notification_service.DispatchNotification(bgCtx, authorID, callerID, variables.EventPostLiked, input.PostID)
			if errNotif != nil {
				numan_log.Warn(bgCtx).Err(errNotif).PostID(input.PostID).TargetUserID(authorID).Msg("post_like_notification_dispatch_failed")
			}
		}(postAuthorID)
	}

	return mutResp, nil
}
