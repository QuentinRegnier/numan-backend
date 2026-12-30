package member_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : MISE À JOUR DES PARAMÈTRES PERSONNELS DU MEMBRE
// ############################################################################

// UpdateMemberSettings gère la mise à jour partielle des paramètres de silence et de médias
// d'un membre pour une conversation spécifique.
func UpdateMemberSettings(ctx context.Context, callerID int64, input member_models.UpdateMemberSettingsInput) (member_models.UpdateMemberSettingsOutput, error) {
	if callerID <= 0 {
		return member_models.UpdateMemberSettingsOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return member_models.UpdateMemberSettingsOutput{}, err
	}

	// ── ÉTAPE 1 : RÉCUPÉRATION ET CONTRÔLE D'ACCÈS ──────────────────────────

	memberPayload, errSecurity := security_service.LeftMember(ctx, input.ConversationID, callerID)
	if errSecurity != nil {
		// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
		return member_models.UpdateMemberSettingsOutput{}, errSecurity
	}

	// ── ÉTAPE 2 : MODIFICATION PARTIELLE ────────────────────────────────────

	memberPayload.Settings.IsMuted = input.IsMuted
	memberPayload.Settings.MuteExpireAt = input.MuteExpiresAt
	memberPayload.Settings.MediaAutoDownload = input.MediaAutoDownload
	memberPayload.UpdatedAt = domain.NowMillis()

	if err := memberPayload.Validate(); err != nil {
		// Error already wrapped by memberPayload.Validate; propagate it without wrapping again.
		return member_models.UpdateMemberSettingsOutput{}, err
	}

	// ── ÉTAPE 3 : MISE À JOUR SYNCHRONE DU CACHE RAM L1 ─────────────────────

	if errSetObj := object_cache_service.SetMemberInObjectCache(ctx, memberPayload); errSetObj != nil {
		numan_log.Warn(ctx).Err(errSetObj).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).Action(numan_log.ActionUpdate).Msg("member_settings_object_cache_update_failed")
	}

	liteMemberRequest := lite_models.MemberLiteRequest{
		ConversationID:    memberPayload.ConversationID,
		UserID:            memberPayload.UserID,
		Role:              memberPayload.Role,
		Settings:          service.ToMemberSettingsLite(memberPayload.Settings),
		UnreadCount:       memberPayload.UnreadCount,
		FrozenMessageID:   memberPayload.FrozenMessageID,
		LastReadMessageID: memberPayload.LastReadMessageID,
		JoinedAt:          memberPayload.JoinedAt,
	}
	latestActivityTimestampMs, errSpeed := cache_service.UpdateMemberSpeedCacheWithTimestampForType(ctx, liteMemberRequest, variables.ConversationTypeGroup, false)
	if errSpeed != nil {
		numan_log.Warn(ctx).Err(errSpeed).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).Action(numan_log.ActionUpdate).Msg("member_settings_speed_cache_update_failed")
		latestActivityTimestampMs = cache_service.TouchInboxActivity(ctx, callerID)
	}

	// ── ÉTAPE 4 : PERSISTANCE ASYNCHRONE ────────────────────────────────────

	errQueue := redis.EnqueueDB(ctx, memberPayload.ID, input.ConversationID, redis.EntityMembers, redis.ActionUpdate, memberPayload, redis.TargetAll)
	if errQueue != nil {
		// Error already wrapped by redis.EnqueueDB; propagate it without wrapping again.
		return member_models.UpdateMemberSettingsOutput{}, errQueue
	}

	// ── ÉTAPE 5 : SYNC LEDGER (TRIGGER D'INVALIDATION LOCAL) ────────────────

	go func(cID int64, uID int64, updated member_models.MemberPayload) {
		bgCtx := numan_log.DetachContext(ctx)
		// Le changement de paramètre (ex: Mute) n'affecte QUE l'utilisateur appelant,
		// on ne déclenche donc le signal de mutation et la synchro live multi-appareils que pour lui.
		if errLedger := cache_service.RecordConversationMutation(bgCtx, cID, []int64{uID}); errLedger != nil {
			numan_log.Warn(bgCtx).Err(errLedger).Dep(numan_log.DepRedis).ConversationID(cID).Action(numan_log.ActionSync).Msg("member_settings_sync_ledger_record_failed")
		}
		if errWS := realtime_service.DistributeToUser(bgCtx, variables.NotificationMemberSettingsUpdated, updated, uID); errWS != nil {
			numan_log.Warn(bgCtx).Err(errWS).Dep(numan_log.DepWebSocket).ConversationID(cID).Msg("member_settings_ws_distribute_failed")
		}
	}(input.ConversationID, callerID, memberPayload)

	return member_models.UpdateMemberSettingsOutput{
		InboxUpdateAt: latestActivityTimestampMs,
	}, nil
}
