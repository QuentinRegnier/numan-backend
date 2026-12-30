package conversation_service

import (
	"context"
	"strconv"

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
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : RÉCUPÉRATION DE L'INBOX PAGINÉE (CASCADE L1 -> L2 -> L3)
// ############################################################################

// GetUserConversationsPaginated récupère l'inbox avec une cascade complète et promotion en mémoire.
func GetUserConversationsPaginated(ctx context.Context, callerID int64, input conversation_models.GetUserConversationsInput) (conversation_models.GetUserInboxOutput, error) {
	if callerID <= 0 {
		return conversation_models.GetUserInboxOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return conversation_models.GetUserInboxOutput{}, err
	}
	if input.Limit == 0 {
		input.Limit = 50
	}
	var rawInboxItems []cache_service.InboxItemView

	// ── ÉTAPE 0 : GESTION DU MODE FORCE (PURGE RAM L1) ──────────────────────
	if input.Force {
		if errPurge := cache_service.PurgeUserConversations(ctx, callerID); errPurge != nil {
			numan_log.Warn(ctx).Err(errPurge).Dep(numan_log.DepRedis).Msg("inbox_force_cache_purge_failed")
		}
	}

	// ── ÉTAPE 1 : TENTATIVE L1 (SPEED CACHE) ────────────────────────────────
	// Réservé aux premiers éléments (< 100) et hors mode Forcé pour protéger la RAM.
	if input.Offset < int64(variables.MaxZsetInbox) && !input.Force {
		cachedItems, errCache := cache_service.GetInboxView(ctx, callerID, input.Limit, input.Offset)
		if errCache == nil && len(cachedItems) > 0 {
			rawInboxItems = cachedItems
		}
	}

	// ── ÉTAPE 2 : FALLBACK L2 (MONGODB - WARM STORAGE) ──────────────────────
	if len(rawInboxItems) == 0 {
		mongoConversations, errMongo := mongo.MongoLoadConversationPaginated(ctx, callerID, input.Limit, input.Offset)
		if errMongo == nil && len(mongoConversations) > 0 {
			for _, record := range mongoConversations {
				rawInboxItems = append(rawInboxItems, cache_service.InboxItemView{
					Conversation: service.ToConvLiteRequest(record.Conversation),
					Member: lite_models.MemberLiteRequest{
						ConversationID:    record.Member.ConversationID,
						UserID:            record.Member.UserID,
						Role:              record.Member.Role,
						Settings:          service.ToMemberSettingsLite(record.Member.Settings),
						FrozenMessageID:   record.Member.FrozenMessageID,
						LastReadMessageID: record.Member.LastReadMessageID,
						UnreadCount:       record.Member.UnreadCount,
						JoinedAt:          record.Member.JoinedAt,
					},
				})

				// AUTO-GUÉRISON : Hit Mongo L2 -> Réhydratation Redis L1 (Object et Speed)
				go func(fullConv conversation_models.ConversationPayload, fullMember member_models.MemberPayload, offsetVal int64) {
					bgCtx := numan_log.DetachContext(ctx)
					if errSetConv := object_cache_service.SetConversationInObjectCache(bgCtx, fullConv); errSetConv != nil {
						numan_log.Warn(bgCtx).Err(errSetConv).Dep(numan_log.DepRedis).ConversationID(fullConv.ID).Action(numan_log.ActionHydrate).Msg("inbox_conversation_cache_rehydrate_from_mongo_failed")
					}
					if errSetMem := object_cache_service.SetMemberInObjectCache(bgCtx, fullMember); errSetMem != nil {
						numan_log.Warn(bgCtx).Err(errSetMem).Dep(numan_log.DepRedis).ConversationID(fullMember.ConversationID).Action(numan_log.ActionHydrate).Msg("inbox_member_cache_rehydrate_from_mongo_failed")
					}
					cache_service.RehydrateConversationItemInSpeedCache(bgCtx, fullConv, fullMember, offsetVal)
				}(record.Conversation, record.Member, input.Offset)
			}
		}
	}

	// ── ÉTAPE 3 : FALLBACK ULTIME L3 (POSTGRESQL - SOURCE DE VÉRITÉ) ────────
	if len(rawInboxItems) == 0 {
		postgresConversations, errPostgres := postgres.FuncLoadConversationPaginated(ctx, callerID, input.Limit, input.Offset)
		if errPostgres != nil {
			// Error already wrapped by postgres.FuncLoadConversationPaginated; propagate it without wrapping again.
			return conversation_models.GetUserInboxOutput{}, errPostgres
		}

		for _, record := range postgresConversations {
			rawInboxItems = append(rawInboxItems, cache_service.InboxItemView{
				Conversation: service.ToConvLiteRequest(record.Conversation),
				Member: lite_models.MemberLiteRequest{
					ConversationID:    record.Member.ConversationID,
					UserID:            record.Member.UserID,
					Role:              record.Member.Role,
					Settings:          service.ToMemberSettingsLite(record.Member.Settings),
					FrozenMessageID:   record.Member.FrozenMessageID,
					LastReadMessageID: record.Member.LastReadMessageID,
					UnreadCount:       record.Member.UnreadCount,
					JoinedAt:          record.Member.JoinedAt,
				},
			})

			// PROMOTION L3 -> L2 (Mongo) & L1 (Redis)
			go func(fullConv conversation_models.ConversationPayload, fullMember member_models.MemberPayload, offsetVal int64) {
				bgCtx := numan_log.DetachContext(ctx)

				// A. Persistance asynchrone Mongo L2
				if errQueueConv := redis.EnqueueDB(bgCtx, fullConv.ID, fullConv.ID, redis.EntityConversation, redis.ActionUpdate, fullConv, redis.TargetMongo); errQueueConv != nil {
					numan_log.Warn(bgCtx).Err(errQueueConv).Dep(numan_log.DepRedis).ConversationID(fullConv.ID).Action(numan_log.ActionSync).Msg("inbox_conversation_mongo_rehydrate_enqueue_failed")
				}
				if errQueueMem := redis.EnqueueDB(bgCtx, fullMember.ID, fullMember.ConversationID, redis.EntityMembers, redis.ActionUpdate, fullMember, redis.TargetMongo); errQueueMem != nil {
					numan_log.Warn(bgCtx).Err(errQueueMem).Dep(numan_log.DepRedis).Entity(string(redis.EntityMembers), fullMember.ID).ConversationID(fullMember.ConversationID).Action(numan_log.ActionSync).Msg("inbox_member_mongo_rehydrate_enqueue_failed")
				}

				// B. Hydratation L1 Object Cache & Speed Cache
				if errSetConv := object_cache_service.SetConversationInObjectCache(bgCtx, fullConv); errSetConv != nil {
					numan_log.Warn(bgCtx).Err(errSetConv).Dep(numan_log.DepRedis).ConversationID(fullConv.ID).Action(numan_log.ActionHydrate).Msg("inbox_conversation_cache_rehydrate_from_postgres_failed")
				}
				if errSetMem := object_cache_service.SetMemberInObjectCache(bgCtx, fullMember); errSetMem != nil {
					numan_log.Warn(bgCtx).Err(errSetMem).Dep(numan_log.DepRedis).ConversationID(fullMember.ConversationID).Action(numan_log.ActionHydrate).Msg("inbox_member_cache_rehydrate_from_postgres_failed")
				}
				cache_service.RehydrateConversationItemInSpeedCache(bgCtx, fullConv, fullMember, offsetVal)
			}(record.Conversation, record.Member, input.Offset)
		}
	}

	// ── ÉTAPE 4 : MAPPING ET ENRICHISSEMENT VERS LE MODÈLE PUBLIC ───────────
	finalInboxView := make([]conversation_models.InboxConversationView, 0, len(rawInboxItems))
	callerIDString := strconv.FormatInt(callerID, 10)

	for _, item := range rawInboxItems {
		conversationAvatars := getConversationAvatars(ctx, item.Conversation.ID, callerID, item.Conversation.Type)

		displayTitle := item.Conversation.Title
		isUserOnline := false

		// Résolution de l'interlocuteur pour les messages privés
		if item.Conversation.Type == variables.ConversationTypeDirect {
			foundOther := false
			participantsStringList, errParticipants := redis.ConvParticipants.SMembers(ctx, item.Conversation.ID)
			if errParticipants == nil {
				for _, participantStr := range participantsStringList {
					if participantStr != callerIDString {
						if otherParticipantID := pkg.ParseInt64(participantStr); otherParticipantID != 0 {
							foundOther = true
							if otherUserLite, errLite := cache_service.GetUserLite(ctx, otherParticipantID); errLite == nil {
								displayTitle = otherUserLite.Username
							} else {
								displayTitle = message_models.DeletedUserUsername
							}
							isUserOnline = cache_service.IsUserOnline(ctx, otherParticipantID)
							break
						}
					}
				}
			}
			if !foundOther && displayTitle == "" {
				displayTitle = message_models.DeletedUserUsername
			}
		}

		finalInboxView = append(finalInboxView, conversation_models.InboxConversationView{
			ConversationID: item.Conversation.ID,
			Type:           item.Conversation.Type,
			Title:          displayTitle,
			Description:    item.Conversation.Description,
			AvatarID:       item.Conversation.AvatarID,
			LastMessageID:  item.Conversation.LastMessageID,
			Role:           item.Member.Role,
			Settings:       service.ToDomainMemberSettings(item.Member.Settings),
			ExternalLink:   item.Conversation.ExternalLink,
			UnreadCount:    item.Member.UnreadCount,
			Avatars:        conversationAvatars,
			IsOnline:       isUserOnline,
		})
	}

	// Renvoie un tableau vide plutôt que 'null' en JSON si pas de conversation
	if finalInboxView == nil {
		finalInboxView = make([]conversation_models.InboxConversationView, 0)
	}

	return conversation_models.GetUserInboxOutput{
		Conversations: finalInboxView,
	}, nil
}
