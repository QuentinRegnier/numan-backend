package member_service

import (
	"context"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : LISTE DES DEMANDES D'ADHÉSION EN ATTENTE
// ############################################################################

// GetCommunityRequests récupère les candidatures en attente d'approbation.
func GetCommunityRequests(ctx context.Context, callerID int64, input member_models.GetCommunityRequestsInput) (member_models.GetCommunityRequestsOutput, error) {
	if callerID <= 0 {
		return member_models.GetCommunityRequestsOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return member_models.GetCommunityRequestsOutput{}, err
	}
	if input.Limit == 0 {
		input.Limit = 20
	}

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS ZERO-TRUST ────────────────────────────────

	callerMemberPayload, errSecurity := security_service.LeftMemberRoleCheck(ctx, input.ConversationID, callerID)
	if errSecurity != nil {
		// Error already wrapped by security_service.LeftMemberRoleCheck; propagate it without wrapping again.
		return member_models.GetCommunityRequestsOutput{}, errSecurity
	}

	if callerMemberPayload.Role < variables.MemberRoleAdmin {
		return member_models.GetCommunityRequestsOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Vous devez être administrateur pour consulter les demandes d'adhésion.", nil)
	}

	// ── ÉTAPE 2 : RÉCUPÉRATION DES MEMBRES EN ATTENTE (CASCADE L2 -> L3) ────

	var pendingMembersPayloads []member_models.MemberPayload

	// TENTATIVE L2 (Warm Storage MongoDB)
	membersFromMongo, errMongo := mongo.MongoLoadMembersByRolePaginatedContext(ctx, input.ConversationID, variables.MemberRolePending, input.Limit, input.Offset)
	if errMongo == nil && len(membersFromMongo) > 0 {
		pendingMembersPayloads = membersFromMongo
	} else {
		// FALLBACK L3 (Cold Storage PostgreSQL)
		membersFromPostgres, errPg := postgres.FuncLoadMembersByRolePaginated(ctx, input.ConversationID, variables.MemberRolePending, input.Limit, input.Offset)
		if errPg != nil {
			// Error already wrapped by postgres.FuncLoadMembersByRolePaginated; propagate it without wrapping again.
			return member_models.GetCommunityRequestsOutput{}, errPg
		}

		pendingMembersPayloads = membersFromPostgres

		// AUTO-GUÉRISON L3 -> L2 (1 goroutine / batch EnqueueDBBatch)
		if len(pendingMembersPayloads) > 0 {
			items := make([]redis.EnqueueItem, len(pendingMembersPayloads))
			for i, m := range pendingMembersPayloads {
				items[i] = redis.EnqueueItem{
					ID:           m.ID,
					PartitionKey: m.ConversationID,
					Entity:       redis.EntityMembers,
					Action:       redis.ActionUpdate,
					Data:         m,
					Target:       redis.TargetMongo,
				}
			}
			go func(convID int64, batch []redis.EnqueueItem) {
				bgCtx := numan_log.DetachContext(ctx)
				if errSync := redis.EnqueueDBBatch(bgCtx, batch); errSync != nil {
					numan_log.Warn(bgCtx).Err(errSync).Dep(numan_log.DepRedis).ConversationID(convID).Count(len(batch)).Action(numan_log.ActionSync).Msg("pending_members_mongo_rehydrate_enqueue_failed")
				}
			}(input.ConversationID, items)
		}
	}

	// ── ÉTAPE 3 : HYDRATATION MASSIVE VIA SPEED CACHE (BATCH L1 + PARALLÈLE) ─
	userRequestsViews := make([]auth_models.UserLiteView, 0, len(pendingMembersPayloads))
	if len(pendingMembersPayloads) > 0 {
		userIDs := make([]int64, len(pendingMembersPayloads))
		for i, p := range pendingMembersPayloads {
			userIDs[i] = p.UserID
		}
		var (
			usersData   []lite_models.UserLiteRequest
			usersFound  []bool
			onlineFlags []bool
			wgHydrate   sync.WaitGroup
		)
		wgHydrate.Add(2)
		go func() {
			defer wgHydrate.Done()
			usersData, usersFound = cache_service.GetUsersLiteSlice(ctx, userIDs)
		}()
		go func() {
			defer wgHydrate.Done()
			onlineFlags = cache_service.AreUsersOnlineSlice(ctx, userIDs)
		}()
		wgHydrate.Wait()

		avatarReqs := make([]media_service.AvatarMediaRequest, 0, len(pendingMembersPayloads))
		avatarIdx := make([]int, len(pendingMembersPayloads))
		for i := range pendingMembersPayloads {
			avatarIdx[i] = -1
			if usersFound[i] && usersData[i].ProfilePictureID > 0 {
				avatarIdx[i] = len(avatarReqs)
				avatarReqs = append(avatarReqs, media_service.AvatarMediaRequest{
					MediaID:  usersData[i].ProfilePictureID,
					AuthorID: usersData[i].ID,
				})
			}
		}

		var avatarViews []media_models.MediaView
		var avatarErrs []error
		if len(avatarReqs) > 0 {
			avatarViews, avatarErrs = media_service.GenerateAvatarViewsBatch(ctx, avatarReqs, callerID)
		}

		for i := range pendingMembersPayloads {
			if !usersFound[i] {
				continue
			}
			var userAvatarView media_models.MediaView
			if idx := avatarIdx[i]; idx >= 0 && avatarErrs[idx] == nil {
				userAvatarView = avatarViews[idx]
			}
			userRequestsViews = append(userRequestsViews, auth_models.UserLiteView{
				User:     usersData[i],
				Avatar:   userAvatarView,
				IsOnline: onlineFlags[i],
			})
		}
	}

	return member_models.GetCommunityRequestsOutput{
		Requests: userRequestsViews,
	}, nil
}
