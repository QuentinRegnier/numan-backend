package conversation_service

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : CRÉATION DE CONVERSATION (MP OU GROUPE)
// ############################################################################

// CreateConversation valide les règles d'intégrité, instancie la conversation
// et initialise ses participants en base et en cache.
func CreateConversation(ctx context.Context, callerID int64, input conversation_models.CreateConversationInput) (conversation_models.CreateConversationOutput, error) {
	if callerID <= 0 {
		return conversation_models.CreateConversationOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return conversation_models.CreateConversationOutput{}, err
	}

	// ── ÉTAPE 1 : VALIDATIONS MÉTIER PRÉLIMINAIRES ─────────────────────────
	if input.Type == variables.ConversationTypeCommunityPriv || input.Type == variables.ConversationTypeCommunityPub {
		return conversation_models.CreateConversationOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "La création de communautés requiert le point d'entrée dédié.", nil)
	}

	if input.Type == variables.ConversationTypeDirect && len(input.ParticipantIDs) != 1 {
		return conversation_models.CreateConversationOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Un message privé doit comporter exactement un participant cible.", nil)
	}

	if input.Type == variables.ConversationTypeGroup && pkg.CleanStr(input.Title) == "" {
		return conversation_models.CreateConversationOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Un groupe requiert obligatoirement un titre valide.", nil)
	}

	// ── ÉTAPE 2 : CONTRÔLE DE CONFIDENTIALITÉ DES MESSAGES PRIVÉS ──────────
	if input.Type == variables.ConversationTypeDirect {
		targetUserID := input.ParticipantIDs[0]
		if targetUserID == callerID {
			return conversation_models.CreateConversationOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Création de conversation avec soi-même interdite.", nil)
		}

		targetUserLite, errLite := cache_service.GetUserLite(ctx, targetUserID)
		if errLite != nil {
			if appErr, ok := numan_error.AsAppError(errLite); ok && appErr.HTTPStatus >= http.StatusInternalServerError {
				// Error already wrapped by cache_service.GetUserLite; propagate it without wrapping again.
				return conversation_models.CreateConversationOutput{}, errLite
			}
			return conversation_models.CreateConversationOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Utilisateur cible introuvable.", nil)
		}
		if targetUserLite.ID == 0 {
			return conversation_models.CreateConversationOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Utilisateur cible introuvable.", nil)
		}

		relationState := cache_service.RelationValue(ctx, callerID, targetUserID)
		if relationState == -1 {
			return conversation_models.CreateConversationOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Action impossible : utilisateur bloqué.", nil)
		}

		canInitiateDirectMessage := false
		switch targetUserLite.ConversationPermission {
		case 0:
			canInitiateDirectMessage = true
		case 1:
			canInitiateDirectMessage = relationState >= variables.RelationStateFollow
		case 2:
			canInitiateDirectMessage = relationState == variables.RelationStateFriend
		}

		if !canInitiateDirectMessage {
			return conversation_models.CreateConversationOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Cet utilisateur refuse la réception de messages privés.", nil)
		}
	}

	// ── ÉTAPE 3 : INITIALISATION DE L'ENTITÉ CONVERSATION ───────────────────
	currentTime := domain.NowTime()
	conversationID := pkg.GenerateID()

	cleanedTitle := ""
	if input.Type == variables.ConversationTypeGroup {
		cleanedTitle = pkg.CleanStr(input.Title)
	}

	conversationSettings := input.Settings
	if conversationSettings == (conversation_models.ConversationSettings{}) {
		conversationSettings = conversation_models.DefaultConversationSettings(input.Type)
	}

	conversationPayload := conversation_models.ConversationPayload{
		ID:           conversationID,
		Type:         input.Type,
		Title:        cleanedTitle,
		Description:  "",
		AvatarID:     0,
		State:        0,
		Settings:     conversationSettings,
		ExternalLink: models.ExternalLinks{},
		CreatedAt:    domain.TimeToMillis(currentTime),
		UpdatedAt:    domain.TimeToMillis(currentTime),
	}

	if err := conversationPayload.Validate(); err != nil {
		// Error already wrapped by conversationPayload.Validate; propagate it without wrapping again.
		return conversation_models.CreateConversationOutput{}, err
	}

	output := conversation_models.CreateConversationOutput{
		ConversationID: conversationID,
	}

	// ── ÉTAPE 4 : PEUPLEMENT ET EXPÉDITION DES PARTICIPANTS ─────────────────
	if input.Type == variables.ConversationTypeDirect {
		directMembers := []int64{callerID, input.ParticipantIDs[0]}
		memberPayloads := make([]member_models.MemberPayload, len(directMembers))
		enqueueItems := make([]redis.EnqueueItem, 0, 1+len(directMembers))
		enqueueItems = append(enqueueItems, redis.EnqueueItem{
			ID:           conversationID,
			PartitionKey: conversationID,
			Entity:       redis.EntityConversation,
			Action:       redis.ActionCreate,
			Data:         conversationPayload,
			Target:       redis.TargetAll,
		})

		for i, memberID := range directMembers {
			memberPayload := member_models.MemberPayload{
				ID:                pkg.GenerateID(),
				ConversationID:    conversationID,
				UserID:            memberID,
				Role:              variables.MemberRoleNormal,
				Settings:          member_models.DefaultMemberSettings(conversationPayload.Type),
				JoinedAt:          domain.TimeToMillis(currentTime),
				FrozenMessageID:   0,
				LastReadMessageID: 0,
				UnreadCount:       0,
				CreatedAt:         domain.TimeToMillis(currentTime),
				UpdatedAt:         domain.TimeToMillis(currentTime),
			}

			if err := memberPayload.Validate(); err != nil {
				// Error already wrapped by memberPayload.Validate; propagate it without wrapping again.
				return conversation_models.CreateConversationOutput{}, err
			}
			memberPayloads[i] = memberPayload
			enqueueItems = append(enqueueItems, redis.EnqueueItem{
				ID:           memberPayload.ID,
				PartitionKey: conversationID,
				Entity:       redis.EntityMembers,
				Action:       redis.ActionCreate,
				Data:         memberPayload,
				Target:       redis.TargetAll,
			})
		}

		if errSetObj := object_cache_service.SetConversationAndMembersInObjectCache(ctx, conversationPayload, memberPayloads...); errSetObj != nil {
			numan_log.Warn(ctx).Err(errSetObj).Dep(numan_log.DepRedis).ConversationID(conversationID).Msg("conversation_create_object_cache_set_failed")
		}
		speedMembers := make([]lite_models.MemberLiteRequest, len(memberPayloads))
		for i, memberPayload := range memberPayloads {
			speedMembers[i] = lite_models.MemberLiteRequest{
				ConversationID:    memberPayload.ConversationID,
				UserID:            memberPayload.UserID,
				Role:              memberPayload.Role,
				Settings:          service.ToMemberSettingsLite(memberPayload.Settings),
				FrozenMessageID:   memberPayload.FrozenMessageID,
				LastReadMessageID: memberPayload.LastReadMessageID,
				UnreadCount:       memberPayload.UnreadCount,
				JoinedAt:          memberPayload.JoinedAt,
			}
		}
		if errSpeed := cache_service.AddMembersToSpeedCacheForType(ctx, conversationID, conversationPayload.Type, speedMembers...); errSpeed != nil {
			numan_log.Warn(ctx).Err(errSpeed).Dep(numan_log.DepRedis).ConversationID(conversationID).Msg("direct_conversation_members_speed_cache_add_failed")
		}

		if errEnqueue := redis.EnqueueDBBatch(ctx, enqueueItems); errEnqueue != nil {
			// Error already wrapped by redis.EnqueueDBBatch; propagate it without wrapping again.
			return conversation_models.CreateConversationOutput{}, errEnqueue
		}
		compliance_service.RecordLCENEvent(ctx, callerID, 0, compliance_models.LCENActionCreate, compliance_models.LCENEntityConversation, conversationID)

		if errDist := realtime_service.DistributeToUsers(ctx, variables.NotificationConversationCreated, conversationPayload, directMembers); errDist != nil {
			numan_log.Warn(ctx).Err(errDist).Dep(numan_log.DepWebSocket).ConversationID(conversationID).Msg("direct_conversation_created_ws_distribute_failed")
		}

	} else if input.Type == variables.ConversationTypeGroup {
		ownerPayload := member_models.MemberPayload{
			ID:                pkg.GenerateID(),
			ConversationID:    conversationID,
			UserID:            callerID,
			Role:              variables.MemberRoleOwner,
			Settings:          member_models.DefaultMemberSettings(conversationPayload.Type),
			JoinedAt:          domain.TimeToMillis(currentTime),
			FrozenMessageID:   0,
			LastReadMessageID: 0,
			UnreadCount:       0,
			CreatedAt:         domain.TimeToMillis(currentTime),
			UpdatedAt:         domain.TimeToMillis(currentTime),
		}

		if err := ownerPayload.Validate(); err != nil {
			// Error already wrapped by ownerPayload.Validate; propagate it without wrapping again.
			return conversation_models.CreateConversationOutput{}, err
		}

		if errSetObj := object_cache_service.SetConversationAndMembersInObjectCache(ctx, conversationPayload, ownerPayload); errSetObj != nil {
			numan_log.Warn(ctx).Err(errSetObj).Dep(numan_log.DepRedis).ConversationID(conversationID).Msg("group_create_object_cache_set_failed")
		}
		if errSpeedOwner := cache_service.AddMemberToSpeedCacheForType(ctx, lite_models.MemberLiteRequest{
			ConversationID:    ownerPayload.ConversationID,
			UserID:            ownerPayload.UserID,
			Role:              ownerPayload.Role,
			Settings:          service.ToMemberSettingsLite(ownerPayload.Settings),
			FrozenMessageID:   ownerPayload.FrozenMessageID,
			LastReadMessageID: ownerPayload.LastReadMessageID,
			UnreadCount:       ownerPayload.UnreadCount,
			JoinedAt:          ownerPayload.JoinedAt,
		}, conversationPayload.Type); errSpeedOwner != nil {
			numan_log.Warn(ctx).Err(errSpeedOwner).Dep(numan_log.DepRedis).ConversationID(conversationID).Msg("group_owner_speed_cache_add_failed")
		}

		enqueueItems := []redis.EnqueueItem{
			{
				ID:           conversationID,
				PartitionKey: conversationID,
				Entity:       redis.EntityConversation,
				Action:       redis.ActionCreate,
				Data:         conversationPayload,
				Target:       redis.TargetAll,
			},
			{
				ID:           ownerPayload.ID,
				PartitionKey: conversationID,
				Entity:       redis.EntityMembers,
				Action:       redis.ActionCreate,
				Data:         ownerPayload,
				Target:       redis.TargetAll,
			},
		}
		if errEnqueue := redis.EnqueueDBBatch(ctx, enqueueItems); errEnqueue != nil {
			// Error already wrapped by redis.EnqueueDBBatch; propagate it without wrapping again.
			return conversation_models.CreateConversationOutput{}, errEnqueue
		}
		compliance_service.RecordLCENEvent(ctx, callerID, 0, compliance_models.LCENActionCreate, compliance_models.LCENEntityConversation, conversationID)

		if len(input.ParticipantIDs) > 0 {
			addMembersInput := conversation_models.AddMemberInput{
				ConversationID: conversationID,
				ParticipantIDs: input.ParticipantIDs,
			}
			addMembersOutput, err := addMembersToConversationLoaded(ctx, callerID, ownerPayload, conversationPayload, addMembersInput)
			if err != nil {
				// Error already wrapped by addMembersToConversationLoaded; propagate it without wrapping again.
				return output, err
			}

			output.AddedUserIDs = addMembersOutput.AddedUserIDs
			output.InvitedUserIDs = addMembersOutput.InvitedUserIDs
			output.RejectedUserIDs = addMembersOutput.RejectedUserIDs
			output.MessageIDs = addMembersOutput.MessageIDs
			output.ConversationIDs = addMembersOutput.ConversationIDs
			output.InboxUpdateAt = addMembersOutput.InboxUpdateAt
		}

		if errDist := realtime_service.DistributeToUsers(ctx, variables.NotificationConversationCreated, conversationPayload, []int64{callerID}); errDist != nil {
			numan_log.Warn(ctx).Err(errDist).Dep(numan_log.DepWebSocket).ConversationID(conversationID).Msg("group_conversation_created_ws_distribute_failed")
		}
	}

	// ── ÉTAPE 5 : TOUCH ACTIVITÉ FINALE ─────────────────────────────────────
	if output.InboxUpdateAt == 0 {
		output.InboxUpdateAt = cache_service.TouchInboxActivity(ctx, callerID)
	}

	return output, nil
}
