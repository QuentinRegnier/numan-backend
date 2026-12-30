package cache_service

import (
	"context"
	"net/http"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : AMORÇAGE GLOBAL DU SYSTÈME (SEEDING)
// ############################################################################

// SeedMostCache lit l'intégralité de Postgres pour populer le L1 (RAM), L2 (Mongo) et le MOST Cache.
func SeedMostCache(ctx context.Context) error {
	backgroundCtx := context.Background()

	// ── PHASE 1 : RESTAURATION DU SYSTÈME DE TAGS ───────────────────────────

	numan_log.Info(ctx).Dep(numan_log.DepPostgres).Msg("most_cache_tags_seeding_started")

	tagsListFromPg, errPgTags := postgres.FuncLoadAllTags(ctx)
	if errPgTags != nil {
		numan_log.Warn(ctx).Err(errPgTags).Dep(numan_log.DepPostgres).Msg("most_cache_tags_load_failed")
	} else if len(tagsListFromPg) > 0 {
		argsForRedis := make([]interface{}, len(tagsListFromPg))
		for index, tagValue := range tagsListFromPg {
			argsForRedis[index] = tagValue
		}
		err := redis.Tags.SAdd(backgroundCtx, "active", argsForRedis...)
		if err != nil {
			return numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeCacheError,
				"Impossible d'initialiser le Set des tags actifs dans Redis.",
				err,
			)
		}
		if errLangTags := redis.Tags.SAdd(backgroundCtx, variables.ActiveTagsSubKey(variables.DefaultContentLanguage), argsForRedis...); errLangTags != nil {
			numan_log.Warn(ctx).Err(errLangTags).Dep(numan_log.DepRedis).Msg("most_cache_default_lang_tags_seed_failed")
		}
	}

	// ── PHASE 2 : HYDRATATION DES POSTS ET CLASSEMENTS (PAR BLOCS) ──────────

	numan_log.Info(ctx).Dep(numan_log.DepPostgres).Msg("most_cache_posts_seeding_started")

	paginationLimit := 10000
	paginationOffset := 0
	totalPostsProcessed := 0

	for {
		postsBatchFromPg, errPgPosts := postgres.FuncLoadPostsPaginated(ctx, paginationLimit, paginationOffset)
		if errPgPosts != nil {
			// Error already wrapped by FuncLoadPostsPaginated; propagate it without wrapping again.
			return errPgPosts
		}

		if len(postsBatchFromPg) == 0 {
			break
		}

		for _, postPayload := range postsBatchFromPg {
			// P0 Isolation : Seuls les posts strictement publics (visibility == 0) intègrent le Magasin public
			if postPayload.Visibility != variables.PostVisibilityAll {
				continue
			}

			UpdatePostRecommendationScore(backgroundCtx, postPayload)

			normLang := variables.NormalizeLangForCache(postPayload.Lang)
			if err := redis.RankedPosts.ZAddWithCap(backgroundCtx, variables.StrictRankSubKey(variables.StrictTypeLikes, normLang), float64(postPayload.LikeCount), postPayload.ID, variables.MaxStrictElements); err != nil {
				return numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeCacheError,
					"Impossible d'ajouter la publication au classement strict des likes dans Redis.",
					err,
				)
			}
			if errLegacy := redis.RankedPosts.ZAddWithCap(backgroundCtx, "strict:likes", float64(postPayload.LikeCount), postPayload.ID, variables.MaxStrictElements); errLegacy != nil {
				numan_log.Warn(ctx).Err(errLegacy).Dep(numan_log.DepRedis).PostID(postPayload.ID).Msg("most_cache_strict_likes_legacy_seed_failed")
			}

			if err := redis.RankedPosts.ZAddWithCap(backgroundCtx, variables.StrictRankSubKey(variables.StrictTypeViews, normLang), float64(postPayload.ViewCount), postPayload.ID, variables.MaxStrictElements); err != nil {
				return numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeCacheError,
					"Impossible d'ajouter la publication au classement strict des vues dans Redis.",
					err,
				)
			}
			if errLegacy := redis.RankedPosts.ZAddWithCap(backgroundCtx, "strict:views", float64(postPayload.ViewCount), postPayload.ID, variables.MaxStrictElements); errLegacy != nil {
				numan_log.Warn(ctx).Err(errLegacy).Dep(numan_log.DepRedis).PostID(postPayload.ID).Msg("most_cache_strict_views_legacy_seed_failed")
			}
		}

		totalPostsProcessed += len(postsBatchFromPg)
		numan_log.Info(ctx).Count(totalPostsProcessed).Msg("most_cache_posts_seeding_progress")
		paginationOffset += paginationLimit
	}

	// ── PHASE 3 : HYDRATATION INVERSÉE (PRE-WARMING FINAL SANS KEYS BLOQUANT) ─

	numan_log.Info(ctx).Msg("most_cache_elite_prewarming_started")

	winningPostIDsMap := make(map[int64]bool)
	trendKeysList, err := redis.ScanKeys(backgroundCtx, "trend:*", 500)
	if err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de récupérer les clés de tendance depuis Redis.",
			err,
		)
	}

	for _, trendKey := range trendKeysList {
		idStringsInTrend, err := redis.ZRange(backgroundCtx, trendKey, 0, -1)
		if err != nil {
			return numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeCacheError,
				"Impossible de récupérer les IDs de tendance depuis Redis.",
				err,
			)
		}
		parsedIDs := pkg.ParseInt64List(idStringsInTrend)
		for _, parsedID := range parsedIDs {
			winningPostIDsMap[parsedID] = true
		}
	}

	if len(winningPostIDsMap) > 0 {
		var winningIDsList []int64
		for id := range winningPostIDsMap {
			winningIDsList = append(winningIDsList, id)
		}

		elitePostsList, errPgElite := postgres.FuncLoadPosts(ctx, winningIDsList, len(winningIDsList), 0)
		if errPgElite != nil {
			numan_log.Warn(ctx).Err(errPgElite).Dep(numan_log.DepPostgres).Msg("most_cache_elite_posts_load_failed")
		} else {
			for _, elitePost := range elitePostsList {
				// L1 : Sanctuarisation immédiate en RAM
				err := object_cache_service.SetPostInObjectCache(backgroundCtx, elitePost)
				if err != nil {
					// Error already wrapped by SetPostInObjectCache; propagate it without wrapping again.
					return err
				}

				// L2 : Délégation pour l'insertion par les workers (BulkWrite Mongo)
				err = redis.EnqueueDB(backgroundCtx, elitePost.ID, elitePost.UserID, redis.EntityPost, redis.ActionUpdate, elitePost, redis.TargetMongo)
				if err != nil {
					// Error already wrapped by EnqueueDB; propagate it without wrapping again.
					return err
				}
			}
			numan_log.Info(ctx).Count(len(elitePostsList)).Msg("most_cache_elite_posts_seeded")
		}
	}

	numan_log.Info(ctx).Dep(numan_log.DepMongo).Msg("most_cache_recent_posts_mongo_sync_started")
	recentPostsFromPg, errPgRecent := postgres.FuncLoadRecentPosts(ctx, 30)

	if errPgRecent != nil {
		numan_log.Warn(ctx).Err(errPgRecent).Dep(numan_log.DepPostgres).Msg("most_cache_recent_posts_load_failed")
	} else {
		for _, recentPost := range recentPostsFromPg {
			documentMap, err := pkg.ToMap(recentPost)
			if err != nil {
				numan_log.Warn(ctx).Err(err).PostID(recentPost.ID).Msg("most_cache_recent_post_map_convert_failed")
				continue
			}
			if documentMap != nil {
				err = mongo.Posts.Set(documentMap)
				if err != nil {
					numan_log.Warn(ctx).Err(err).Dep(numan_log.DepMongo).PostID(recentPost.ID).Msg("most_cache_recent_post_mongo_sync_failed")
					continue
				}
			}
		}
		numan_log.Info(ctx).Dep(numan_log.DepMongo).Count(len(recentPostsFromPg)).Msg("most_cache_recent_posts_mongo_synced")
	}

	// Déverrouillage de l'API
	err = redis.SystemStatus.SetPrimitive(backgroundCtx, "maintenance", "off")
	if err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de désactiver le mode maintenance dans Redis.",
			err,
		)
	}
	numan_log.Info(ctx).Dep(numan_log.DepRedis).Msg("maintenance_mode_disabled")

	return nil
}

// ############################################################################
// # AMORÇAGE DU SPEED CACHE (Recherche & Relations & Inbox)
// ############################################################################

// seedCommunitySpeedCache charge les communautés publiques dans la barre de recherche.
func seedCommunitySpeedCache(ctx context.Context) error {
	numan_log.Info(ctx).Msg("speed_cache_communities_seeding_started")

	activeCommunitiesFromPg, errPg := postgres.FuncLoadActiveCommunities(ctx)
	if errPg != nil {
		// Error already wrapped by FuncLoadActiveCommunities; propagate it without wrapping again.
		return errPg
	}

	totalLoaded := 0
	for _, communityPayload := range activeCommunitiesFromPg {
		err := StoreCommunityLiteInSpeedCache(ctx, communityPayload)
		if err != nil {
			numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).ConversationID(communityPayload.ID).Msg("speed_cache_community_store_failed")
			continue
		}
		totalLoaded++
	}

	numan_log.Info(ctx).Count(totalLoaded).Msg("speed_cache_communities_seeding_completed")
	return nil
}

// SeedSpeedCache charge les profils allégés et le graphe social relationnel en RAM L1.
func SeedSpeedCache(ctx context.Context) error {
	backgroundCtx := context.Background()
	paginationLimit := 10000

	// ── 1. UTILISATEURS (COMPTES LITE) ──────────────────────────────────────

	numan_log.Info(ctx).Msg("speed_cache_users_seeding_started")
	offsetUsers := 0
	for {
		usersBatchFromPg, errPg := postgres.FuncLoadUsersPaginated(ctx, paginationLimit, offsetUsers)
		if errPg != nil {
			numan_log.Warn(ctx).Err(errPg).Dep(numan_log.DepPostgres).Msg("speed_cache_users_load_failed")
			break
		}

		for _, userPayload := range usersBatchFromPg {
			err := storeUserLiteInSpeedCache(backgroundCtx, userPayload)
			if err != nil {
				numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userPayload.ID).Msg("speed_cache_user_store_failed")
				continue
			}
			if fullUser, errFull := postgres.FuncLoadUser(backgroundCtx, userPayload.ID, "", "", ""); errFull == nil && fullUser.ID != 0 {
				if errAuth := SetUserAuthInCache(backgroundCtx, fullUser); errAuth != nil {
					numan_log.Warn(ctx).Err(errAuth).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userPayload.ID).Msg("user_auth_cache_seed_failed")
				}
			}
			userLang := variables.DefaultContentLanguage
			if settings, errSet := object_cache_service.GetUserSettingsCascade(backgroundCtx, userPayload.ID); errSet == nil {
				if variables.IsSupportedLanguage(settings.DisplayAndContent.Language) {
					userLang = settings.DisplayAndContent.Language
				}
			}
			if errLang := AddUserToLanguageIndex(backgroundCtx, userPayload.ID, userLang); errLang != nil {
				numan_log.Warn(ctx).Err(errLang).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userPayload.ID).Int("lang_code", userLang).Msg("speed_cache_user_lang_index_failed")
			}
		}

		offsetUsers += len(usersBatchFromPg)
		if len(usersBatchFromPg) < paginationLimit {
			break
		}
	}
	numan_log.Info(ctx).Count(offsetUsers).Msg("speed_cache_users_seeding_completed")

	// ── 2. GRAPHE SOCIAL (RELATIONS) ────────────────────────────────────────
	if errRel := SeedSpeedRelations(backgroundCtx); errRel != nil {
		numan_log.Warn(ctx).Err(errRel).Msg("speed_cache_relations_seeding_failed")
	}

	// ── 2B. SET GLOBAL PASSKEYS (passkey:users_with_passkeys) ───────────────
	if errPk := SeedPasskeyUsersSet(backgroundCtx); errPk != nil {
		numan_log.Warn(ctx).Err(errPk).Msg("passkey_users_set_seeding_failed")
	}

	// ── 2C. BLACKLISTS ANTI-RÉINSCRIPTION AUTORITAIRES TIER 1 CORE (NL-6) ───
	if errBan := SeedBanEvasionBlacklists(backgroundCtx); errBan != nil {
		numan_log.Warn(ctx).Err(errBan).Msg("ban_evasion_blacklists_seeding_failed")
	}

	// ── 3. COMMUNAUTÉS ──────────────────────────────────────────────────────

	if errComm := seedCommunitySpeedCache(backgroundCtx); errComm != nil {
		numan_log.Warn(ctx).Err(errComm).Msg("speed_cache_communities_seeding_failed")
	}

	// ── 4. MESSAGERIE (INBOX & CHATS) ───────────────────────────────────────

	if errMsg := seedMessagingSpeedCache(backgroundCtx); errMsg != nil {
		numan_log.Warn(ctx).Err(errMsg).Msg("speed_cache_messaging_seeding_failed")
	}

	// ── 5. ARTICLES MARKDOWN (INDEX L1 NON-ÉVICTABLE) ───────────────────────

	if errArt := seedArticles(backgroundCtx); errArt != nil {
		numan_log.Warn(ctx).Err(errArt).Msg("speed_cache_articles_seeding_failed")
	}

	// ── 6. RECOMMANDATION DE COMMUNAUTÉS PUBLIQUES (PINS + INDEX MEMBRES) ───

	if errCommReco := SeedCommunityRecommendations(backgroundCtx); errCommReco != nil {
		numan_log.Warn(ctx).Err(errCommReco).Msg("community_recommendations_seeding_failed")
	}

	return nil
}

var (
	communityRecoHookMu   sync.RWMutex
	communityRecoInitHook func(context.Context)
)

// RegisterCommunityRecoInitialComputeHook enregistre le callback asynchrone non-bloquant
// invoqué en fin de SeedCommunityRecommendations pour calculer immédiatement les ZSETs de classement.
func RegisterCommunityRecoInitialComputeHook(fn func(context.Context)) {
	communityRecoHookMu.Lock()
	defer communityRecoHookMu.Unlock()
	communityRecoInitHook = fn
}

// SeedCommunityRecommendations reconstruit à froid les structures Redis L1 du système
// de recommandation de communautés publiques :
//  1. Pins administratifs par langue (community:reco:pins:{lang}) depuis PostgreSQL L3
//  2. Index des appartenances publiques par utilisateur (user:public_comms:{user_id}) paginé par lots
//  3. Déclenchement non-bloquant du premier cycle de scoring global si un hook est enregistré.
func SeedCommunityRecommendations(ctx context.Context) error {
	numan_log.Info(ctx).Dep(numan_log.DepPostgres).Msg("community_recommendations_seeding_started")

	// 1. Pins administratifs par langue (remplacement atomique sur toutes les langues supportées)
	activePins, errPins := postgres.FuncLoadActiveCommunityPins(ctx)
	if errPins != nil {
		// Error already wrapped by FuncLoadActiveCommunityPins; propagate it without wrapping again.
		return errPins
	}

	pinsByLang := make(map[string]map[int]int64)
	for _, lang := range variables.SupportedLanguageISOs() {
		pinsByLang[lang] = make(map[int]int64)
	}
	for _, p := range activePins {
		normLang, ok := variables.NormalizeCommunityLang(p.Lang)
		if !ok {
			numan_log.Warn(ctx).ConversationID(p.ConversationID).Str("raw_lang", p.Lang).Msg("community_pin_unsupported_lang_skipped")
			continue
		}
		if _, exists := pinsByLang[normLang]; !exists {
			pinsByLang[normLang] = make(map[int]int64)
		}
		pinsByLang[normLang][p.PinSlot] = p.ConversationID
	}

	for lang, slotMap := range pinsByLang {
		if errReplace := ReplaceCommunityPinsByLang(ctx, lang, slotMap); errReplace != nil {
			numan_log.Warn(ctx).Err(errReplace).Dep(numan_log.DepRedis).Lang(lang).Msg("community_pins_seed_failed")
		}
	}

	// 2. Index inversé user:public_comms:{user_id} (paginé par lots de 10 000)
	batchSize := variables.CommunityRecoMembershipSeedBatchSz
	offset := 0
	totalMemberships := 0

	for {
		batch, errBatch := postgres.FuncLoadActivePublicCommunityMemberships(ctx, batchSize, offset)
		if errBatch != nil {
			// Error already wrapped by FuncLoadActivePublicCommunityMemberships; propagate it without wrapping again.
			return errBatch
		}
		if len(batch) == 0 {
			break
		}

		grouped := make(map[int64][]int64)
		for _, rec := range batch {
			if rec.UserID > 0 && rec.ConversationID > 0 {
				grouped[rec.UserID] = append(grouped[rec.UserID], rec.ConversationID)
			}
		}
		if errWrite := AddUserPublicCommunitiesBatch(ctx, grouped); errWrite != nil {
			numan_log.Warn(ctx).Err(errWrite).Dep(numan_log.DepRedis).Count(len(batch)).Int("offset", offset).Msg("user_public_communities_batch_seed_failed")
		}

		totalMemberships += len(batch)
		offset += len(batch)
		if len(batch) < batchSize {
			break
		}
	}

	numan_log.Info(ctx).
		Int("pins_seeded", len(activePins)).
		Int("memberships_seeded", totalMemberships).
		Msg("community_recommendations_seeding_completed")

	// 3. Déclenchement non-bloquant du premier calcul global des scores
	communityRecoHookMu.RLock()
	hook := communityRecoInitHook
	communityRecoHookMu.RUnlock()
	if hook != nil {
		go func() {
			hook(context.Background())
		}()
	}

	return nil
}

// SeedArticles charge tous les articles actifs depuis PostgreSQL L3 vers l'index Redis L1 persistant (TTL 0) et synchronise MongoDB L2.
func SeedArticles(ctx context.Context) error {
	// Error already wrapped by seedArticles; propagate it without wrapping again.
	return seedArticles(ctx)
}

func seedArticles(ctx context.Context) error {
	numan_log.Info(ctx).Dep(numan_log.DepPostgres).Msg("articles_seeding_started")

	activeArticles, errPg := postgres.FuncLoadActiveArticles(ctx)
	if errPg != nil {
		// Error already wrapped by FuncLoadActiveArticles; propagate it without wrapping again.
		return errPg
	}

	if errCache := object_cache_service.SetArticlesBatchInCache(ctx, activeArticles); errCache != nil {
		// Error already wrapped by SetArticlesBatchInCache; propagate it without wrapping again.
		return errCache
	}

	for _, art := range activeArticles {
		if mongo.Articles != nil && mongo.Articles.DB != nil {
			if errMongo := mongo.MongoUpsertArticle(ctx, art); errMongo != nil {
				numan_log.Warn(ctx).Err(errMongo).Dep(numan_log.DepMongo).Entity("article", art.ID).Msg("article_mongo_sync_failed")
			}
		}
	}

	numan_log.Info(ctx).Dep(numan_log.DepRedis).Count(len(activeArticles)).Msg("articles_seeding_completed")
	return nil
}

// ############################################################################
// # AMORÇAGE DU USER CACHE (TIMELINES)
// ############################################################################

// SeedUserCache reconstruit les chronologies des profils utilisateurs (ZSETs L1).
func SeedUserCache(ctx context.Context) error {
	backgroundCtx := context.Background()
	paginationLimit := 10000
	paginationOffset := 0

	numan_log.Info(ctx).Msg("user_cache_timelines_seeding_started")

	for {
		timelineSeedsFromPg, errPg := postgres.FuncLoadTimelineSeedPaginated(ctx, paginationLimit, paginationOffset)
		if errPg != nil {
			numan_log.Warn(ctx).Err(errPg).Dep(numan_log.DepPostgres).Msg("user_cache_timelines_load_failed")
			break
		}

		for _, timelineRecord := range timelineSeedsFromPg {
			err := AddPostToUserProfile(backgroundCtx, timelineRecord.UserID, timelineRecord.PostID, float64(domain.TimeToMillis(timelineRecord.CreatedAt)))
			if err != nil {
				numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).PostID(timelineRecord.PostID).Msg("user_cache_timeline_add_failed")
				continue
			}
		}

		paginationOffset += len(timelineSeedsFromPg)
		if len(timelineSeedsFromPg) < paginationLimit {
			break
		}
	}

	numan_log.Info(ctx).Count(paginationOffset).Msg("user_cache_timelines_seeding_completed")
	return nil
}

// SeedSpeedRelations reconstruit intégralement le graphe relationnel non-nul (state != 0)
// dans SpeedRelations (TTL=0) et pose le marqueur de complétude uniquement après succès total.
func SeedSpeedRelations(ctx context.Context) error {
	const paginationLimit = 2000
	numan_log.Info(ctx).Msg("speed_cache_relations_seeding_started")
	offsetRelations := 0
	for {
		relationsBatchFromPg, errPg := postgres.FuncLoadRelationsPaginated(ctx, paginationLimit, offsetRelations)
		if errPg != nil {
			numan_log.Warn(ctx).Err(errPg).Dep(numan_log.DepPostgres).Msg("speed_cache_relations_load_failed")
			return errPg
		}

		for _, relationRecord := range relationsBatchFromPg {
			if relationRecord.State == variables.RelationStateNone {
				continue
			}
			if err := UpdateRelationState(ctx, relationRecord.TargetID, relationRecord.CallerID, relationRecord.State, domain.TimeToMillis(relationRecord.CreatedAt)); err != nil {
				numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Int64("caller_id", relationRecord.CallerID).TargetUserID(relationRecord.TargetID).Msg("speed_cache_relation_update_failed")
				return err
			}
		}

		offsetRelations += len(relationsBatchFromPg)
		if len(relationsBatchFromPg) < paginationLimit {
			break
		}
	}
	if errReady := MarkSpeedRelationsReady(ctx); errReady != nil {
		numan_log.Warn(ctx).Err(errReady).Dep(numan_log.DepRedis).Msg("speed_relations_readiness_mark_failed")
		return errReady
	}
	numan_log.Info(ctx).Count(offsetRelations).Msg("speed_cache_relations_seeding_completed")
	return nil
}

// SeedPasskeyUsersSet reconstruit intégralement le SET global Tier 1 Core passkey:users_with_passkeys (TTL=0)
// depuis PostgreSQL et pose son marqueur de complétude uniquement après reconstruction complète.
func SeedPasskeyUsersSet(ctx context.Context) error {
	if redis.PasskeyUsersSet == nil || !redis.PasskeyUsersSet.IsReady() {
		return redis.ErrNotInitialized
	}
	const paginationLimit = 2000
	numan_log.Info(ctx).Msg("passkey_users_set_seeding_started")

	offset := 0
	total := 0
	for {
		userIDs, errPg := postgres.FuncLoadPasskeyUserIDsPaginated(ctx, paginationLimit, offset)
		if errPg != nil {
			numan_log.Warn(ctx).Err(errPg).Dep(numan_log.DepPostgres).Msg("passkey_users_set_load_failed")
			return errPg
		}
		if len(userIDs) > 0 {
			members := make([]any, len(userIDs))
			for i, uid := range userIDs {
				members[i] = uid
			}
			if errAdd := redis.PasskeyUsersSet.SAdd(ctx, "global", members...); errAdd != nil {
				numan_log.Warn(ctx).Err(errAdd).Dep(numan_log.DepRedis).Msg("passkey_users_set_sadd_failed")
				return errAdd
			}
			total += len(userIDs)
		}
		offset += len(userIDs)
		if len(userIDs) < paginationLimit {
			break
		}
	}

	if errReady := object_cache_service.MarkPasskeyUsersSetReady(ctx); errReady != nil {
		numan_log.Warn(ctx).Err(errReady).Dep(numan_log.DepRedis).Msg("passkey_users_set_readiness_mark_failed")
		return errReady
	}
	numan_log.Info(ctx).Count(total).Msg("passkey_users_set_seeding_completed")
	return nil
}

// SeedBanEvasionBlacklists reconstruit intégralement les Redis Sets Tier 1 Core (TTL=0, encodage binaire 32B)
// des blacklists anti-réinscription (emails, téléphones, appareils, certifications) depuis PostgreSQL
// et ne pose le marqueur autoritaire de complétude qu'après reconstruction intégrale sans erreur (NL-6).
func SeedBanEvasionBlacklists(ctx context.Context) error {
	if redis.BanEvasionIdentityBlacklist == nil || !redis.BanEvasionIdentityBlacklist.IsReady() {
		return redis.ErrNotInitialized
	}
	const pageSize = 5000
	nowMs := domain.NowMillis()
	numan_log.Info(ctx).Msg("ban_evasion_blacklists_seeding_started")

	total := 0

	// 1. Emails & téléphones bannis (moderation.stegano_bans)
	for offset := 0; ; offset += pageSize {
		rows, errPg := postgres.FuncLoadActiveBannedIdentitiesPaginated(ctx, nowMs, pageSize, offset)
		if errPg != nil {
			return errPg
		}
		if len(rows) > 0 {
			emails := make([]any, 0, len(rows))
			phones := make([]any, 0, len(rows))
			for _, r := range rows {
				if m := encodeBlacklistMember(r.EmailHash); m != "" {
					emails = append(emails, m)
				}
				if m := encodeBlacklistMember(r.PhoneHash); m != "" {
					phones = append(phones, m)
				}
			}
			if len(emails) > 0 {
				if errAdd := redis.BanEvasionIdentityBlacklist.SAdd(ctx, variables.BanEvasionSetEmail, emails...); errAdd != nil {
					return errAdd
				}
				total += len(emails)
			}
			if len(phones) > 0 {
				if errAdd := redis.BanEvasionIdentityBlacklist.SAdd(ctx, variables.BanEvasionSetPhone, phones...); errAdd != nil {
					return errAdd
				}
				total += len(phones)
			}
		}
		if len(rows) < pageSize {
			break
		}
	}

	// 2. Appareils bannis (moderation.banned_devices)
	for offset := 0; ; offset += pageSize {
		rows, errPg := postgres.FuncLoadActiveBannedDevicesPaginated(ctx, nowMs, pageSize, offset)
		if errPg != nil {
			return errPg
		}
		if len(rows) > 0 {
			grouped := make(map[string][]any, 2)
			for _, r := range rows {
				if m := encodeBlacklistMember(r.DeviceHash); m != "" {
					k := deviceSetKey(r.DeviceType)
					grouped[k] = append(grouped[k], m)
				}
			}
			for k, members := range grouped {
				if errAdd := redis.BanEvasionIdentityBlacklist.SAdd(ctx, k, members...); errAdd != nil {
					return errAdd
				}
				total += len(members)
			}
		}
		if len(rows) < pageSize {
			break
		}
	}

	// 3. Certifications bannies (moderation.banned_certifications)
	for offset := 0; ; offset += pageSize {
		rows, errPg := postgres.FuncLoadActiveBannedCertificationsPaginated(ctx, nowMs, pageSize, offset)
		if errPg != nil {
			return errPg
		}
		if len(rows) > 0 {
			certs := make([]any, 0, len(rows))
			for _, h := range rows {
				if m := encodeBlacklistMember(h); m != "" {
					certs = append(certs, m)
				}
			}
			if len(certs) > 0 {
				if errAdd := redis.BanEvasionIdentityBlacklist.SAdd(ctx, variables.BanEvasionSetCert, certs...); errAdd != nil {
					return errAdd
				}
				total += len(certs)
			}
		}
		if len(rows) < pageSize {
			break
		}
	}

	if errReady := MarkBanEvasionBlacklistReady(ctx); errReady != nil {
		numan_log.Warn(ctx).Err(errReady).Dep(numan_log.DepRedis).Msg("ban_evasion_blacklists_readiness_mark_failed")
		return errReady
	}
	numan_log.Info(ctx).Count(total).Msg("ban_evasion_blacklists_seeding_completed")
	return nil
}
