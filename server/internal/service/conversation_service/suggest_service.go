package conversation_service

import (
	"context"
	"strconv"
	"strings"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : SUGGESTION DE CONTACTS (AUTOCOMPLÉTION & LISTES)
// ############################################################################

// SuggestContacts orchestre la suggestion de membres selon l'intention demandée.
func SuggestContacts(ctx context.Context, callerID int64, input conversation_models.SuggestInput) (conversation_models.SuggestOutput, error) {
	// 1. Validation du payload et de la pagination
	if callerID <= 0 {
		return conversation_models.SuggestOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return conversation_models.SuggestOutput{}, err
	}
	if input.Limit == 0 {
		input.Limit = 20
	}

	// 2. Déduction de l'intention métier
	if input.Intent == "" {
		if input.ConversationID > 0 {
			input.Intent = "group"
		} else {
			input.Intent = "dm"
		}
	}

	// 3. Contrôle sécuritaire strict en amont pour l'ajout à un groupe existant
	if input.ConversationID > 0 && input.Intent == "group" {
		callerMemberPayload, errSecurity := security_service.LeftMember(ctx, input.ConversationID, callerID)
		if errSecurity != nil {
			// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
			return conversation_models.SuggestOutput{}, errSecurity
		}
		if callerMemberPayload.Role < variables.MemberRoleNormal {
			return conversation_models.SuggestOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : vous ne faites pas partie de ce groupe.", nil)
		}
	}

	// 4. Chemin rapide pipeliné pour les recherches textuelles (query != "")
	if input.Query != "" {
		acceptedUsers := suggestContactsWithQuery(ctx, callerID, input)
		return conversation_models.SuggestOutput{Users: hydrateSuggestedUsers(ctx, callerID, acceptedUsers)}, nil
	}

	// 5. Chemin paginé sans query (SpeedAddable — max 3 itérations)
	excludedUserIDsMap := buildExcludedUsersMapNoSecurity(ctx, callerID, input.Intent, input.ConversationID)
	acceptedUsers := make([]lite_models.UserLiteRequest, 0, input.Limit)
	limitInt := int(input.Limit)
	currentOffset := input.Offset
	maxFetchIterations := 3 // Prévention de boucle infinie

	for len(acceptedUsers) < limitInt && maxFetchIterations > 0 {
		fetchBatchLimit := input.Limit * 2
		potentialCandidates := fetchCandidates(ctx, callerID, "", currentOffset, fetchBatchLimit)

		if len(potentialCandidates) == 0 {
			break
		}

		// Filtrage initial hors réseau (callerID + exclusions) avant résolution batchée des relations
		eligible := make([]lite_models.UserLiteRequest, 0, len(potentialCandidates))
		eligibleIDs := make([]int64, 0, len(potentialCandidates))
		for _, targetUserLite := range potentialCandidates {
			if targetUserLite.ID == callerID || excludedUserIDsMap[targetUserLite.ID] {
				continue
			}
			eligible = append(eligible, targetUserLite)
			eligibleIDs = append(eligibleIDs, targetUserLite.ID)
		}

		if len(eligibleIDs) > 0 {
			relations := cache_service.RelationValuesFromCallerBatch(ctx, callerID, eligibleIDs)
			for i, targetUserLite := range eligible {
				if len(acceptedUsers) >= limitInt {
					break
				}
				if !isCommunicationAllowed(input.Intent, relations[i], targetUserLite) {
					continue
				}
				acceptedUsers = append(acceptedUsers, targetUserLite)
			}
		}

		currentOffset += fetchBatchLimit
		maxFetchIterations--
	}

	return conversation_models.SuggestOutput{Users: hydrateSuggestedUsers(ctx, callerID, acceptedUsers)}, nil
}

// ── UTILITAIRES PRIVÉS DU SERVICE ───────────────────────────────────────────

// suggestContactsWithQuery exécute la recherche par préfixe en 2 RTT CoreClient pipelinés
// (+ 1 RTT pipeliné ConvParticipants uniquement si des MP existent dans l'inbox)
// avec décodage MsgPack paresseux et résolution batchée L2/L3 sur les seuls misses nécessaires.
func suggestContactsWithQuery(ctx context.Context, callerID int64, input conversation_models.SuggestInput) []lite_models.UserLiteRequest {
	fetchBatchLimit := input.Limit * 2
	isDM := input.Intent == "dm"
	isGroup := input.ConversationID > 0 && input.Intent == "group"

	// ── PHASE 1 (1 RTT CoreClient) : Inbox/Participants + UsersLex.ZRangeByLex ──
	p1 := redis.SuggestPhase1CorePipeline(
		ctx,
		isDM,
		callerID,
		isGroup,
		input.ConversationID,
		variables.LexicographicGlobalKey,
		strings.ToLower(input.Query),
		input.Offset,
		fetchBatchLimit,
	)

	if isDM && p1.InboxErr != nil {
		numan_log.Warn(ctx).Err(p1.InboxErr).Dep(numan_log.DepRedis).Msg("suggest_dm_inbox_cache_read_failed")
	}
	if isGroup && p1.GroupErr != nil {
		numan_log.Warn(ctx).Err(p1.GroupErr).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).Msg("suggest_group_participants_cache_read_failed")
	}
	if p1.LexErr != nil {
		numan_log.Warn(ctx).Err(p1.LexErr).Dep(numan_log.DepRedis).Msg("suggest_prefix_search_cache_read_failed")
		return nil
	}
	if len(p1.LexEntries) == 0 {
		return nil
	}

	var excludedMap map[int64]bool
	if isGroup && p1.GroupErr == nil && len(p1.GroupParticipants) > 0 {
		excludedMap = make(map[int64]bool, len(p1.GroupParticipants))
		for _, pStr := range p1.GroupParticipants {
			if parsedID := pkg.ParseInt64(pStr); parsedID != 0 {
				excludedMap[parsedID] = true
			}
		}
	}

	// Extraction des IDs candidats en filtrant déjà callerID et les membres du groupe connus.
	candidateIDs := make([]int64, 0, len(p1.LexEntries))
	for _, lexString := range p1.LexEntries {
		if _, idPart, ok := strings.Cut(lexString, ":"); ok && strings.IndexByte(idPart, ':') < 0 {
			if parsedID := pkg.ParseInt64(idPart); parsedID != 0 && parsedID != callerID && !excludedMap[parsedID] {
				candidateIDs = append(candidateIDs, parsedID)
			}
		}
	}
	if len(candidateIDs) == 0 {
		return nil
	}

	var dmInboxIDs []string
	if isDM && p1.InboxErr == nil {
		dmInboxIDs = p1.InboxConvIDs
	}

	// ── PHASE 2 (1 RTT CoreClient) : ConvMeta MGET + UsersLite MGET + SpeedRelations HMGET ──
	p2 := redis.SuggestPhase2CorePipeline(ctx, callerID, dmInboxIDs, candidateIDs)
	if len(dmInboxIDs) > 0 && p2.ConvMetaErr != nil {
		numan_log.Warn(ctx).Err(p2.ConvMetaErr).Dep(numan_log.DepRedis).Msg("suggest_dm_conv_meta_cache_read_failed")
	}
	if p2.UsersErr != nil {
		numan_log.Warn(ctx).Err(p2.UsersErr).Dep(numan_log.DepRedis).Msg("suggest_prefix_search_cache_read_failed")
		return nil
	}

	// Extraction des correspondants de MP existants (1 seul RTT pipeliné si >= 1 MP détecté)
	if len(dmInboxIDs) > 0 && p2.ConvMetaErr == nil {
		var directConvIDs []int64
		for i, ok := range p2.ConvMetaFound {
			if !ok {
				continue
			}
			var liteConversation lite_models.ConvLiteRequest
			if errUnpack := redis.UnmarshalMsgPackString(p2.ConvMetaRaw[i], &liteConversation); errUnpack == nil && liteConversation.Type == variables.ConversationTypeDirect {
				if convID := pkg.ParseInt64(dmInboxIDs[i]); convID != 0 {
					directConvIDs = append(directConvIDs, convID)
				}
			}
		}
		if len(directConvIDs) > 0 {
			excludedMap = make(map[int64]bool, len(directConvIDs))
			if errMembers := redis.ConvParticipants.ForEachSMembersBatch(ctx, directConvIDs, func(_ int64, members []string) {
				for _, pStr := range members {
					if targetID := pkg.ParseInt64(pStr); targetID != 0 && targetID != callerID {
						excludedMap[targetID] = true
					}
				}
			}); errMembers != nil {
				numan_log.Warn(ctx).Err(errMembers).Dep(numan_log.DepRedis).Msg("suggest_dm_participants_cache_read_failed")
			}
		}
	}

	// ── FILTRAGE + DÉCODAGE MSGPACK PARESSEUX + FALLBACK L2/L3 MINIMAL ──
	limitInt := int(input.Limit)
	acceptedUsers := make([]lite_models.UserLiteRequest, 0, limitInt)
	var resolvedMisses map[int64]int

	for i := 0; i < len(candidateIDs) && len(acceptedUsers) < limitInt; i++ {
		uid := candidateIDs[i]
		if !p2.UsersFound[i] || excludedMap[uid] {
			continue
		}

		var relState int
		hasRel := false
		if p2.RelationsErr == nil && i < len(p2.RelationsFound) && p2.RelationsFound[i] {
			if parsed, errParse := strconv.Atoi(p2.RelationsRaw[i]); errParse == nil {
				relState = parsed
				hasRel = true
			}
		}
		if !hasRel && resolvedMisses != nil {
			if st, ok := resolvedMisses[uid]; ok {
				relState = st
				hasRel = true
			}
		}
		if !hasRel {
			needed := limitInt - len(acceptedUsers)
			batchMisses := make([]int64, 0, needed)
			for j := i; j < len(candidateIDs) && len(batchMisses) < needed; j++ {
				juid := candidateIDs[j]
				if !p2.UsersFound[j] || excludedMap[juid] {
					continue
				}
				if p2.RelationsErr == nil && j < len(p2.RelationsFound) && p2.RelationsFound[j] {
					if _, errParse := strconv.Atoi(p2.RelationsRaw[j]); errParse == nil {
						continue
					}
				}
				if resolvedMisses != nil {
					if _, ok := resolvedMisses[juid]; ok {
						continue
					}
				}
				batchMisses = append(batchMisses, juid)
			}
			batchResolved := cache_service.ResolveMissedRelationsFromCallerBatch(ctx, callerID, batchMisses)
			if resolvedMisses == nil {
				resolvedMisses = batchResolved
			} else {
				for k, v := range batchResolved {
					resolvedMisses[k] = v
				}
			}
			relState = resolvedMisses[uid]
		}

		// Court-circuit avant décodage MsgPack pour les utilisateurs bloqués
		if relState == variables.RelationStateBlocked {
			continue
		}

		var targetUserLite lite_models.UserLiteRequest
		if errUn := redis.UnmarshalMsgPackString(p2.UsersRaw[i], &targetUserLite); errUn != nil {
			numan_log.Warn(ctx).Err(errUn).Dep(numan_log.DepRedis).TargetUserID(uid).Msg("user_lite_unmarshal_failed")
			continue
		}
		if targetUserLite.ID == callerID || excludedMap[targetUserLite.ID] {
			continue
		}
		if !isCommunicationAllowed(input.Intent, relState, targetUserLite) {
			continue
		}
		acceptedUsers = append(acceptedUsers, targetUserLite)
	}

	return acceptedUsers
}

// hydrateSuggestedUsers hydrate en lot la présence (RdbPubSub, uniquement pour ShowOnlineStatus == true)
// et les avatars signés (RdbObjects, 1 seul MGET + fallback L2/L3 batché).
func hydrateSuggestedUsers(ctx context.Context, callerID int64, acceptedUsers []lite_models.UserLiteRequest) []auth_models.UserLiteView {
	n := len(acceptedUsers)
	if n == 0 {
		return make([]auth_models.UserLiteView, 0)
	}

	views := make([]auth_models.UserLiteView, n)
	var onlineIDs []int64
	var onlineIndices []int
	var avatarReqs []media_service.AvatarMediaRequest
	var avatarIndices []int

	for i := range acceptedUsers {
		u := acceptedUsers[i]
		views[i].User = u
		if u.ShowOnlineStatus {
			if onlineIDs == nil {
				onlineIDs = make([]int64, 0, n-i)
				onlineIndices = make([]int, 0, n-i)
			}
			onlineIDs = append(onlineIDs, u.ID)
			onlineIndices = append(onlineIndices, i)
		}
		if u.ProfilePictureID > 0 {
			if avatarReqs == nil {
				avatarReqs = make([]media_service.AvatarMediaRequest, 0, n-i)
				avatarIndices = make([]int, 0, n-i)
			}
			avatarReqs = append(avatarReqs, media_service.AvatarMediaRequest{
				MediaID:  u.ProfilePictureID,
				AuthorID: u.ID,
			})
			avatarIndices = append(avatarIndices, i)
		}
	}

	var onlineFlags []bool
	var avatarViews []media_models.MediaView
	var avatarErrs []error

	switch {
	case len(onlineIDs) > 0 && len(avatarReqs) > 0:
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			onlineFlags = cache_service.AreUsersOnlineSlice(ctx, onlineIDs)
		}()
		avatarViews, avatarErrs = media_service.GenerateAvatarViewsBatch(ctx, avatarReqs, callerID)
		wg.Wait()
	case len(onlineIDs) > 0:
		onlineFlags = cache_service.AreUsersOnlineSlice(ctx, onlineIDs)
	case len(avatarReqs) > 0:
		avatarViews, avatarErrs = media_service.GenerateAvatarViewsBatch(ctx, avatarReqs, callerID)
	}

	for k, idx := range onlineIndices {
		if k < len(onlineFlags) {
			views[idx].IsOnline = onlineFlags[k]
		}
	}
	for k, idx := range avatarIndices {
		if k < len(avatarErrs) && avatarErrs[k] == nil {
			views[idx].Avatar = avatarViews[k]
		}
	}

	return views
}

// buildExcludedUsersMapNoSecurity construit la carte des identifiants à exclure pour le chemin sans query
// (le contrôle de sécurité groupe a déjà été effectué en amont par SuggestContacts).
func buildExcludedUsersMapNoSecurity(ctx context.Context, callerID int64, intentAction string, conversationID int64) map[int64]bool {
	if conversationID > 0 && intentAction == "group" {
		participantsStringList, errMembers := redis.ConvParticipants.SMembers(ctx, conversationID)
		if errMembers != nil {
			numan_log.Warn(ctx).Err(errMembers).Dep(numan_log.DepRedis).ConversationID(conversationID).Msg("suggest_group_participants_cache_read_failed")
			return nil
		}
		if len(participantsStringList) == 0 {
			return nil
		}
		excludedMap := make(map[int64]bool, len(participantsStringList))
		for _, pStr := range participantsStringList {
			if parsedID := pkg.ParseInt64(pStr); parsedID != 0 {
				excludedMap[parsedID] = true
			}
		}
		return excludedMap
	}

	if intentAction == "dm" {
		inboxConversationIDStrings, errInbox := redis.UserInbox.ZRevRange(ctx, callerID, 0, -1)
		if errInbox != nil {
			numan_log.Warn(ctx).Err(errInbox).Dep(numan_log.DepRedis).Msg("suggest_dm_inbox_cache_read_failed")
			return nil
		}
		if len(inboxConversationIDStrings) == 0 {
			return nil
		}
		inboxConversationIDs := pkg.ParseInt64List(inboxConversationIDStrings)
		raws, found, errMetas := redis.ConvMeta.MGetInt64Strings(ctx, inboxConversationIDs)
		if errMetas != nil {
			numan_log.Warn(ctx).Err(errMetas).Dep(numan_log.DepRedis).Msg("suggest_dm_conv_meta_cache_read_failed")
			return nil
		}

		var directConvIDs []int64
		for i, ok := range found {
			if !ok {
				continue
			}
			var liteConversation lite_models.ConvLiteRequest
			if errUnpack := redis.UnmarshalMsgPackString(raws[i], &liteConversation); errUnpack == nil && liteConversation.Type == variables.ConversationTypeDirect {
				directConvIDs = append(directConvIDs, inboxConversationIDs[i])
			}
		}
		if len(directConvIDs) == 0 {
			return nil
		}

		excludedMap := make(map[int64]bool, len(directConvIDs))
		if errDirectMembers := redis.ConvParticipants.ForEachSMembersBatch(ctx, directConvIDs, func(_ int64, members []string) {
			for _, pStr := range members {
				if targetID := pkg.ParseInt64(pStr); targetID != 0 && targetID != callerID {
					excludedMap[targetID] = true
				}
			}
		}); errDirectMembers != nil {
			numan_log.Warn(ctx).Err(errDirectMembers).Dep(numan_log.DepRedis).Msg("suggest_dm_participants_cache_read_failed")
		}
		return excludedMap
	}

	return nil
}
