package conversation_service

import (
	"context"
	"net/http"
	"slices"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : RÉCUPÉRATION DU ROSTER DES MEMBRES PAR CONVERSATION
// ############################################################################

// GetConversationMembers extrait les membres d'une conversation avec pagination,
// vérifie les droits d'accès et hydrate les profils avec auto-guérison.
func GetConversationMembers(ctx context.Context, callerID int64, input member_models.GetConversationMembersInput) (member_models.GetConversationMembersOutput, error) {
	if callerID <= 0 {
		return member_models.GetConversationMembersOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return member_models.GetConversationMembersOutput{}, err
	}
	if input.Limit == 0 {
		input.Limit = 50
	}

	// ── ÉTAPE 1 : VÉRIFICATION D'APPARTENANCE (SÉCURITÉ) ──────────────────
	if _, errMembership := security_service.LeftMember(ctx, input.ConversationID, callerID); errMembership != nil {
		// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
		return member_models.GetConversationMembersOutput{}, errMembership
	}

	// ── ÉTAPE 2 : IDENTIFICATION DU TYPE DE CONVERSATION ───────────────────
	conversationPayload, errConv := object_cache_service.GetConversationFromObjectCache(ctx, input.ConversationID)
	if errConv != nil || conversationPayload.ID == 0 {
		var errMongoConv error
		conversationPayload, errMongoConv = mongo.MongoGetConversation(ctx, input.ConversationID)
		if errMongoConv != nil {
			numan_log.Warn(ctx).Err(errMongoConv).Dep(numan_log.DepMongo).ConversationID(input.ConversationID).Msg("conversation_members_mongo_fallback_failed")
		}
		if conversationPayload.ID == 0 {
			var errPg error
			conversationPayload, errPg = postgres.FuncGetConversation(ctx, input.ConversationID)
			if errPg != nil {
				if appErr, ok := numan_error.AsAppError(errPg); ok && appErr.HTTPStatus >= http.StatusInternalServerError {
					// Error already wrapped by postgres.FuncGetConversation; propagate it without wrapping again.
					return member_models.GetConversationMembersOutput{}, errPg
				}
				return member_models.GetConversationMembersOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Conversation introuvable.", nil)
			}
			if conversationPayload.ID == 0 {
				return member_models.GetConversationMembersOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Conversation introuvable.", nil)
			}
		}
	}

	// ── ÉTAPE 3 : RÉCUPÉRATION ET PAGINATION DES IDENTIFIANTS EN RAM (L1) ──
	var allParticipantIDs []int64
	cachedParticipantsList, errRedisMembers := redis.ConvParticipants.SMembers(ctx, input.ConversationID)

	if errRedisMembers == nil && len(cachedParticipantsList) > 0 {
		allParticipantIDs = pkg.ParseInt64List(cachedParticipantsList)
	} else {
		var errPgParticipants error
		allParticipantIDs, errPgParticipants = postgres.FuncGetConversationParticipantIDs(ctx, input.ConversationID)
		if errPgParticipants != nil {
			// Error already wrapped by postgres.FuncGetConversationParticipantIDs; propagate it without wrapping again.
			return member_models.GetConversationMembersOutput{}, errPgParticipants
		}
		// Auto-guérison L1 du set de distribution
		for _, pID := range allParticipantIDs {
			if errAdd := redis.ConvParticipants.SAdd(ctx, input.ConversationID, pID); errAdd != nil {
				numan_log.Warn(ctx).Err(errAdd).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(pID).Msg("conversation_participants_cache_rehydrate_failed")
			}
		}
	}

	// Tri (Sort) indispensable car un Set Redis n'est pas ordonné.
	// Sans ça, la pagination (Offset/Limit) serait chaotique entre deux appels du client.
	slices.Sort(allParticipantIDs)

	// Application de la pagination (Slice bounds en RAM - Exécution ultra-rapide)
	totalMembers := int64(len(allParticipantIDs))
	if input.Offset >= totalMembers {
		return member_models.GetConversationMembersOutput{
			ConversationID: input.ConversationID,
			Members:        []member_models.MemberView{}, // Fin de liste
		}, nil
	}

	endIndex := input.Offset + input.Limit
	if endIndex > totalMembers {
		endIndex = totalMembers
	}
	paginatedParticipantIDs := allParticipantIDs[input.Offset:endIndex]

	// ── ÉTAPE 4 : HYDRATATION DU SOUS-ENSEMBLE PAGINÉ (BATCH L1) ───────────
	hydratedMembersView := make([]member_models.MemberView, 0, len(paginatedParticipantIDs))

	cachedMembers, memberFound, _ := object_cache_service.GetMembersFromObjectCacheBatch(ctx, input.ConversationID, paginatedParticipantIDs)
	usersLiteBatch, usersLiteFound := cache_service.GetUsersLiteSlice(ctx, paginatedParticipantIDs)
	onlineFlags := cache_service.AreUsersOnlineSlice(ctx, paginatedParticipantIDs)

	for i, participantUserID := range paginatedParticipantIDs {
		var memberPayload member_models.MemberPayload
		if i < len(memberFound) && memberFound[i] {
			memberPayload = cachedMembers[i]
		}

		if memberPayload.ID == 0 {
			var errMongo error
			memberPayload, errMongo = mongo.MongoGetMember(ctx, input.ConversationID, participantUserID)
			if errMongo == nil && memberPayload.ID != 0 {
				go func(m member_models.MemberPayload) {
					bgContext := numan_log.DetachContext(ctx)
					if errSet := object_cache_service.SetMemberInObjectCache(bgContext, m); errSet != nil {
						numan_log.Warn(bgContext).Err(errSet).Dep(numan_log.DepRedis).ConversationID(m.ConversationID).TargetUserID(m.UserID).Action(numan_log.ActionHydrate).Msg("member_cache_rehydrate_from_mongo_failed")
					}
				}(memberPayload)
			} else {
				var errPg error
				memberPayload, errPg = postgres.FuncGetMember(ctx, input.ConversationID, participantUserID)
				if errPg != nil {
					numan_log.Warn(ctx).Err(errPg).Dep(numan_log.DepPostgres).ConversationID(input.ConversationID).TargetUserID(participantUserID).Msg("member_postgres_fallback_failed")
					continue
				}
				if memberPayload.ID != 0 {
					go func(m member_models.MemberPayload) {
						bgContext := numan_log.DetachContext(ctx)
						if errSet := object_cache_service.SetMemberInObjectCache(bgContext, m); errSet != nil {
							numan_log.Warn(bgContext).Err(errSet).Dep(numan_log.DepRedis).ConversationID(m.ConversationID).TargetUserID(m.UserID).Action(numan_log.ActionHydrate).Msg("member_cache_rehydrate_from_postgres_failed")
						}
						if errQueue := redis.EnqueueDB(bgContext, m.ID, m.ConversationID, redis.EntityMembers, redis.ActionUpdate, m, redis.TargetMongo); errQueue != nil {
							numan_log.Warn(bgContext).Err(errQueue).Dep(numan_log.DepRedis).Entity(string(redis.EntityMembers), m.ID).ConversationID(m.ConversationID).TargetUserID(m.UserID).Action(numan_log.ActionSync).Msg("member_mongo_rehydrate_enqueue_failed")
						}
					}(memberPayload)
				}
			}
		}

		// Exclusion des participants ayant quitté ou ayant été bannis
		if memberPayload.ID == 0 || memberPayload.Role < variables.MemberRoleNormal {
			continue
		}

		memberView := member_models.MemberView{
			MemberPayload: memberPayload,
			IsOnline:      onlineFlags[i],
		}

		if usersLiteFound[i] {
			userLiteData := usersLiteBatch[i]
			memberView.Username = userLiteData.Username

			if conversationPayload.Type == variables.ConversationTypeCommunityPriv || conversationPayload.Type == variables.ConversationTypeCommunityPub {
				memberView.AvatarCommunityID = userLiteData.ProfilePictureID
			} else if userLiteData.ProfilePictureID > 0 {
				if avatarView, errMedia := media_service.GenerateMediaViewCascade(ctx, userLiteData.ProfilePictureID, participantUserID, 0, callerID); errMedia == nil {
					memberView.Avatar = avatarView
				}
			}
		}

		hydratedMembersView = append(hydratedMembersView, memberView)
	}

	return member_models.GetConversationMembersOutput{
		ConversationID: input.ConversationID,
		Members:        hydratedMembersView,
	}, nil
}
