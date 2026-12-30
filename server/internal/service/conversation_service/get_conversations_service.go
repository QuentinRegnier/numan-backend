package conversation_service

import (
	"context"
	"sort"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : RÉCUPÉRATION D'UN LOT DE CONVERSATIONS (PIPELINE BATCH L1->L2->L3)
// ############################################################################

// GetConversations récupère les métadonnées fraîches d'un lot de conversations spécifiques
// en batchant l'intégralité de la cascade L1 -> L2 -> L3, la réhydratation et l'enrichissement avatars/DM.
func GetConversations(ctx context.Context, callerID int64, input conversation_models.GetConversationsInput) (conversation_models.GetInboxOutput, error) {
	if callerID <= 0 {
		return conversation_models.GetInboxOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return conversation_models.GetInboxOutput{}, err
	}

	// Déduplication des IDs pour les I/O tout en préservant l'ordre et la multiplicité d'entrée en sortie.
	uniqueConvIDs := input.ConversationIDs
	var idxByConvID map[int64]int
	if len(input.ConversationIDs) > 1 {
		idxByConvID = make(map[int64]int, len(input.ConversationIDs))
		dedup := make([]int64, 0, len(input.ConversationIDs))
		for _, cid := range input.ConversationIDs {
			if _, exists := idxByConvID[cid]; exists {
				continue
			}
			idxByConvID[cid] = len(dedup)
			dedup = append(dedup, cid)
		}
		uniqueConvIDs = dedup
	}

	nUnique := len(uniqueConvIDs)

	// ── ÉTAPE 1 : LECTURE BATCH L1 (TIER 2 OBJECT CLIENT — 1 SEUL RTT) ───────
	members, memberOK, convs, convOK := object_cache_service.GetMembersAndConversationsBatchL1(ctx, uniqueConvIDs, callerID)

	var missingMemberIdx []int
	var missingMemberConvIDs []int64
	for i := 0; i < nUnique; i++ {
		if !memberOK[i] {
			missingMemberIdx = append(missingMemberIdx, i)
			missingMemberConvIDs = append(missingMemberConvIDs, uniqueConvIDs[i])
		}
	}

	var membersToHealL1 []member_models.MemberPayload
	var convsToHealL1 []conversation_models.ConversationPayload
	var membersToHealL2 []member_models.MemberPayload
	var convsToHealL2 []conversation_models.ConversationPayload

	// ── ÉTAPE 2 : FALLBACK BATCH L2 MONGODB -> L3 POSTGRESQL ─────────────────
	var pgMemberIdx []int
	var pgMemberConvIDs []int64

	if len(missingMemberConvIDs) > 0 {
		mongoMembers, errMongoMem := mongo.MongoGetMembersBatchForUser(ctx, callerID, missingMemberConvIDs)
		for _, idx := range missingMemberIdx {
			cid := uniqueConvIDs[idx]
			if errMongoMem == nil {
				if m, ok := mongoMembers[cid]; ok && m.ID != 0 {
					members[idx] = m
					memberOK[idx] = true
					membersToHealL1 = append(membersToHealL1, m)
					continue
				}
			}
			pgMemberIdx = append(pgMemberIdx, idx)
			pgMemberConvIDs = append(pgMemberConvIDs, cid)
		}
	}

	// Conversations déjà autorisées (L1 ou L2) dont le payload conversation manque en L1.
	var earlyMissingConvIdx []int
	var earlyMissingConvIDs []int64
	for i := 0; i < nUnique; i++ {
		if memberOK[i] && members[i].Role >= variables.MemberRoleNormal && !convOK[i] {
			earlyMissingConvIdx = append(earlyMissingConvIdx, i)
			earlyMissingConvIDs = append(earlyMissingConvIDs, uniqueConvIDs[i])
		}
	}

	// Parallélisation lossless : si des membres manquent en L3 PG ET des conversations connues
	// manquent en L2 Mongo, on exécute ces deux lectures indépendantes simultanément.
	var (
		pgMembers          map[int64]member_models.MemberPayload
		errPgMembers       error
		earlyMongoConvs    map[int64]conversation_models.ConversationPayload
		errEarlyMongoConvs error
	)
	if len(pgMemberConvIDs) > 0 && len(earlyMissingConvIDs) > 0 {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			pgMembers, errPgMembers = postgres.FuncGetMembersBatchForUser(ctx, callerID, pgMemberConvIDs)
		}()
		go func() {
			defer wg.Done()
			earlyMongoConvs, errEarlyMongoConvs = mongo.MongoGetConversationsBatch(ctx, earlyMissingConvIDs)
		}()
		wg.Wait()
	} else if len(pgMemberConvIDs) > 0 {
		pgMembers, errPgMembers = postgres.FuncGetMembersBatchForUser(ctx, callerID, pgMemberConvIDs)
	} else if len(earlyMissingConvIDs) > 0 {
		earlyMongoConvs, errEarlyMongoConvs = mongo.MongoGetConversationsBatch(ctx, earlyMissingConvIDs)
	}

	var lateMissingConvIdx []int
	var lateMissingConvIDs []int64
	if len(pgMemberIdx) > 0 {
		if errPgMembers != nil {
			numan_log.Warn(ctx).Err(errPgMembers).Dep(numan_log.DepPostgres).Msg("conversation_members_postgres_fallback_failed")
		} else {
			for _, idx := range pgMemberIdx {
				cid := uniqueConvIDs[idx]
				if m, ok := pgMembers[cid]; ok && m.ID != 0 {
					members[idx] = m
					memberOK[idx] = true
					membersToHealL1 = append(membersToHealL1, m)
					membersToHealL2 = append(membersToHealL2, m)
					if m.Role >= variables.MemberRoleNormal && !convOK[idx] {
						lateMissingConvIdx = append(lateMissingConvIdx, idx)
						lateMissingConvIDs = append(lateMissingConvIDs, cid)
					}
				}
			}
		}
	}

	var pgConvIdx []int
	var pgConvIDs []int64
	for _, idx := range earlyMissingConvIdx {
		cid := uniqueConvIDs[idx]
		if errEarlyMongoConvs == nil {
			if c, ok := earlyMongoConvs[cid]; ok && c.ID != 0 {
				convs[idx] = c
				convOK[idx] = true
				convsToHealL1 = append(convsToHealL1, c)
				continue
			}
		}
		pgConvIdx = append(pgConvIdx, idx)
		pgConvIDs = append(pgConvIDs, cid)
	}

	if len(lateMissingConvIDs) > 0 {
		lateMongoConvs, errLateMongo := mongo.MongoGetConversationsBatch(ctx, lateMissingConvIDs)
		for _, idx := range lateMissingConvIdx {
			cid := uniqueConvIDs[idx]
			if errLateMongo == nil {
				if c, ok := lateMongoConvs[cid]; ok && c.ID != 0 {
					convs[idx] = c
					convOK[idx] = true
					convsToHealL1 = append(convsToHealL1, c)
					continue
				}
			}
			pgConvIdx = append(pgConvIdx, idx)
			pgConvIDs = append(pgConvIDs, cid)
		}
	}

	if len(pgConvIDs) > 0 {
		pgConvs, errPgConvs := postgres.FuncGetConversationsBatch(ctx, pgConvIDs)
		if errPgConvs != nil {
			numan_log.Warn(ctx).Err(errPgConvs).Dep(numan_log.DepPostgres).Msg("conversation_postgres_fallback_failed")
		} else {
			for _, idx := range pgConvIdx {
				cid := uniqueConvIDs[idx]
				if c, ok := pgConvs[cid]; ok && c.ID != 0 {
					convs[idx] = c
					convOK[idx] = true
					convsToHealL1 = append(convsToHealL1, c)
					convsToHealL2 = append(convsToHealL2, c)
				}
			}
		}
	}

	// Auto-guérison L3 -> L2 asynchrone groupée dans 1 seule goroutine détachée.
	if len(membersToHealL2) > 0 || len(convsToHealL2) > 0 {
		go func(mems []member_models.MemberPayload, cs []conversation_models.ConversationPayload) {
			bgCtx := numan_log.DetachContext(ctx)
			for _, mem := range mems {
				if errQueue := redis.EnqueueDB(bgCtx, mem.ID, mem.ConversationID, redis.EntityMembers, redis.ActionUpdate, mem, redis.TargetMongo); errQueue != nil {
					numan_log.Warn(bgCtx).Err(errQueue).Dep(numan_log.DepRedis).ConversationID(mem.ConversationID).Action(numan_log.ActionHydrate).Msg("left_member_l2_heal_enqueue_failed")
				}
			}
			for _, c := range cs {
				if errQueue := redis.EnqueueDB(bgCtx, c.ID, c.ID, redis.EntityConversation, redis.ActionUpdate, c, redis.TargetMongo); errQueue != nil {
					numan_log.Warn(bgCtx).Err(errQueue).Dep(numan_log.DepRedis).ConversationID(c.ID).Action(numan_log.ActionSync).Msg("conversation_mongo_rehydrate_enqueue_failed")
				}
			}
		}(membersToHealL2, convsToHealL2)
	}

	// Filtrage des conversations effectivement accessibles à callerID.
	accessibleSlotByUniqueIdx := make([]int, nUnique)
	for i := range accessibleSlotByUniqueIdx {
		accessibleSlotByUniqueIdx[i] = -1
	}
	accessibleUniqueIdx := make([]int, 0, nUnique)
	accessibleConvIDs := make([]int64, 0, nUnique)
	accessibleConvTypes := make([]int, 0, nUnique)
	for i := 0; i < nUnique; i++ {
		if memberOK[i] && members[i].Role >= variables.MemberRoleNormal && convOK[i] && convs[i].ID != 0 {
			accessibleSlotByUniqueIdx[i] = len(accessibleUniqueIdx)
			accessibleUniqueIdx = append(accessibleUniqueIdx, i)
			accessibleConvIDs = append(accessibleConvIDs, convs[i].ID)
			accessibleConvTypes = append(accessibleConvTypes, convs[i].Type)
		}
	}

	needL1Heal := len(membersToHealL1) > 0 || len(convsToHealL1) > 0
	nAcc := len(accessibleUniqueIdx)

	if nAcc == 0 {
		if needL1Heal {
			if errHeal := object_cache_service.SetConversationsAndMembersInObjectCache(ctx, convsToHealL1, membersToHealL1); errHeal != nil {
				numan_log.Warn(ctx).Err(errHeal).Dep(numan_log.DepRedis).Action(numan_log.ActionHydrate).Msg("conversation_cache_rehydrate_failed")
			}
		}
		return conversation_models.GetInboxOutput{
			Conversations: make([]conversation_models.InboxConversationView, 0),
		}, nil
	}

	// ── ÉTAPE 3 : GUÉRISON L1 BATCH (OBJECT CLIENT) || PARTICIPANTS+MEMBRES (CORE CLIENT) ──
	var (
		coreData    []redis.ConvAvatarCoreData
		errCoreData error
	)
	if needL1Heal {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			if errHeal := object_cache_service.SetConversationsAndMembersInObjectCache(ctx, convsToHealL1, membersToHealL1); errHeal != nil {
				numan_log.Warn(ctx).Err(errHeal).Dep(numan_log.DepRedis).Action(numan_log.ActionHydrate).Msg("conversation_cache_rehydrate_failed")
			}
		}()
		go func() {
			defer wg.Done()
			coreData, errCoreData = redis.BatchGetConvAvatarsCoreData(ctx, accessibleConvIDs, accessibleConvTypes, callerID)
		}()
		wg.Wait()
	} else {
		coreData, errCoreData = redis.BatchGetConvAvatarsCoreData(ctx, accessibleConvIDs, accessibleConvTypes, callerID)
	}
	if errCoreData != nil {
		numan_log.Warn(ctx).Err(errCoreData).Dep(numan_log.DepRedis).Msg("conversation_avatars_core_batch_failed")
	}

	// ── ÉTAPE 4 : ENRICHISSEMENT DM + CALCUL AVATARS EN LOT ──────────────────
	displayTitles := make([]string, nAcc)
	isOnline := make([]bool, nAcc)
	selectedAvatarUserIDs := make([][]int64, nAcc)

	type dmTarget struct {
		accSlot     int
		otherUserID int64
	}
	var dmTargets []dmTarget
	var uniqueDMUserIDs []int64
	var seenDMUser map[int64]int

	type groupAvatarState struct {
		accSlot     int
		ownerUserID int64
		candidates  []candidate
	}
	var groupStates []groupAvatarState

	for accSlot, uIdx := range accessibleUniqueIdx {
		conv := convs[uIdx]
		displayTitles[accSlot] = conv.Title

		var core redis.ConvAvatarCoreData
		if errCoreData == nil && accSlot < len(coreData) {
			core = coreData[accSlot]
		}

		if conv.Type == variables.ConversationTypeDirect {
			if core.DMOtherUserID != 0 {
				dmTargets = append(dmTargets, dmTarget{accSlot: accSlot, otherUserID: core.DMOtherUserID})
				if seenDMUser == nil {
					seenDMUser = make(map[int64]int, 4)
				}
				if _, ok := seenDMUser[core.DMOtherUserID]; !ok {
					seenDMUser[core.DMOtherUserID] = len(uniqueDMUserIDs)
					uniqueDMUserIDs = append(uniqueDMUserIDs, core.DMOtherUserID)
				}
			} else if displayTitles[accSlot] == "" {
				displayTitles[accSlot] = message_models.DeletedUserUsername
			}
		}

		// NL-11 : Si la conversation possède son propre avatar (AvatarID > 0), ne JAMAIS résoudre
		// les avatars individuels des membres pour construire un aperçu inutile.
		if conv.AvatarID > 0 {
			continue
		}

		// NL-11 : Aperçu stable et déterministe (<= 4 membres) mis en cache L1, recalculé uniquement
		// lors d'un événement métier (ajout/départ/exclusion/changement d'avatar).
		if conv.Type != variables.ConversationTypeDirect {
			if cachedPreview, okPrev := cache_service.GetConvAvatarPreviewL1(ctx, conv.ID); okPrev && len(cachedPreview) > 0 {
				selectedAvatarUserIDs[accSlot] = cachedPreview
				continue
			}
		}

		if len(core.DirectAvatarUserIDs) > 0 {
			selectedAvatarUserIDs[accSlot] = core.DirectAvatarUserIDs
		} else if len(core.RawConvMembers) > 0 {
			cands := make([]candidate, 0, len(core.RawConvMembers))
			var ownerID int64
			for _, raw := range core.RawConvMembers {
				var liteMember lite_models.MemberLiteRequest
				if redis.UnmarshalMsgPackString(raw, &liteMember) == nil && liteMember.Role >= variables.MemberRoleNormal {
					if liteMember.Role == variables.MemberRoleOwner {
						ownerID = liteMember.UserID
					}
					cands = append(cands, candidate{
						UserID:   liteMember.UserID,
						Role:     liteMember.Role,
						JoinedAt: liteMember.JoinedAt,
					})
				}
			}
			if len(cands) > 0 {
				groupStates = append(groupStates, groupAvatarState{
					accSlot:     accSlot,
					ownerUserID: ownerID,
					candidates:  cands,
				})
			}
		}
	}

	// Résolution batchée des DM (UsersLite cascade + Presence PubSub) en parallèle.
	var (
		dmUsers   []lite_models.UserLiteRequest
		dmUsersOK []bool
		dmOnline  []bool
	)
	if len(uniqueDMUserIDs) > 0 {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			dmUsers, dmUsersOK = cache_service.GetUsersLiteSlice(ctx, uniqueDMUserIDs)
		}()
		go func() {
			defer wg.Done()
			dmOnline = cache_service.AreUsersOnlineSlice(ctx, uniqueDMUserIDs)
		}()
		wg.Wait()
	}

	for _, t := range dmTargets {
		uSlot := seenDMUser[t.otherUserID]
		if uSlot < len(dmUsersOK) && dmUsersOK[uSlot] {
			displayTitles[t.accSlot] = dmUsers[uSlot].Username
		} else {
			displayTitles[t.accSlot] = message_models.DeletedUserUsername
		}
		if uSlot < len(dmOnline) {
			isOnline[t.accSlot] = dmOnline[uSlot]
		}
	}

	for i := range groupStates {
		gs := &groupStates[i]
		// NL-11 : Sélection 100% déterministe et stable (<= 4 membres) indépendante du hasard :
		// Role DESC -> JoinedAt ASC -> UserID ASC (tie-breaker strict).
		sort.Slice(gs.candidates, func(a, b int) bool {
			if gs.candidates[a].Role != gs.candidates[b].Role {
				return gs.candidates[a].Role > gs.candidates[b].Role
			}
			if gs.candidates[a].JoinedAt != gs.candidates[b].JoinedAt {
				return gs.candidates[a].JoinedAt < gs.candidates[b].JoinedAt
			}
			return gs.candidates[a].UserID < gs.candidates[b].UserID
		})

		maxPreview := 4
		if len(gs.candidates) < maxPreview {
			maxPreview = len(gs.candidates)
		}
		winners := make([]int64, 0, maxPreview)
		for k := 0; k < maxPreview; k++ {
			winners = append(winners, gs.candidates[k].UserID)
		}
		selectedAvatarUserIDs[gs.accSlot] = winners
		convID := accessibleConvIDs[gs.accSlot]
		cache_service.SetConvAvatarPreview(ctx, convID, winners)
	}

	// Résolution batchée unique de UsersLite L1 pour tous les avatars sélectionnés (1 seul RTT).
	var uniqueAvatarUIDs []int64
	var seenAvatarUID map[int64]int
	for _, uids := range selectedAvatarUserIDs {
		for _, uid := range uids {
			if seenAvatarUID == nil {
				seenAvatarUID = make(map[int64]int, len(uids)*2)
			}
			if _, ok := seenAvatarUID[uid]; !ok {
				seenAvatarUID[uid] = len(uniqueAvatarUIDs)
				uniqueAvatarUIDs = append(uniqueAvatarUIDs, uid)
			}
		}
	}

	var convAvatars [][]media_models.MediaView
	if len(uniqueAvatarUIDs) > 0 {
		rawUsers, foundUsers, errUsers := redis.UsersLite.MGetInt64Strings(ctx, uniqueAvatarUIDs)
		if errUsers == nil {
			avatarUsers := make([]lite_models.UserLiteRequest, len(uniqueAvatarUIDs))
			avatarUserOK := make([]bool, len(uniqueAvatarUIDs))
			hasAnyPic := false
			for i := range uniqueAvatarUIDs {
				if !foundUsers[i] {
					continue
				}
				if redis.UnmarshalMsgPackString(rawUsers[i], &avatarUsers[i]) == nil && avatarUsers[i].ProfilePictureID > 0 {
					avatarUserOK[i] = true
					hasAnyPic = true
				}
			}
			if hasAnyPic {
				convAvatars = make([][]media_models.MediaView, nAcc)
				mediaCtx := media_service.WithRequestMediaCache(ctx)
				for accSlot, uids := range selectedAvatarUserIDs {
					if len(uids) == 0 {
						continue
					}
					convID := accessibleConvIDs[accSlot]
					var views []media_models.MediaView
					for _, uid := range uids {
						uSlot := seenAvatarUID[uid]
						if !avatarUserOK[uSlot] {
							continue
						}
						u := avatarUsers[uSlot]
						if mediaView, errMedia := media_service.GenerateMediaViewCascade(mediaCtx, u.ProfilePictureID, u.ID, convID, callerID); errMedia == nil {
							views = append(views, mediaView)
						}
					}
					convAvatars[accSlot] = views
				}
			}
		}
	}

	// Résolution directe de l'avatar propre de chaque conversation qui possède AvatarID > 0 (NL-11)
	var directConvAvatarView map[int]media_models.MediaView
	for accSlot, uIdx := range accessibleUniqueIdx {
		conv := convs[uIdx]
		if conv.AvatarID > 0 {
			if directConvAvatarView == nil {
				directConvAvatarView = make(map[int]media_models.MediaView, 4)
			}
			if mv, errMv := media_service.GenerateMediaViewCascade(ctx, conv.AvatarID, callerID, conv.ID, callerID); errMv == nil {
				directConvAvatarView[accSlot] = mv
			}
		}
	}

	// ── ÉTAPE 5 : ASSEMBLAGE DES VUES DANS L'ORDRE STRICT DE input.ConversationIDs ──
	builtViews := make([]conversation_models.InboxConversationView, nAcc)
	for accSlot, uIdx := range accessibleUniqueIdx {
		conv := convs[uIdx]
		mem := members[uIdx]
		var avatars []media_models.MediaView
		if conv.AvatarID > 0 {
			if mv, ok := directConvAvatarView[accSlot]; ok {
				avatars = []media_models.MediaView{mv}
			}
		} else if convAvatars != nil {
			avatars = convAvatars[accSlot]
		}
		builtViews[accSlot] = conversation_models.InboxConversationView{
			ConversationID: conv.ID,
			Type:           conv.Type,
			Title:          displayTitles[accSlot],
			Description:    conv.Description,
			AvatarID:       conv.AvatarID,
			LastMessageID:  conv.LastMessageID,
			ExternalLink:   conv.ExternalLink,
			Role:           mem.Role,
			Settings:       mem.Settings,
			UnreadCount:    mem.UnreadCount,
			Avatars:        avatars,
			IsOnline:       isOnline[accSlot],
		}
	}

	conversationViews := make([]conversation_models.InboxConversationView, 0, len(input.ConversationIDs))
	if idxByConvID == nil {
		// Fast-path 1 seul ID demandé
		if accessibleSlotByUniqueIdx[0] >= 0 {
			conversationViews = append(conversationViews, builtViews[accessibleSlotByUniqueIdx[0]])
		}
	} else {
		for _, targetConversationID := range input.ConversationIDs {
			uIdx := idxByConvID[targetConversationID]
			if accSlot := accessibleSlotByUniqueIdx[uIdx]; accSlot >= 0 {
				conversationViews = append(conversationViews, builtViews[accSlot])
			}
		}
	}

	return conversation_models.GetInboxOutput{
		Conversations: conversationViews,
	}, nil
}
