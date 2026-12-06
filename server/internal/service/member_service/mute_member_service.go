package member_service

import (
	"context"
	"fmt"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/message_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/moderation_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : RESTRICTION TEMPORELLE (MUTE) D'UN MEMBRE
// ############################################################################

// MuteMember gère l'interdiction de parler pour un membre.
func MuteMember(ctx context.Context, callerID int64, input member_models.MuteMemberInput) error {
	if callerID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return err
	}

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS ET HIERARCHIE ────────────────────────────

	callerMemberPayload, errCaller := security_service.LeftMember(ctx, input.ConversationID, callerID)
	if errCaller != nil {
		// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
		return errCaller
	}
	if callerMemberPayload.Role < variables.MemberRoleAdmin {
		return numan_error.NewForbidden(numan_error.CodeForbidden, "Seuls les administrateurs peuvent appliquer une restriction à un membre.", nil)
	}

	targetMemberPayload, errTarget := security_service.LeftMember(ctx, input.ConversationID, input.TargetUserID)
	if errTarget != nil {
		// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
		return errTarget
	}

	// Un administrateur ne peut pas muter un autre administrateur ou un propriétaire.
	if targetMemberPayload.Role >= callerMemberPayload.Role {
		return numan_error.NewForbidden(numan_error.CodeForbidden, "Vous ne pouvez pas restreindre un membre de rang égal ou supérieur au vôtre.", nil)
	}

	// ── ÉTAPE 2 : LOGIQUE ALGORITHMIQUE ET CASCADE (L1 -> L2 -> L3) ─────────
	// Objectif : Ne pas muter quelqu'un qui n'a déjà pas le droit de parler selon les lois du groupe.

	var conversationPayload conversation_models.ConversationPayload

	conversationPayload, errCache := object_cache_service.GetConversationFromObjectCache(ctx, input.ConversationID)

	if errCache != nil || conversationPayload.ID == 0 {
		var errMongo error
		conversationPayload, errMongo = mongo.MongoGetConversation(ctx, input.ConversationID)

		if errMongo == nil && conversationPayload.ID != 0 {
			// AUTO-GUÉRISON L2 -> L1
			if errSetConv := object_cache_service.SetConversationInObjectCache(ctx, conversationPayload); errSetConv != nil {
				numan_log.Warn(ctx).Err(errSetConv).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Action(numan_log.ActionHydrate).Msg("mute_conversation_cache_rehydrate_from_mongo_failed")
			}
		} else {
			// FALLBACK L3 (PostgreSQL)
			var errPg error
			conversationPayload, errPg = postgres.FuncGetConversation(ctx, input.ConversationID)
			if errPg != nil {
				// Error already wrapped by postgres.FuncGetConversation; propagate it without wrapping again.
				return errPg
			}

			if conversationPayload.ID != 0 {
				// AUTO-GUÉRISON L3 -> L2 & L1
				go func(c conversation_models.ConversationPayload) {
					bgCtx := numan_log.DetachContext(ctx)
					if errSync := redis.EnqueueDB(bgCtx, c.ID, c.ID, redis.EntityConversation, redis.ActionUpdate, c, redis.TargetMongo); errSync != nil {
						numan_log.Warn(bgCtx).Err(errSync).Dep(numan_log.DepRedis).ConversationID(c.ID).Action(numan_log.ActionSync).Msg("mute_conversation_mongo_rehydrate_enqueue_failed")
					}
				}(conversationPayload)

				if errSetConv := object_cache_service.SetConversationInObjectCache(ctx, conversationPayload); errSetConv != nil {
					numan_log.Warn(ctx).Err(errSetConv).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Action(numan_log.ActionHydrate).Msg("mute_conversation_cache_rehydrate_from_postgres_failed")
				}
			}
		}
	}

	if conversationPayload.ID == 0 {
		return numan_error.NewNotFound(numan_error.CodeNotFound, "Conversation introuvable ou inactive.", nil)
	}

	// Règle métier : Si le groupe est en mode "Admins Uniquement" (WritePermission = 1),
	// le membre standard n'a déjà pas le droit de parole, la sanction est inutile.
	if conversationPayload.Settings.WritePermission == 1 && targetMemberPayload.Role == variables.MemberRoleNormal {
		return numan_error.NewForbidden(numan_error.CodeForbidden, "Ce membre n'a déjà pas le droit de parole en raison des permissions actuelles du groupe.", nil)
	}

	// ── ÉTAPE 3 : APPLICATION DE LA PUNITION ────────────────────────────────

	targetMemberPayload.Settings.RestrictedUntil = input.RestrictedUntil
	targetMemberPayload.UpdatedAt = domain.NowMillis()

	if err := targetMemberPayload.Validate(); err != nil {
		// Error already wrapped by targetMemberPayload.Validate; propagate it without wrapping again.
		return err
	}

	// ── ÉTAPE 4 : MISE À JOUR SYNCHRONE (L1 OBJECT ET SPEED CACHE) ──────────

	if errSetObj := object_cache_service.SetMemberInObjectCache(ctx, targetMemberPayload); errSetObj != nil {
		numan_log.Warn(ctx).Err(errSetObj).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("member_mute_object_cache_update_failed")
	}

	memberCompositeID := fmt.Sprintf("%d:%d", input.ConversationID, input.TargetUserID)
	var liteMember lite_models.MemberLiteRequest

	if errSpeedCache := redis.ConvMembers.GetObject(ctx, memberCompositeID, &liteMember); errSpeedCache == nil {
		liteMember.Settings.RestrictedUntil = input.RestrictedUntil
		if errSetLite := redis.ConvMembers.SetObject(ctx, memberCompositeID, liteMember); errSetLite != nil {
			numan_log.Warn(ctx).Err(errSetLite).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(input.TargetUserID).Action(numan_log.ActionUpdate).Msg("member_mute_speed_cache_update_failed")
		}
	}

	// ── ÉTAPE 5 : PERSISTANCE ASYNCHRONE ET LEDGER (WRITE-BEHIND) ───────────

	errQueue := redis.EnqueueDB(ctx, targetMemberPayload.ID, input.ConversationID, redis.EntityMembers, redis.ActionUpdate, targetMemberPayload, redis.TargetAll)
	if errQueue != nil {
		// Error already wrapped by redis.EnqueueDB; propagate it without wrapping again.
		return errQueue
	}

	// Malus Trust Score si exclusion d'une communauté publique (§C.13 : -0.10)
	if input.RestrictedUntil > domain.NowMillis() {
		if errTrust := moderation_service.PublishTrustScoreEvent(
			ctx,
			input.TargetUserID,
			variables.TrustTriggerMutedInPublicComm,
			input.ConversationID,
			"Mute temporaire dans un salon ou communauté",
		); errTrust != nil {
			numan_log.Warn(ctx).Err(errTrust).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(input.TargetUserID).Msg("member_mute_trust_event_publish_failed")
		}
	}

	// SYNC LEDGER (Trigger d'invalidation mutuelle)
	go func(cID int64) {
		bgCtx := numan_log.DetachContext(ctx)
		participantsStringList, errMembers := redis.ConvParticipants.SMembers(bgCtx, cID)
		if errMembers != nil {
			numan_log.Warn(bgCtx).Err(errMembers).Dep(numan_log.DepRedis).ConversationID(cID).Msg("member_mute_participants_cache_read_failed")
			return
		}

		syncTargetIDs := pkg.ParseInt64List(participantsStringList)
		if errLedger := cache_service.RecordConversationMutation(bgCtx, cID, syncTargetIDs); errLedger != nil {
			numan_log.Warn(bgCtx).Err(errLedger).Dep(numan_log.DepRedis).ConversationID(cID).Action(numan_log.ActionSync).Msg("member_mute_sync_ledger_record_failed")
		}
	}(input.ConversationID)

	// ── ÉTAPE 6 : NOTIFICATION ET MESSAGE SYSTÈME ───────────────────────────

	go func() {
		bgCtx := numan_log.DetachContext(ctx)

		// A. Diffusion temps réel de la pénalité pour l'interface UI
		if errBroadcast := realtime_service.BroadcastToConversation(bgCtx, input.ConversationID, "member.muted", targetMemberPayload); errBroadcast != nil {
			numan_log.Warn(bgCtx).Err(errBroadcast).Dep(numan_log.DepWebSocket).ConversationID(input.ConversationID).TargetUserID(input.TargetUserID).Msg("member_muted_ws_broadcast_failed")
		}

		// B. Message Système pour historique
		callerUserLite, errCaller := cache_service.GetUserLite(bgCtx, callerID)
		targetUserLite, errTarget := cache_service.GetUserLite(bgCtx, input.TargetUserID)

		callerUsername := "Unknown User"
		if errCaller == nil {
			callerUsername = callerUserLite.Username
		}
		targetUsername := "Unknown User"
		if errTarget == nil {
			targetUsername = targetUserLite.Username
		}

		systemMessageInput := message_models.CreateMessageInput{
			ConversationID: input.ConversationID,
			MessageType:    variables.MessageTypeSystem,
			Content:        "",
			Attachments: map[string]any{
				"sys_action": variables.SysActionMemberMuted,
				"actor": map[string]any{
					"id":       callerID,
					"username": callerUsername,
				},
				"target": map[string]any{
					"id":       input.TargetUserID,
					"username": targetUsername,
				},
				"metadata": map[string]any{
					"restricted_until": input.RestrictedUntil,
				},
			},
		}

		// By-pass du mode lecture-seule pour l'Admin s'il était lui-même restreint (isInternal = true)
		if _, errSysMsg := message_service.CreateMessage(bgCtx, callerID, input.ConversationID, systemMessageInput, true); errSysMsg != nil {
			numan_log.Warn(bgCtx).Err(errSysMsg).ConversationID(input.ConversationID).TargetUserID(input.TargetUserID).Msg("member_muted_system_message_failed")
		}
	}()

	return nil
}
