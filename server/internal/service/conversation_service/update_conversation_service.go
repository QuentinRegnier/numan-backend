package conversation_service

import (
	"context"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	infraPostgres "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	pgRepo "github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/community_recommendation_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : MISE À JOUR DES MÉTADONNÉES D'UNE CONVERSATION
// ############################################################################

// UpdateConversation gère la modification (Titre, Règles, Description, Avatar, Liens, Langue)
// d'un groupe ou d'une communauté. Rejette automatiquement les MP.
func UpdateConversation(ctx context.Context, callerID int64, conversationID int64, input conversation_models.UpdateConversationInput) (conversation_models.UpdateConversationOutput, error) {
	if callerID <= 0 {
		return conversation_models.UpdateConversationOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if conversationID <= 0 {
		return conversation_models.UpdateConversationOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de conversation doit être strictement positif.", nil)
	}
	if input.ConversationID == 0 {
		input.ConversationID = conversationID
	} else if input.ConversationID != conversationID {
		return conversation_models.UpdateConversationOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de conversation ne correspond pas à la cible.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return conversation_models.UpdateConversationOutput{}, err
	}

	// ── ÉTAPE 1 : CONTRÔLE DE SÉCURITÉ ET RÉCUPÉRATION COMPLÈTE ─────────────

	conversationPayload, errSecurity := security_service.LeftConversation(ctx, conversationID, callerID)
	if errSecurity != nil {
		// Error already wrapped by security_service.LeftConversation; propagate it without wrapping again.
		return conversation_models.UpdateConversationOutput{}, errSecurity
	}

	if conversationPayload.Type == variables.ConversationTypeDirect {
		return conversation_models.UpdateConversationOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Impossible de modifier les métadonnées ou les paramètres d'un message privé.", nil)
	}

	// ── ÉTAPE 2 : ÉVALUATION ET APPLICATION DES MODIFICATIONS ───────────────

	hasTitleChanged := false
	if input.Title != conversationPayload.Title {
		conversationPayload.Title = input.Title
		hasTitleChanged = true
	}

	hasDescriptionChanged := false
	hasAvatarChanged := false
	hasSettingsChanged := false
	hasLinkChanged := false
	hasLangChanged := false
	oldLang := conversationPayload.Lang
	oldPinSlot := conversationPayload.PinSlot

	// Évaluation spécifique de la règle d'approbation (Pour déclenchement de routine de fond)
	wasApprovalRequired := conversationPayload.Settings.JoinApprovalRequired

	if input.Settings != conversationPayload.Settings {
		conversationPayload.Settings = input.Settings
		hasSettingsChanged = true
	}

	isApprovalRestrictionDropped := conversationPayload.Type == variables.ConversationTypeCommunityPub && wasApprovalRequired && !conversationPayload.Settings.JoinApprovalRequired

	// Restrictions selon le type (Seules les communautés publiques ont le droit à tous les champs)
	if conversationPayload.Type == variables.ConversationTypeCommunityPub {
		if input.Description != conversationPayload.Description {
			conversationPayload.Description = input.Description
			hasDescriptionChanged = true
		}
		if input.AvatarID != conversationPayload.AvatarID {
			conversationPayload.AvatarID = input.AvatarID
			hasAvatarChanged = true
		}
		if input.ExternalLink != conversationPayload.ExternalLink {
			conversationPayload.ExternalLink = input.ExternalLink
			hasLinkChanged = true
		}
		if strings.TrimSpace(input.Lang) != "" {
			normalizedLang, okLang := variables.NormalizeCommunityLang(input.Lang)
			if !okLang {
				return conversation_models.UpdateConversationOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La langue spécifiée n'est pas supportée.", nil)
			}
			if normalizedLang != conversationPayload.Lang {
				conversationPayload.Lang = normalizedLang
				conversationPayload.PinSlot = 0
				hasLangChanged = true
			}
		}
	} else {
		// Tolérance zéro si un groupe standard essaie de modifier des données de communauté
		if (input.Description != "" && input.Description != conversationPayload.Description) ||
			(input.AvatarID != 0 && input.AvatarID != conversationPayload.AvatarID) ||
			(input.ExternalLink.URL != "" || input.ExternalLink.Title != "") ||
			strings.TrimSpace(input.Lang) != "" {
			return conversation_models.UpdateConversationOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Seules les communautés publiques peuvent posséder une description, un avatar, une langue ou un lien externe.", nil)
		}
	}

	conversationPayload.UpdatedAt = domain.NowMillis()

	if err := conversationPayload.Validate(); err != nil {
		// Error already wrapped by conversationPayload.Validate; propagate it without wrapping again.
		return conversation_models.UpdateConversationOutput{}, err
	}

	// ── ÉTAPE 2B : SYNCHRONISATION L3 ATOMIQUE EN CAS DE CHANGEMENT DE LANGUE ─
	if hasLangChanged && infraPostgres.PostgresDB != nil {
		if _, errPgLang := pgRepo.FuncUpdateCommunityLang(ctx, conversationPayload.ID, conversationPayload.Lang); errPgLang != nil {
			// Error already wrapped by pgRepo.FuncUpdateCommunityLang; propagate it without wrapping again.
			return conversation_models.UpdateConversationOutput{}, errPgLang
		}
	}

	// ── ÉTAPE 3B : RÉCONCILIATION REDIS RECOMMANDATION SUR CHANGEMENT DE LANGUE
	if hasLangChanged {
		if oldLang != "" {
			if oldPinSlot > 0 {
				if errDelPin := cache_service.DeleteCommunityPinInCache(ctx, oldLang, oldPinSlot); errDelPin != nil {
					numan_log.Warn(ctx).Err(errDelPin).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Str("old_lang", oldLang).Int("old_pin_slot", oldPinSlot).Msg("community_lang_change_old_pin_delete_failed")
				}
			}
			if errRemPin := cache_service.RemoveCommunityPinByConversationID(ctx, oldLang, conversationPayload.ID); errRemPin != nil {
				numan_log.Warn(ctx).Err(errRemPin).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Str("old_lang", oldLang).Msg("community_lang_change_old_pin_cleanup_failed")
			}
		}

		scoreToMove := 0.0
		hadScore := false
		if oldLang != "" {
			if prevScore, found, errGet := cache_service.GetRankedCommunityScore(ctx, oldLang, conversationPayload.ID); errGet == nil && found {
				scoreToMove = prevScore
				hadScore = true
			}
			if errRemRank := cache_service.RemoveRankedCommunity(ctx, oldLang, conversationPayload.ID); errRemRank != nil {
				numan_log.Warn(ctx).Err(errRemRank).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Str("old_lang", oldLang).Msg("community_lang_change_old_recommendation_remove_failed")
			}
		}

		if !hadScore {
			memberCount := 1
			if card, errCard := redis.ConvParticipants.SCard(ctx, conversationPayload.ID); errCard == nil && card > 0 {
				memberCount = int(card)
			}
			scoreToMove = community_recommendation_service.ComputeInitialCreationScore(
				models.ResolveCommunityModeFromWritePermission(conversationPayload.Settings.WritePermission),
				conversationPayload.IsPartner,
				false,
				0,
				memberCount,
				domain.NowTime(),
				community_recommendation_service.LoadScoringConfig(),
			)
		}

		if errUpsert := cache_service.UpsertRankedCommunityScore(ctx, conversationPayload.Lang, conversationPayload.ID, scoreToMove); errUpsert != nil {
			numan_log.Warn(ctx).Err(errUpsert).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Lang(conversationPayload.Lang).Msg("community_lang_change_new_recommendation_upsert_failed")
		}
	}

	// ── ÉTAPES 3, 4 & 6 : COMMIT SYNCHRONE L1 + WRITE-BEHIND + ACTIVITY EN 1 PIPELINE ──

	hasMetaChanged := hasTitleChanged || hasDescriptionChanged || hasAvatarChanged || hasSettingsChanged || hasLinkChanged || hasLangChanged
	var liteConversationRequest lite_models.ConvLiteRequest
	if hasMetaChanged {
		liteConversationRequest = service.ToConvLiteRequest(conversationPayload)
	}
	latestActivityTimestampMs := domain.NowMillis()

	errSetConv, errSetMeta, errQueue, errActivity := redis.ExecConversationUpdateCommit(
		ctx,
		conversationPayload.ID,
		conversationPayload,
		hasMetaChanged,
		liteConversationRequest,
		conversationPayload.ID,
		conversationPayload.ID,
		redis.EntityConversation,
		redis.ActionUpdate,
		redis.TargetAll,
		callerID,
		latestActivityTimestampMs,
	)
	if errSetConv != nil {
		numan_log.Warn(ctx).Err(errSetConv).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Msg("conversation_update_object_cache_set_failed")
	}
	if hasMetaChanged && errSetMeta != nil {
		numan_log.Warn(ctx).Err(errSetMeta).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Msg("conversation_update_meta_cache_set_failed")
	}
	if errQueue != nil {
		// Error already wrapped by redis.ExecConversationUpdateCommit; propagate it without wrapping again.
		return conversation_models.UpdateConversationOutput{}, errQueue
	}
	if errActivity != nil {
		numan_log.Warn(ctx).Err(errActivity).Dep(numan_log.DepRedis).TargetUserID(callerID).Msg("inbox_activity_timestamp_update_failed")
		latestActivityTimestampMs = -1
	}

	// ── ÉTAPE 5 : DÉLÉGATION WEBSOCKETS ET ROUTINES DE FOND ─────────────────

	go func(payload conversation_models.ConversationPayload, convID int64, adminID int64, dropApproval bool) {
		backgroundContext := numan_log.DetachContext(ctx)

		isCommunity := payload.Type == variables.ConversationTypeCommunityPriv || payload.Type == variables.ConversationTypeCommunityPub
		if isCommunity {
			// A. Émission Temps Réel (WebSockets - Mode Twitch sans relecture L1 redondante)
			if errBroadcast := realtime_service.BroadcastToConversationWithTypeAndParticipants(backgroundContext, convID, payload.Type, "conversation.updated", payload, nil); errBroadcast != nil {
				numan_log.Warn(backgroundContext).Err(errBroadcast).Dep(numan_log.DepWebSocket).ConversationID(convID).Msg("conversation_updated_ws_broadcast_failed")
			}

			// B. SYNC LEDGER côté serveur (EVALSHA Lua en Standalone/Sentinel, fallback Cluster-safe sinon)
			if errSync := cache_service.RecordConversationMutationForConversation(backgroundContext, convID); errSync != nil {
				numan_log.Warn(backgroundContext).Err(errSync).Dep(numan_log.DepRedis).ConversationID(convID).Action(numan_log.ActionSync).Msg("conversation_update_sync_ledger_record_failed")
			}
		} else {
			// Groupes privés : une seule lecture SMEMBERS partagée entre Fan-Out WS et Sync Ledger
			participantsStringList, errMembers := redis.ConvParticipants.SMembers(backgroundContext, convID)
			if errMembers != nil {
				numan_log.Warn(backgroundContext).Err(errMembers).Dep(numan_log.DepRedis).ConversationID(convID).Msg("conversation_update_participants_read_failed")
				if errBroadcast := realtime_service.BroadcastToConversationWithTypeAndParticipants(backgroundContext, convID, payload.Type, "conversation.updated", payload, nil); errBroadcast != nil {
					numan_log.Warn(backgroundContext).Err(errBroadcast).Dep(numan_log.DepWebSocket).ConversationID(convID).Msg("conversation_updated_ws_broadcast_failed")
				}
			} else {
				syncTargetIDs := pkg.ParseInt64List(participantsStringList)
				if errBroadcast := realtime_service.BroadcastToConversationWithTypeAndParticipants(backgroundContext, convID, payload.Type, "conversation.updated", payload, syncTargetIDs); errBroadcast != nil {
					numan_log.Warn(backgroundContext).Err(errBroadcast).Dep(numan_log.DepWebSocket).ConversationID(convID).Msg("conversation_updated_ws_broadcast_failed")
				}
				if errSync := cache_service.RecordConversationMutation(backgroundContext, convID, syncTargetIDs); errSync != nil {
					numan_log.Warn(backgroundContext).Err(errSync).Dep(numan_log.DepRedis).ConversationID(convID).Action(numan_log.ActionSync).Msg("conversation_update_sync_ledger_record_failed")
				}
			}
		}

		// C. Traitement massif des membres si la communauté vient d'être passée en "Entrée Libre"
		if dropApproval {
			acceptAllPendingMembers(backgroundContext, convID, adminID)
		}
	}(conversationPayload, conversationPayload.ID, callerID, isApprovalRestrictionDropped)

	return conversation_models.UpdateConversationOutput{
		InboxUpdateAt: latestActivityTimestampMs,
	}, nil
}
