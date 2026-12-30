package conversation_service

import (
	"context"
	"net/http"
	"slices"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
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
		input.Limit = member_models.GetConversationMembersDefaultLimit
	}

	// ── ÉTAPE 1 & 2 (L1 PIPELINE) : LECTURE SIMULTANÉE MEMBRE APPELANT + CONVERSATION (1 RTT) ──
	callerMember, callerOK, conversationPayload, convOK := object_cache_service.GetMemberAndConversationL1(ctx, input.ConversationID, callerID)

	// Vérification d'appartenance STRICTEMENT prioritaire (sécurité & précédence 403/404)
	if callerOK {
		if callerMember.Role < variables.MemberRoleNormal {
			return member_models.GetConversationMembersOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : vous êtes banni ou ne faites plus partie de cette conversation.", nil)
		}
	} else {
		var errMembership error
		callerMember, errMembership = security_service.LeftMemberSkipL1(ctx, input.ConversationID, callerID)
		if errMembership != nil {
			// Error already wrapped by security_service.LeftMemberSkipL1; propagate it without wrapping again.
			return member_models.GetConversationMembersOutput{}, errMembership
		}
	}

	// ── ÉTAPE 2 (FALLBACK SI MISS L1) & ÉTAPE 3 (PARTICIPANTS) ─────────────
	var (
		allParticipantIDs []int64
		errParticipants   error
		errConvFallback   error
	)

	if !convOK {
		var wgMeta sync.WaitGroup
		wgMeta.Add(1)
		go func() {
			defer wgMeta.Done()
			conversationPayload, errConvFallback = loadConversationFallbackForMembers(ctx, input.ConversationID)
		}()
		allParticipantIDs, errParticipants = loadConversationParticipantIDs(ctx, input.ConversationID)
		wgMeta.Wait()

		// Précédence exacte des erreurs : 404/500 conversation avant toute erreur participants.
		if errConvFallback != nil {
			return member_models.GetConversationMembersOutput{}, errConvFallback
		}
	} else {
		allParticipantIDs, errParticipants = loadConversationParticipantIDs(ctx, input.ConversationID)
	}

	if errParticipants != nil {
		// Error already wrapped by postgres.FuncGetConversationParticipantIDs; propagate it without wrapping again.
		return member_models.GetConversationMembersOutput{}, errParticipants
	}

	// Tri (Sort) indispensable car un Set Redis n'est pas ordonné.
	// Sans ça, la pagination (Offset/Limit) serait chaotique entre deux appels du client.
	slices.Sort(allParticipantIDs)

	// Application de la pagination (Slice bounds en RAM - Exécution ultra-rapide)
	totalMembers := int64(len(allParticipantIDs))
	if input.Offset >= totalMembers {
		return member_models.GetConversationMembersOutput{
			ConversationID: input.ConversationID,
			Members:        []member_models.ConversationMemberSummaryDTO{}, // Fin de liste
		}, nil
	}

	endIndex := input.Offset + input.Limit
	if endIndex > totalMembers {
		endIndex = totalMembers
	}
	paginatedParticipantIDs := allParticipantIDs[input.Offset:endIndex]
	pageLen := len(paginatedParticipantIDs)

	// ── ÉTAPE 4 : HYDRATATION BATCHÉE & PARALLÉLISÉE (MEMBRES || IDENTITÉS || PRÉSENCE) ──
	resolvedMembers := make([]member_models.MemberPayload, pageLen)
	memberFetchIDs := make([]int64, 0, pageLen)
	memberFetchOrigIdx := make([]int, 0, pageLen)

	for i, uid := range paginatedParticipantIDs {
		if uid == callerID && callerMember.ID != 0 {
			// Réutilise le membre appelant déjà chargé et validé à l'étape 1.
			resolvedMembers[i] = callerMember
			continue
		}
		memberFetchIDs = append(memberFetchIDs, uid)
		memberFetchOrigIdx = append(memberFetchOrigIdx, i)
	}

	var (
		identities      []cache_service.UserIdentity
		identitiesFound []bool
		onlineFlags     []bool
		wgHydrate       sync.WaitGroup
	)

	wgHydrate.Add(2)
	go func() {
		defer wgHydrate.Done()
		identities, identitiesFound = cache_service.GetUsersIdentitySlice(ctx, paginatedParticipantIDs)
	}()
	go func() {
		defer wgHydrate.Done()
		onlineFlags = cache_service.AreUsersOnlineSlice(ctx, paginatedParticipantIDs)
	}()

	if len(memberFetchIDs) > 0 {
		hydrateMembersBatchCascade(ctx, input.ConversationID, memberFetchIDs, memberFetchOrigIdx, resolvedMembers)
	}

	wgHydrate.Wait()

	// ── ÉTAPE 5 : ASSEMBLAGE DES DTO SPÉCIALISÉS (ZÉRO FUITE PRIVÉE, NL-11) ──
	hydratedMembersView := make([]member_models.ConversationMemberSummaryDTO, 0, pageLen)
	isCommunity := conversationPayload.Type == variables.ConversationTypeCommunityPriv || conversationPayload.Type == variables.ConversationTypeCommunityPub

	var (
		avatarReqs     []media_service.AvatarMediaRequest
		avatarViewIdxs []int
	)

	for i, participantUserID := range paginatedParticipantIDs {
		memberPayload := resolvedMembers[i]

		// Exclusion des participants ayant quitté ou ayant été bannis
		if memberPayload.ID == 0 || memberPayload.Role < variables.MemberRoleNormal {
			continue
		}

		// DTO spécialisé : n'expose JAMAIS settings (pinned, is_muted), unread_count ni last_read_message_id d'un autre membre.
		memberSummary := member_models.ConversationMemberSummaryDTO{
			MemberID:       memberPayload.ID,
			ConversationID: memberPayload.ConversationID,
			UserID:         memberPayload.UserID,
			Role:           memberPayload.Role,
			JoinedAt:       memberPayload.JoinedAt,
			IsOnline:       i < len(onlineFlags) && onlineFlags[i],
		}

		if i < len(identitiesFound) && identitiesFound[i] {
			ident := identities[i]
			memberSummary.Username = ident.Username

			if isCommunity {
				memberSummary.AvatarCommunityID = ident.ProfilePictureID
			} else if ident.ProfilePictureID > 0 {
				avatarReqs = append(avatarReqs, media_service.AvatarMediaRequest{
					MediaID:  ident.ProfilePictureID,
					AuthorID: participantUserID,
				})
				avatarViewIdxs = append(avatarViewIdxs, len(hydratedMembersView))
			}
		}

		hydratedMembersView = append(hydratedMembersView, memberSummary)
	}

	if len(avatarReqs) > 0 {
		avatarViews, avatarErrs := media_service.GenerateAvatarViewsBatch(ctx, avatarReqs, callerID)
		for k, viewIdx := range avatarViewIdxs {
			if k < len(avatarErrs) && avatarErrs[k] == nil {
				hydratedMembersView[viewIdx].Avatar = avatarViews[k]
			}
		}
	}

	convRevs := cache_service.GetConvDomainRevisionsCascade(ctx, input.ConversationID)
	return member_models.GetConversationMembersOutput{
		ConversationID: input.ConversationID,
		ConvMembersRev: convRevs.ConvMembersRev,
		Members:        hydratedMembersView,
	}, nil
}

func loadConversationFallbackForMembers(ctx context.Context, conversationID int64) (conversation_models.ConversationPayload, error) {
	conversationPayload, errMongoConv := mongo.MongoGetConversation(ctx, conversationID)
	if errMongoConv != nil {
		numan_log.Warn(ctx).Err(errMongoConv).Dep(numan_log.DepMongo).ConversationID(conversationID).Msg("conversation_members_mongo_fallback_failed")
	}
	if conversationPayload.ID != 0 {
		return conversationPayload, nil
	}

	conversationPayload, errPg := postgres.FuncGetConversation(ctx, conversationID)
	if errPg != nil {
		if appErr, ok := numan_error.AsAppError(errPg); ok && appErr.HTTPStatus >= http.StatusInternalServerError {
			// Error already wrapped by postgres.FuncGetConversation; propagate it without wrapping again.
			return conversation_models.ConversationPayload{}, errPg
		}
		return conversation_models.ConversationPayload{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Conversation introuvable.", nil)
	}
	if conversationPayload.ID == 0 {
		return conversation_models.ConversationPayload{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Conversation introuvable.", nil)
	}
	return conversationPayload, nil
}

func loadConversationParticipantIDs(ctx context.Context, conversationID int64) ([]int64, error) {
	cachedParticipantsList, errRedisMembers := redis.ConvParticipants.SMembers(ctx, conversationID)
	if errRedisMembers == nil && len(cachedParticipantsList) > 0 {
		return pkg.ParseInt64List(cachedParticipantsList), nil
	}

	allParticipantIDs, errPgParticipants := postgres.FuncGetConversationParticipantIDs(ctx, conversationID)
	if errPgParticipants != nil {
		return nil, errPgParticipants
	}

	// Auto-guérison L1 du set de distribution en 1 seul RTT variadique (SADD key id1 id2 ...)
	if len(allParticipantIDs) > 0 {
		membersAny := make([]any, len(allParticipantIDs))
		for i, pID := range allParticipantIDs {
			membersAny[i] = pID
		}
		if errAdd := redis.ConvParticipants.SAdd(ctx, conversationID, membersAny...); errAdd != nil {
			numan_log.Warn(ctx).Err(errAdd).Dep(numan_log.DepRedis).ConversationID(conversationID).Msg("conversation_participants_cache_rehydrate_failed")
		}
	}

	return allParticipantIDs, nil
}

func hydrateMembersBatchCascade(
	ctx context.Context,
	conversationID int64,
	fetchIDs []int64,
	origIndices []int,
	resolved []member_models.MemberPayload,
) {
	// 1. L1 Object Cache Batch (1 RTT MGET)
	cachedMembers, memberFound, _ := object_cache_service.GetMembersFromObjectCacheBatch(ctx, conversationID, fetchIDs)

	var (
		l1MissedIDs     []int64
		l1MissedOrigIdx []int
	)
	for j, uid := range fetchIDs {
		if j < len(memberFound) && memberFound[j] && cachedMembers[j].ID != 0 {
			resolved[origIndices[j]] = cachedMembers[j]
			continue
		}
		l1MissedIDs = append(l1MissedIDs, uid)
		l1MissedOrigIdx = append(l1MissedOrigIdx, origIndices[j])
	}
	if len(l1MissedIDs) == 0 {
		return
	}

	var (
		toCacheL1   []member_models.MemberPayload
		toEnqueueL2 []member_models.MemberPayload
		l2MissedIDs []int64
		l2MissedIdx []int
	)

	// 2. L2 MongoDB Batch (1 RTT $in + 1 RTT agrégat Smart Re-Count si nécessaire)
	mongoMembers, errMongo := mongo.MongoLoadMembersByIDsBatch(ctx, conversationID, l1MissedIDs)
	if errMongo == nil && len(mongoMembers) > 0 {
		toCacheL1 = make([]member_models.MemberPayload, 0, len(mongoMembers))
		for j, uid := range l1MissedIDs {
			if m, ok := mongoMembers[uid]; ok && m.ID != 0 {
				resolved[l1MissedOrigIdx[j]] = m
				toCacheL1 = append(toCacheL1, m)
			} else {
				l2MissedIDs = append(l2MissedIDs, uid)
				l2MissedIdx = append(l2MissedIdx, l1MissedOrigIdx[j])
			}
		}
	} else {
		l2MissedIDs = l1MissedIDs
		l2MissedIdx = l1MissedOrigIdx
	}

	// 3. L3 PostgreSQL Batch (1 seule requête ANY($2) avec sémantique unread_count identique)
	if len(l2MissedIDs) > 0 {
		pgMembers, errPg := postgres.FuncLoadMembersByIDsBatch(ctx, conversationID, l2MissedIDs)
		if errPg != nil {
			numan_log.Warn(ctx).Err(errPg).Dep(numan_log.DepPostgres).ConversationID(conversationID).Msg("member_postgres_fallback_failed")
		} else if len(pgMembers) > 0 {
			if toCacheL1 == nil {
				toCacheL1 = make([]member_models.MemberPayload, 0, len(pgMembers))
			}
			toEnqueueL2 = make([]member_models.MemberPayload, 0, len(pgMembers))
			for j, uid := range l2MissedIDs {
				if m, ok := pgMembers[uid]; ok && m.ID != 0 {
					resolved[l2MissedIdx[j]] = m
					toCacheL1 = append(toCacheL1, m)
					toEnqueueL2 = append(toEnqueueL2, m)
				}
			}
		}
	}

	// 4. Auto-guérison asynchrone batchée (1 seule goroutine + 1-2 pipelines Redis)
	if len(toCacheL1) > 0 || len(toEnqueueL2) > 0 {
		go func(l1Batch, l2Batch []member_models.MemberPayload) {
			bgContext := numan_log.DetachContext(ctx)
			if len(l1Batch) > 0 {
				if errSet := object_cache_service.SetMembersInObjectCache(bgContext, l1Batch...); errSet != nil {
					numan_log.Warn(bgContext).Err(errSet).Dep(numan_log.DepRedis).ConversationID(conversationID).Action(numan_log.ActionHydrate).Msg("member_cache_rehydrate_batch_failed")
				}
			}
			if len(l2Batch) > 0 {
				enqueueItems := make([]redis.EnqueueItem, len(l2Batch))
				for i, m := range l2Batch {
					enqueueItems[i] = redis.EnqueueItem{
						ID:           m.ID,
						PartitionKey: m.ConversationID,
						Entity:       redis.EntityMembers,
						Action:       redis.ActionUpdate,
						Data:         m,
						Target:       redis.TargetMongo,
					}
				}
				if errQueue := redis.EnqueueDBBatch(bgContext, enqueueItems); errQueue != nil {
					numan_log.Warn(bgContext).Err(errQueue).Dep(numan_log.DepRedis).ConversationID(conversationID).Action(numan_log.ActionSync).Msg("member_mongo_rehydrate_batch_enqueue_failed")
				}
			}
		}(toCacheL1, toEnqueueL2)
	}
}
