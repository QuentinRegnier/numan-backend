package community_recommendation_service

import (
	"context"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// resolveTargetCommunityLang résout la langue cible selon l'ordre :
// 1. Paramètre explicite normalisé
// 2. Préférence DisplayAndContent.Language de UserSettings
// 3. Langue par défaut de la plateforme ("fr")
func resolveTargetCommunityLang(ctx context.Context, callerID int64, explicitLang string) string {
	if strings.TrimSpace(explicitLang) != "" {
		if norm, ok := variables.NormalizeCommunityLang(explicitLang); ok {
			return norm
		}
	}
	if settings, err := object_cache_service.GetUserSettingsCascade(ctx, callerID); err == nil {
		langID := settings.DisplayAndContent.Language
		if variables.IsSupportedLanguage(langID) {
			if norm, ok := variables.NormalizeCommunityLang(variables.LangToISO(langID)); ok {
				return norm
			}
		}
	}
	return variables.DefaultLanguageISO
}

// loadConvMetasWithFallback lit les ConvMeta en batch L1 et auto-guérit les cache misses depuis L1 Object / L3 Postgres.
func loadConvMetasWithFallback(ctx context.Context, ids []int64) map[int64]lite_models.ConvLiteRequest {
	metas, missing, err := cache_service.GetConvMetaBatch(ctx, ids)
	if err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Msg("community_conv_meta_mget_failed")
		metas = make(map[int64]lite_models.ConvLiteRequest)
		missing = ids
	}

	for _, id := range missing {
		if convObj, errObj := object_cache_service.GetConversationFromObjectCache(ctx, id); errObj == nil && convObj.ID != 0 {
			if convObj.State == variables.ConversationStateActive && convObj.Type == variables.ConversationTypeCommunityPub {
				lite := service.ToConvLiteRequest(convObj)
				metas[id] = lite
				if errSet := redis.ConvMeta.SetObject(ctx, id, lite); errSet != nil {
					numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).ConversationID(id).Msg("community_conv_meta_heal_from_object_failed")
				}
			}
			continue
		}

		if pgConv, errPg := postgres.FuncGetConversation(ctx, id); errPg == nil && pgConv.ID != 0 {
			if pgConv.State == variables.ConversationStateActive && pgConv.Type == variables.ConversationTypeCommunityPub {
				lite := service.ToConvLiteRequest(pgConv)
				metas[id] = lite
				if errObjSet := object_cache_service.SetConversationInObjectCache(ctx, pgConv); errObjSet != nil {
					numan_log.Warn(ctx).Err(errObjSet).Dep(numan_log.DepRedis).ConversationID(id).Msg("community_object_cache_heal_from_l3_failed")
				}
				if errMetaSet := redis.ConvMeta.SetObject(ctx, id, lite); errMetaSet != nil {
					numan_log.Warn(ctx).Err(errMetaSet).Dep(numan_log.DepRedis).ConversationID(id).Msg("community_conv_meta_heal_from_l3_failed")
				}
			}
		}
	}
	return metas
}

// syncCommunityCachesAfterAdminMutation maintient la cohérence entre L3 (déjà muté),
// L1 Object Cache, L1 ConvMeta et L2 MongoDB (via Write-Behind TargetMongo).
func syncCommunityCachesAfterAdminMutation(
	ctx context.Context,
	convID int64,
	mutatePayload func(conversation_models.ConversationPayload) conversation_models.ConversationPayload,
	mutateLite func(lite_models.ConvLiteRequest) lite_models.ConvLiteRequest,
) {
	if convObj, err := object_cache_service.GetConversationFromObjectCache(ctx, convID); err == nil && convObj.ID != 0 {
		convObj = mutatePayload(convObj)
		convObj.UpdatedAt = domain.NowMillis()
		if errObjSet := object_cache_service.SetConversationInObjectCache(ctx, convObj); errObjSet != nil {
			numan_log.Warn(ctx).Err(errObjSet).Dep(numan_log.DepRedis).ConversationID(convID).Msg("community_admin_object_cache_update_failed")
		}
		if errMetaSet := redis.ConvMeta.SetObject(ctx, convID, service.ToConvLiteRequest(convObj)); errMetaSet != nil {
			numan_log.Warn(ctx).Err(errMetaSet).Dep(numan_log.DepRedis).ConversationID(convID).Msg("community_admin_conv_meta_update_failed")
		}
		if errEnq := redis.EnqueueDB(ctx, convObj.ID, convObj.ID, redis.EntityConversation, redis.ActionUpdate, convObj, redis.TargetMongo); errEnq != nil {
			numan_log.Error(ctx).Err(errEnq).Dep(numan_log.DepRedis).ConversationID(convID).Action(numan_log.ActionUpdate).Msg("community_admin_mongo_enqueue_failed")
		}
		return
	}

	// Si absent de l'Object Cache L1, mettre à jour ConvMeta en place si présent
	if redis.IsReady() && redis.ConvMeta != nil {
		var meta lite_models.ConvLiteRequest
		if err := redis.ConvMeta.GetObject(ctx, convID, &meta); err == nil && meta.ID != 0 {
			meta = mutateLite(meta)
			if errMetaSet := redis.ConvMeta.SetObject(ctx, convID, meta); errMetaSet != nil {
				numan_log.Warn(ctx).Err(errMetaSet).Dep(numan_log.DepRedis).ConversationID(convID).Msg("community_admin_conv_meta_inplace_update_failed")
			}
		}
	}

	// Tenter une réhydratation L3 -> L1/L2 pour garantir la convergence Mongo
	if pgConv, errPg := postgres.FuncGetConversation(ctx, convID); errPg == nil && pgConv.ID != 0 {
		pgConv = mutatePayload(pgConv)
		if errObjSet := object_cache_service.SetConversationInObjectCache(ctx, pgConv); errObjSet != nil {
			numan_log.Warn(ctx).Err(errObjSet).Dep(numan_log.DepRedis).ConversationID(convID).Msg("community_admin_object_cache_rehydrate_failed")
		}
		if errMetaSet := redis.ConvMeta.SetObject(ctx, convID, service.ToConvLiteRequest(pgConv)); errMetaSet != nil {
			numan_log.Warn(ctx).Err(errMetaSet).Dep(numan_log.DepRedis).ConversationID(convID).Msg("community_admin_conv_meta_rehydrate_failed")
		}
		if errEnq := redis.EnqueueDB(ctx, pgConv.ID, pgConv.ID, redis.EntityConversation, redis.ActionUpdate, pgConv, redis.TargetMongo); errEnq != nil {
			numan_log.Error(ctx).Err(errEnq).Dep(numan_log.DepRedis).ConversationID(convID).Action(numan_log.ActionUpdate).Msg("community_admin_rehydrate_mongo_enqueue_failed")
		}
	}
}
