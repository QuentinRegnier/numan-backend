package conversation_service

import (
	"context"
	"net/http"
	"sort"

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
			numan_log.Warn(ctx).Err(errMongoConv).Int64("conv_id", input.ConversationID).Msg("Échec fallback MongoDB pour conversation lors du chargement des membres")
		}
		if conversationPayload.ID == 0 {
			var errPg error
			conversationPayload, errPg = postgres.FuncGetConversation(ctx, input.ConversationID)
			if errPg != nil {
				numan_log.Warn(ctx).Err(errPg).Int64("conv_id", input.ConversationID).Msg("Échec fallback Postgres pour conversation")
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
			numan_log.Error(ctx).Err(errPgParticipants).Int64("conv_id", input.ConversationID).Msg("Erreur L3 lors du chargement des participants")
			// Error already wrapped by postgres.FuncGetConversationParticipantIDs; propagate it without wrapping again.
			return member_models.GetConversationMembersOutput{}, errPgParticipants
		}
		// Auto-guérison L1 du set de distribution
		for _, pID := range allParticipantIDs {
			if errAdd := redis.ConvParticipants.SAdd(ctx, input.ConversationID, pID); errAdd != nil {
				numan_log.Warn(ctx).Err(errAdd).Int64("conv_id", input.ConversationID).Int64("user_id", pID).Msg("Échec d'auto-guérison L1 du participant dans ConvParticipants")
			}
		}
	}

	// Tri (Sort) indispensable car un Set Redis n'est pas ordonné.
	// Sans ça, la pagination (Offset/Limit) serait chaotique entre deux appels du client.
	sort.Slice(allParticipantIDs, func(i, j int) bool {
		return allParticipantIDs[i] < allParticipantIDs[j]
	})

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

	// ── ÉTAPE 4 : HYDRATATION DU SOUS-ENSEMBLE PAGINÉ ───────────────────
	hydratedMembersView := make([]member_models.MemberView, 0, len(paginatedParticipantIDs))

	for _, participantUserID := range paginatedParticipantIDs {
		memberPayload, errCacheMember := object_cache_service.GetMemberFromObjectCache(ctx, input.ConversationID, participantUserID)

		if errCacheMember != nil || memberPayload.ID == 0 {
			var errMongo error
			memberPayload, errMongo = mongo.MongoGetMember(ctx, input.ConversationID, participantUserID)
			if errMongo == nil && memberPayload.ID != 0 {
				go func(m member_models.MemberPayload) {
					bgContext := context.Background()
					if errSet := object_cache_service.SetMemberInObjectCache(bgContext, m); errSet != nil {
						numan_log.Warn(bgContext).Err(errSet).Int64("conv_id", m.ConversationID).Int64("user_id", m.UserID).Msg("Échec d'auto-guérison L1 du membre depuis L2")
					}
				}(memberPayload)
			} else {
				var errPg error
				memberPayload, errPg = postgres.FuncGetMember(ctx, input.ConversationID, participantUserID)
				if errPg != nil {
					numan_log.Warn(ctx).Err(errPg).Int64("user_id", participantUserID).Msg("Échec fallback Postgres pour membre")
					continue
				}
				if memberPayload.ID != 0 {
					go func(m member_models.MemberPayload) {
						bgContext := context.Background()
						if errSet := object_cache_service.SetMemberInObjectCache(bgContext, m); errSet != nil {
							numan_log.Warn(bgContext).Err(errSet).Int64("conv_id", m.ConversationID).Int64("user_id", m.UserID).Msg("Échec d'auto-guérison L1 du membre depuis L3")
						}
						if errQueue := redis.EnqueueDB(bgContext, m.ID, m.ConversationID, redis.EntityMembers, redis.ActionUpdate, m, redis.TargetMongo); errQueue != nil {
							numan_log.Warn(bgContext).Err(errQueue).Int64("conv_id", m.ConversationID).Int64("member_id", m.ID).Msg("Échec d'auto-guérison L3->L2 du membre")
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
			IsOnline:      cache_service.IsUserOnline(ctx, participantUserID),
		}

		if userLiteData, errLite := cache_service.GetUserLite(ctx, participantUserID); errLite == nil {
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
