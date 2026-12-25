package community_recommendation_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/community_recommendation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
)

// UnpinCommunity retire de manière idempotente l'épinglage d'une communauté publique.
func UnpinCommunity(
	ctx context.Context,
	adminID int64,
	input community_recommendation_models.UnpinCommunityInput,
) (community_recommendation_models.UnpinCommunityOutput, error) {
	if err := security_service.LeftAdmin(ctx, adminID); err != nil {
		// Error already wrapped by security_service.LeftAdmin; propagate it without wrapping again.
		return community_recommendation_models.UnpinCommunityOutput{}, err
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by community_recommendation_models.UnpinCommunityInput.Validate; propagate it without wrapping again.
		return community_recommendation_models.UnpinCommunityOutput{}, err
	}

	res, err := postgres.FuncUnsetCommunityPin(ctx, input.ConversationID)
	if err != nil {
		// Error already wrapped by postgres.FuncUnsetCommunityPin; propagate it without wrapping again.
		return community_recommendation_models.UnpinCommunityOutput{}, err
	}

	switch res.StatusCode {
	case "OK":
		// Continue
	case "NOT_FOUND":
		return community_recommendation_models.UnpinCommunityOutput{}, numan_error.NewNotFound(
			numan_error.CodeNotFound,
			"Communauté introuvable.",
			nil,
		)
	case "NOT_PUBLIC_COMMUNITY", "NOT_ACTIVE_PUBLIC_COMMUNITY":
		return community_recommendation_models.UnpinCommunityOutput{}, numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"Seule une communauté publique peut être désépinglée.",
			nil,
		)
	default:
		return community_recommendation_models.UnpinCommunityOutput{}, numan_error.NewInternal()
	}

	unpinned := res.OldPinSlot > 0
	if unpinned {
		cache_service.InvalidateCommunityRecoLocalCache(res.ConvLang)
		coreOps := redis.AdminCommunityCoreSyncOps{
			PinLang:       res.ConvLang,
			DeletePinSlot: res.OldPinSlot,
		}
		var objUpdates []conversation_models.ConversationPayload
		prepareCommunityAdminSync(ctx, input.ConversationID, func(c conversation_models.ConversationPayload) conversation_models.ConversationPayload {
			c.PinSlot = 0
			return c
		}, func(m lite_models.ConvLiteRequest) lite_models.ConvLiteRequest {
			m.PinSlot = 0
			return m
		}, &coreOps, &objUpdates)
		syncRes := execCommunityAdminSyncParallel(ctx, objUpdates, coreOps)
		if syncRes.DeletePinErr != nil {
			numan_log.Warn(ctx).Err(syncRes.DeletePinErr).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).Msg("community_pin_cache_delete_failed")
		}
		if syncRes.ConvMetaErr != nil {
			numan_log.Warn(ctx).Err(syncRes.ConvMetaErr).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).Msg("community_admin_conv_meta_update_failed")
		}
		if syncRes.EnqueueErr != nil {
			numan_log.Error(ctx).Err(syncRes.EnqueueErr).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).Action(numan_log.ActionUpdate).Msg("community_admin_mongo_enqueue_failed")
		}
	} else if res.ConvLang != "" {
		// Nettoyage défensif en cas de divergence L1/L3
		if errRem := cache_service.RemoveCommunityPinByConversationID(ctx, res.ConvLang, input.ConversationID); errRem != nil {
			numan_log.Warn(ctx).Err(errRem).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).Lang(res.ConvLang).Msg("community_pin_defensive_cleanup_failed")
		}
	}

	numan_log.Info(ctx).
		Int64("admin_id", adminID).
		ConversationID(input.ConversationID).
		Lang(res.ConvLang).
		Bool("unpinned", unpinned).
		Msg("community_unpinned_by_admin")

	return community_recommendation_models.UnpinCommunityOutput{
		ConversationID: input.ConversationID,
		Unpinned:       unpinned,
	}, nil
}
