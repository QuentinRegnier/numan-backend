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
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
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

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS DU DÉCIDEUR ──────────────────────────────

	callerMemberPayload, errSecurity := security_service.LeftMember(ctx, input.ConversationID, callerID)
	if errSecurity != nil {
		// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
		return member_models.RefuseCommunityRequestOutput{}, errSecurity
	}

	if callerMemberPayload.Role < variables.MemberRoleAdmin {
		return member_models.RefuseCommunityRequestOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Vous devez être administrateur pour rejeter une candidature.", nil)
	}

	// ── ÉTAPE 2 : RÉCUPÉRATION DE LA CANDIDATURE (CASCADE L1 -> L2 -> L3) ───

	var targetMemberPayload member_models.MemberPayload

	targetMemberPayload, errCache := object_cache_service.GetMemberFromObjectCache(ctx, input.ConversationID, input.TargetUserID)
	if errCache != nil || targetMemberPayload.ID == 0 {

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
				bgCtx := context.Background()
				if errSync := redis.EnqueueDB(bgCtx, m.ID, m.ConversationID, redis.EntityMembers, redis.ActionUpdate, m, redis.TargetMongo); errSync != nil {
					numan_log.Warn(bgCtx).Err(errSync).Int64("conversation_id", m.ConversationID).Int64("user_id", m.UserID).Action(numan_log.ActionSync).Msg("Échec de la promotion L3->L2 du candidat refusé")
				}
			}(targetMemberPayload)
		}

		// AUTO-GUÉRISON L3/L2 -> L1
		if errSetObj := object_cache_service.SetMemberInObjectCache(ctx, targetMemberPayload); errSetObj != nil {
			numan_log.Warn(ctx).Err(errSetObj).Int64("conversation_id", input.ConversationID).Int64("user_id", targetMemberPayload.UserID).Action(numan_log.ActionHydrate).Msg("Échec de la promotion L1 du candidat refusé")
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
		numan_log.Warn(ctx).Err(errSetObj).Int64("conversation_id", input.ConversationID).Int64("user_id", targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("Échec de mise à jour L1 Object Cache du candidat refusé")
	}

	// Retrait de la communauté de l'inbox de l'utilisateur pour ne pas polluer sa liste
	if errRemSpeed := cache_service.RemoveMemberFromSpeedCache(ctx, input.ConversationID, input.TargetUserID); errRemSpeed != nil {
		numan_log.Warn(ctx).Err(errRemSpeed).Int64("conversation_id", input.ConversationID).Int64("user_id", input.TargetUserID).Action(numan_log.ActionEvict).Msg("Échec du retrait L1 Speed Cache du candidat refusé")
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
	if errSpeed := cache_service.UpdateMemberSpeedCache(ctx, liteMemberRequest); errSpeed != nil {
		numan_log.Warn(ctx).Err(errSpeed).Int64("conversation_id", input.ConversationID).Int64("user_id", targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("Échec de mise à jour L1 Speed Cache du candidat refusé")
	}

	// ── ÉTAPE 5 : PERSISTANCE ASYNCHRONE (WRITE-BEHIND) ─────────────────────

	errQueue := redis.EnqueueDB(ctx, targetMemberPayload.ID, input.ConversationID, redis.EntityMembers, redis.ActionUpdate, targetMemberPayload, redis.TargetAll)
	if errQueue != nil {
		// Error already wrapped by redis.EnqueueDB; propagate it without wrapping again.
		return member_models.RefuseCommunityRequestOutput{}, errQueue
	}

	// ── ÉTAPE 6 : NOTIFICATION TEMPS RÉEL SILENCIEUSE ───────────────────────

	go func() {
		bgCtx := context.Background()
		// Notification invisible pour le frontend, permet simplement la mise à jour de l'UI (ex: bouton "Demande envoyée" -> "Refusée")
		socketPayload := map[string]interface{}{
			"conversation_id": input.ConversationID,
			"role":            variables.MemberRolePendingApproval,
		}
		if errDist := realtime_service.DistributeToUsers(bgCtx, variables.NotificationCommunityRequestRefused, socketPayload, []int64{input.TargetUserID}); errDist != nil {
			numan_log.Warn(bgCtx).Err(errDist).Int64("conversation_id", input.ConversationID).Int64("user_id", input.TargetUserID).Str("event_type", variables.NotificationCommunityRequestRefused).Msg("Échec de la distribution WebSocket pour le rejet de candidature")
		}
	}()

	// ── ÉTAPE 7 : MARQUAGE D'ACTIVITÉ (DIRTY FLAG) ──────────────────────────

	latestActivityTimestampMs := cache_service.TouchInboxActivity(ctx, callerID)

	return member_models.RefuseCommunityRequestOutput{
		InboxUpdateAt: latestActivityTimestampMs,
	}, nil
}
