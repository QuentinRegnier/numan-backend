package member_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : REFUS D'UNE CANDIDATURE EN COMMUNAUTÉ
// ############################################################################

// RefuseCommunityRequest rejette une candidature en attente et passe le membre au rôle -4 (Rejeté).
func RefuseCommunityRequest(ctx context.Context, callerID int64, input member_models.RefuseCommunityRequestInput) (member_models.RefuseCommunityRequestOutput, error) {
	if callerID <= 0 {
		return member_models.RefuseCommunityRequestOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return member_models.RefuseCommunityRequestOutput{}, err
	}

	// ── ÉTAPE 1 & 2 : CONTRÔLE D'ACCÈS & CANDIDATURE (BATCH L1) ────────────
	callerMemberPayload, errSecurity, targetMemberPayload, targetFoundInL1 := resolveActiveCallerAndCachedTargetMembers(ctx, input.ConversationID, callerID, input.TargetUserID)
	if errSecurity != nil {
		// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
		return member_models.RefuseCommunityRequestOutput{}, errSecurity
	}

	if callerMemberPayload.Role < variables.MemberRoleAdmin {
		return member_models.RefuseCommunityRequestOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Vous devez être administrateur pour rejeter une candidature.", nil)
	}

	if !targetFoundInL1 {

		var errMongo error
		targetMemberPayload, errMongo = mongo.MongoGetMember(ctx, input.ConversationID, input.TargetUserID)

		if errMongo != nil || targetMemberPayload.ID == 0 {
			var errPg error
			targetMemberPayload, errPg = postgres.FuncGetMember(ctx, input.ConversationID, input.TargetUserID)
			if errPg != nil {
				// Error already wrapped by postgres.FuncGetMember; propagate it without wrapping again.
				return member_models.RefuseCommunityRequestOutput{}, errPg
			}
			if targetMemberPayload.ID == 0 {
				return member_models.RefuseCommunityRequestOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Candidature introuvable.", nil)
			}

			// AUTO-GUÉRISON L3 -> L2
			go func(m member_models.MemberPayload) {
				bgCtx := numan_log.DetachContext(ctx)
				if errSync := redis.EnqueueDB(bgCtx, m.ID, m.ConversationID, redis.EntityMembers, redis.ActionUpdate, m, redis.TargetMongo); errSync != nil {
					numan_log.Warn(bgCtx).Err(errSync).Dep(numan_log.DepRedis).ConversationID(m.ConversationID).TargetUserID(m.UserID).Action(numan_log.ActionSync).Msg("refuse_request_member_mongo_rehydrate_enqueue_failed")
				}
			}(targetMemberPayload)
		}

		// AUTO-GUÉRISON L3/L2 -> L1
		if errSetObj := object_cache_service.SetMemberInObjectCache(ctx, targetMemberPayload); errSetObj != nil {
			numan_log.Warn(ctx).Err(errSetObj).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Action(numan_log.ActionHydrate).Msg("refuse_request_member_cache_rehydrate_failed")
		}
	}

	if targetMemberPayload.Role != variables.MemberRolePending {
		return member_models.RefuseCommunityRequestOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Cet utilisateur n'est pas en attente d'approbation.", nil)
	}

	// ── ÉTAPE 3 : APPLICATION DU REJET ──────────────────────────────────────

	targetMemberPayload.Role = variables.MemberRolePendingApproval // Devient -4 (Rejeté)
	targetMemberPayload.UpdatedAt = domain.NowMillis()

	if err := targetMemberPayload.Validate(); err != nil {
		// Error already wrapped by targetMemberPayload.Validate; propagate it without wrapping again.
		return member_models.RefuseCommunityRequestOutput{}, err
	}

	// ── ÉTAPE 4 : MISE À JOUR SYNCHRONE DES CACHES RAM L1 ───────────────────

	if errSetObj := object_cache_service.SetMemberInObjectCache(ctx, targetMemberPayload); errSetObj != nil {
		numan_log.Warn(ctx).Err(errSetObj).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("member_refuse_object_cache_update_failed")
	}

	// Retrait de la communauté de l'inbox de l'utilisateur pour ne pas polluer sa liste
	if errRemSpeed := cache_service.RemoveMemberFromSpeedCache(ctx, input.ConversationID, input.TargetUserID); errRemSpeed != nil {
		numan_log.Warn(ctx).Err(errRemSpeed).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(input.TargetUserID).Action(numan_log.ActionEvict).Msg("member_refuse_speed_cache_evict_failed")
	}

	// Mais on maintient son empreinte Lite dans le SpeedCache avec son nouveau rôle pour les vérifications rapides
	liteMemberRequest := lite_models.MemberLiteRequest{
		ConversationID:    targetMemberPayload.ConversationID,
		UserID:            targetMemberPayload.UserID,
		Role:              targetMemberPayload.Role,
		Settings:          service.ToMemberSettingsLite(targetMemberPayload.Settings),
		UnreadCount:       targetMemberPayload.UnreadCount,
		FrozenMessageID:   targetMemberPayload.FrozenMessageID,
		LastReadMessageID: targetMemberPayload.LastReadMessageID,
		JoinedAt:          targetMemberPayload.JoinedAt,
	}
	if _, errSpeed := cache_service.UpdateMemberSpeedCacheWithTimestampForType(ctx, liteMemberRequest, variables.ConversationTypeGroup, false); errSpeed != nil {
		numan_log.Warn(ctx).Err(errSpeed).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("member_refuse_speed_cache_update_failed")
	}

	// ── ÉTAPE 5 : PERSISTANCE ASYNCHRONE (WRITE-BEHIND) ─────────────────────

	errQueue := redis.EnqueueDB(ctx, targetMemberPayload.ID, input.ConversationID, redis.EntityMembers, redis.ActionUpdate, targetMemberPayload, redis.TargetAll)
	if errQueue != nil {
		// Error already wrapped by redis.EnqueueDB; propagate it without wrapping again.
		return member_models.RefuseCommunityRequestOutput{}, errQueue
	}

	// ── ÉTAPE 6 : NOTIFICATION TEMPS RÉEL SILENCIEUSE ───────────────────────

	go func() {
		bgCtx := numan_log.DetachContext(ctx)
		// Notification invisible pour le frontend, permet simplement la mise à jour de l'UI (ex: bouton "Demande envoyée" -> "Refusée")
		// et la synchronisation des autres appareils de l'administrateur.
		socketPayload := struct {
			ConversationID int64 `json:"conversation_id"`
			TargetUserID   int64 `json:"target_user_id"`
			Role           int   `json:"role"`
		}{
			ConversationID: input.ConversationID,
			TargetUserID:   input.TargetUserID,
			Role:           variables.MemberRolePendingApproval,
		}
		targets := []int64{input.TargetUserID}
		if callerID > 0 && callerID != input.TargetUserID {
			targets = append(targets, callerID)
		}
		if errDist := realtime_service.DistributeToUsers(bgCtx, variables.NotificationCommunityRequestRefused, socketPayload, targets); errDist != nil {
			numan_log.Warn(bgCtx).Err(errDist).Dep(numan_log.DepWebSocket).ConversationID(input.ConversationID).TargetUserID(input.TargetUserID).Str("event_type", variables.NotificationCommunityRequestRefused).Msg("member_refuse_ws_distribute_failed")
		}
	}()

	// ── ÉTAPE 7 : MARQUAGE D'ACTIVITÉ (DIRTY FLAG) ──────────────────────────

	latestActivityTimestampMs := cache_service.TouchInboxActivity(ctx, callerID)

	return member_models.RefuseCommunityRequestOutput{
		InboxUpdateAt: latestActivityTimestampMs,
	}, nil
}
