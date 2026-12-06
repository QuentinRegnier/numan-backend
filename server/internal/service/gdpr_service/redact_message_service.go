package gdpr_service

import (
	"context"
	"strconv"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/gdpr_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
)

// AdminRedactMessageService handles POST /admin/gdpr/redact-message (Admin Grade 4 + WireGuard).
// Provides DPO targeted GDPR Art. 17 redaction or physical hard deletion of a specific message
// with mandatory fail-closed audit logging in compliance.vault_access_audit, 2-phase S3 media
// purging for attachments, L1/L2/L3 synchronization, and real-time WebSocket notification.
func AdminRedactMessageService(
	ctx context.Context,
	adminID int64,
	input gdpr_models.AdminRedactMessageInput,
) (gdpr_models.AdminRedactMessageOutput, error) {
	if adminID <= 0 {
		return gdpr_models.AdminRedactMessageOutput{}, numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Authentification administrateur requise.", nil)
	}
	if errVal := input.Validate(); errVal != nil {
		return gdpr_models.AdminRedactMessageOutput{}, errVal
	}

	// 1. Mandatory fail-closed CNIL Délib. 2021-122 audit BEFORE any mutation
	if errAudit := compliance_service.RecordVaultAccessAudit(
		ctx,
		adminID,
		compliance_models.AuditActionRedactMessage,
		compliance_models.LCENEntityMessage,
		input.MessageID,
		input.LegalBasisRef,
	); errAudit != nil {
		return gdpr_models.AdminRedactMessageOutput{}, errAudit
	}

	nowMs := domain.NowMillis()
	var purgedMediaIDs []int64

	switch input.RedactMode {
	case gdpr_models.RedactModeContent:
		var errPG error
		purgedMediaIDs, errPG = postgres.FuncRedactMessageContentPG(
			ctx,
			input.ConversationID,
			input.MessageID,
			message_models.GDPRRedactedMessagePlaceholder,
			input.PurgeAttachments,
			nowMs,
		)
		if errPG != nil {
			return gdpr_models.AdminRedactMessageOutput{}, errPG
		}

		if errL2 := mongo.FuncRedactMessageContentL2(ctx, input.MessageID, message_models.GDPRRedactedMessagePlaceholder, input.PurgeAttachments, nowMs); errL2 != nil {
			numan_log.Warn(ctx).Err(errL2).Dep(numan_log.DepMongo).MessageID(input.MessageID).ConversationID(input.ConversationID).Msg("gdpr_redact_message_l2_failed")
		}
		if errDel := object_cache_service.DeleteMessageFromObjectCache(ctx, input.MessageID); errDel != nil {
			numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).MessageID(input.MessageID).Msg("gdpr_redact_message_cache_evict_failed")
		}
		for _, mid := range purgedMediaIDs {
			if errDel := object_cache_service.DeleteMediaFromObjectCache(ctx, mid); errDel != nil {
				numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).MediaID(mid).MessageID(input.MessageID).Msg("gdpr_redact_media_cache_evict_failed")
			}
		}

		wsPayload := map[string]any{
			"id":              input.MessageID,
			"conversation_id": input.ConversationID,
			"content":         message_models.GDPRRedactedMessagePlaceholder,
			"redacted":        true,
			"updated_at":      nowMs,
		}
		if input.PurgeAttachments {
			wsPayload["attachments"] = map[string]any{
				"media_unavailable": true,
				"placeholder":       "[media_unavailable]",
			}
		}
		if errWS := realtime_service.BroadcastToConversation(ctx, input.ConversationID, "message.updated", wsPayload); errWS != nil {
			numan_log.Warn(ctx).Err(errWS).Dep(numan_log.DepWebSocket).ConversationID(input.ConversationID).MessageID(input.MessageID).Msg("gdpr_redact_ws_broadcast_failed")
		}

	case gdpr_models.RedactModeHardDelete:
		if input.PurgeAttachments {
			var errMed error
			purgedMediaIDs, errMed = postgres.FuncMarkMessageAttachmentsForPurgePG(ctx, input.ConversationID, input.MessageID, nowMs)
			if errMed != nil {
				return gdpr_models.AdminRedactMessageOutput{}, errMed
			}
			for _, mid := range purgedMediaIDs {
				if errDel := object_cache_service.DeleteMediaFromObjectCache(ctx, mid); errDel != nil {
					numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).MediaID(mid).MessageID(input.MessageID).Msg("gdpr_hard_delete_media_cache_evict_failed")
				}
			}
		}

		// Atomic Write-Behind physical hard delete across PostgreSQL L3 + MongoDB L2
		if errQ := redis.EnqueueDB(
			ctx,
			input.MessageID,
			input.ConversationID,
			redis.EntityMessage,
			redis.ActionHardDelete,
			map[string]any{
				"id":              input.MessageID,
				"conversation_id": input.ConversationID,
			},
			redis.TargetAll,
		); errQ != nil {
			return gdpr_models.AdminRedactMessageOutput{}, numan_error.NewInternal(errQ)
		}

		// Immediate L1 eviction (Object Cache + Conversation MessagesIndex ZSET)
		if errDel := object_cache_service.DeleteMessageFromObjectCache(ctx, input.MessageID); errDel != nil {
			numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).MessageID(input.MessageID).Msg("gdpr_hard_delete_message_cache_evict_failed")
		}
		if redis.MessagesIndex != nil && redis.MessagesIndex.IsReady() {
			if errRem := redis.MessagesIndex.ZRem(ctx, input.ConversationID, strconv.FormatInt(input.MessageID, 10)); errRem != nil {
				numan_log.Warn(ctx).Err(errRem).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).MessageID(input.MessageID).Msg("gdpr_hard_delete_message_index_remove_failed")
			}
		}

		if errWS := realtime_service.BroadcastToConversation(ctx, input.ConversationID, "message.deleted", map[string]any{
			"id":              input.MessageID,
			"conversation_id": input.ConversationID,
			"hard_deleted":    true,
			"updated_at":      nowMs,
		}); errWS != nil {
			numan_log.Warn(ctx).Err(errWS).Dep(numan_log.DepWebSocket).ConversationID(input.ConversationID).MessageID(input.MessageID).Msg("gdpr_hard_delete_ws_broadcast_failed")
		}
	}

	numan_log.Info(ctx).
		Int64("admin_id", adminID).
		ConversationID(input.ConversationID).
		MessageID(input.MessageID).
		Str("redact_mode", input.RedactMode).
		Int("attachments_purged", len(purgedMediaIDs)).
		Msg("gdpr_message_redacted_by_dpo")

	return gdpr_models.AdminRedactMessageOutput{
		ConversationID:    input.ConversationID,
		MessageID:         input.MessageID,
		RedactMode:        input.RedactMode,
		AttachmentsPurged: len(purgedMediaIDs),
		RedactedAt:        nowMs,
	}, nil
}
