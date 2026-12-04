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
				numan_log.Warn(ctx).Err(errSetConv).Int64("conversation_id", conversationPayload.ID).Action(numan_log.ActionHydrate).Msg("Échec de la promotion L2->L1 de la conversation lors du Mute")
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
					bgCtx := context.Background()
					if errSync := redis.EnqueueDB(bgCtx, c.ID, c.ID, redis.EntityConversation, redis.ActionUpdate, c, redis.TargetMongo); errSync != nil {
						numan_log.Warn(bgCtx).Err(errSync).Int64("conversation_id", c.ID).Action(numan_log.ActionSync).Msg("Échec de la promotion L3->L2 de la conversation lors du Mute")
					}
				}(conversationPayload)

				if errSetConv := object_cache_service.SetConversationInObjectCache(ctx, conversationPayload); errSetConv != nil {
					numan_log.Warn(ctx).Err(errSetConv).Int64("conversation_id", conversationPayload.ID).Action(numan_log.ActionHydrate).Msg("Échec de la promotion L3->L1 de la conversation lors du Mute")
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
		numan_log.Warn(ctx).Err(errSetObj).Int64("conversation_id", input.ConversationID).Int64("user_id", targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("Échec de mise à jour L1 Object Cache du membre muté")
	}

	memberCompositeID := fmt.Sprintf("%d:%d", input.ConversationID, input.TargetUserID)
	var liteMember lite_models.MemberLiteRequest

	if errSpeedCache := redis.ConvMembers.GetObject(ctx, memberCompositeID, &liteMember); errSpeedCache == nil {
		liteMember.Settings.RestrictedUntil = input.RestrictedUntil
		if errSetLite := redis.ConvMembers.SetObject(ctx, memberCompositeID, liteMember); errSetLite != nil {
			numan_log.Warn(ctx).Err(errSetLite).Int64("conversation_id", input.ConversationID).Int64("user_id", input.TargetUserID).Action(numan_log.ActionUpdate).Msg("Échec de mise à jour L1 Speed Cache du membre muté")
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
			numan_log.Warn(ctx).Err(errTrust).Int64("conversation_id", input.ConversationID).Int64("user_id", input.TargetUserID).Msg("Échec de publication de l'événement Trust Score lors du Mute")
		}
	}

	// SYNC LEDGER (Trigger d'invalidation mutuelle)
	go func(cID int64) {
		bgCtx := context.Background()
		participantsStringList, errMembers := redis.ConvParticipants.SMembers(bgCtx, cID)
		if errMembers != nil {
			numan_log.Warn(bgCtx).Err(errMembers).Int64("conversation_id", cID).Msg("Échec de lecture L1 des participants pour le Sync Ledger lors du Mute")
			return
		}

		syncTargetIDs := pkg.ParseInt64List(participantsStringList)
		if errLedger := cache_service.RecordConversationMutation(bgCtx, cID, syncTargetIDs); errLedger != nil {
			numan_log.Warn(bgCtx).Err(errLedger).Int64("conversation_id", cID).Action(numan_log.ActionSync).Msg("Échec d'enregistrement de mutation conversation dans le Sync Ledger lors du Mute")
		}
	}(input.ConversationID)

	// ── ÉTAPE 6 : NOTIFICATION ET MESSAGE SYSTÈME ───────────────────────────

	go func() {
		bgCtx := context.Background()

		// A. Diffusion temps réel de la pénalité pour l'interface UI
		if errBroadcast := realtime_service.BroadcastToConversation(bgCtx, input.ConversationID, "member.muted", targetMemberPayload); errBroadcast != nil {
			numan_log.Warn(bgCtx).Err(errBroadcast).Int64("conversation_id", input.ConversationID).Int64("user_id", input.TargetUserID).Msg("Échec de diffusion WebSocket pour member.muted")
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
			numan_log.Warn(bgCtx).Err(errSysMsg).Int64("conversation_id", input.ConversationID).Int64("target_user_id", input.TargetUserID).Msg("Échec de création du message système member.muted")
		}
	}()

	return nil
}
