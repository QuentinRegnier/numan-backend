package cache_service

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/repost_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

const repostsRehydrationCap = 5000

// ############################################################################
// # 1. OBJECT CACHE L1 DES ALIAS DE REPUBLICATIONS (ANTI-CHAÎNE O(1))
// ############################################################################

func SetRepostInObjectCache(ctx context.Context, payload repost_models.RepostPayload) error {
	if err := payload.Validate(); err != nil {
		return err
	}
	if redis.RepostObjects == nil || !redis.RepostObjects.IsReady() {
		return nil
	}
	return redis.RepostObjects.SetObject(ctx, payload.ID, payload)
}

func GetRepostFromObjectCache(ctx context.Context, repostID int64) (repost_models.RepostPayload, error) {
	if repostID <= 0 || redis.RepostObjects == nil || !redis.RepostObjects.IsReady() {
		return repost_models.RepostPayload{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Republication absente du cache L1.", nil)
	}
	var payload repost_models.RepostPayload
	if err := redis.RepostObjects.GetObject(ctx, repostID, &payload); err != nil {
		return repost_models.RepostPayload{}, err
	}
	return payload, nil
}

func DeleteRepostFromObjectCache(ctx context.Context, repostID int64) error {
	if repostID <= 0 || redis.RepostObjects == nil || !redis.RepostObjects.IsReady() {
		return nil
	}
	return redis.RepostObjects.DeleteObject(ctx, repostID)
}

// ResolveRootPostIDCascade applique la règle anti-chaîne :
// si postOrRepostID correspond à un repost existant (L1 -> L2 -> L3), retourne son OriginalPostID racine.
// Sinon, retourne postOrRepostID inchangé.
func ResolveRootPostIDCascade(ctx context.Context, postOrRepostID int64) int64 {
	if postOrRepostID <= 0 {
		return postOrRepostID
	}

	// 1. L1 Redis Object Cache
	if rp, err := GetRepostFromObjectCache(ctx, postOrRepostID); err == nil && rp.OriginalPostID > 0 && rp.DeletedAt == nil {
		return rp.OriginalPostID
	}

	// 2. L2 MongoDB
	if mongo.Reposts != nil && mongo.Reposts.DB != nil {
		if rp, err := mongo.MongoGetRepostByID(ctx, postOrRepostID); err == nil && rp.OriginalPostID > 0 && rp.DeletedAt == nil {
			_ = SetRepostInObjectCache(ctx, rp)
			return rp.OriginalPostID
		}
	}

	// 3. L3 PostgreSQL
	if rp, err := postgres.FuncGetRepostByID(ctx, postOrRepostID); err == nil && rp.OriginalPostID > 0 && rp.DeletedAt == nil {
		_ = SetRepostInObjectCache(ctx, rp)
		return rp.OriginalPostID
	}

	return postOrRepostID
}

// ############################################################################
// # 2. IDEMPOTENCE O(1) L1 (PostRepostsSet) + AUTO-RÉHYDRATATION L2/L3
// ############################################################################

func ensurePostRepostsSetRehydrated(ctx context.Context, originalPostID int64) (truncated bool) {
	if redis.PostRepostsSet == nil || !redis.PostRepostsSet.IsReady() {
		return false
	}
	exists, err := redis.PostRepostsSet.Exists(ctx, originalPostID)
	if err == nil && exists {
		return false
	}

	var userIDs []int64
	if mongo.Reposts != nil && mongo.Reposts.DB != nil {
		if ids, errM := mongo.MongoLoadPostReposters(ctx, originalPostID, repostsRehydrationCap); errM == nil && len(ids) > 0 {
			userIDs = ids
		}
	}
	if len(userIDs) == 0 {
		if ids, errPG := postgres.FuncLoadPostReposters(ctx, originalPostID, repostsRehydrationCap); errPG == nil && len(ids) > 0 {
			userIDs = ids
		}
	}
	if len(userIDs) == 0 {
		return false
	}

	members := make([]any, 0, len(userIDs))
	for _, uid := range userIDs {
		members = append(members, uid)
	}
	if errAdd := redis.PostRepostsSet.SAdd(ctx, originalPostID, members...); errAdd != nil {
		numan_log.Warn(ctx).Err(errAdd).Dep(numan_log.DepRedis).PostID(originalPostID).Msg("repost_idempotency_rehydrate_failed")
	} else {
		_ = redis.PostRepostsSet.RefreshTTL(ctx, originalPostID)
	}
	return len(userIDs) >= repostsRehydrationCap
}

func hasUserRepostedInStorage(ctx context.Context, originalPostID, userID int64) bool {
	if mongo.Reposts != nil && mongo.Reposts.DB != nil {
		if ok, err := mongo.MongoHasUserReposted(ctx, originalPostID, userID); err == nil {
			return ok
		}
	}
	if _, err := postgres.FuncGetUserRepostForPost(ctx, userID, originalPostID); err == nil {
		return true
	}
	return false
}

// TryAddRepostIdempotency garantit l'unicité (user_id, original_post_id) en O(1) L1 (avec réhydratation L2/L3).
// Retourne true si l'ajout est nouveau, false si l'utilisateur a déjà republié ce post.
func TryAddRepostIdempotency(ctx context.Context, originalPostID, userID int64) bool {
	if originalPostID <= 0 || userID <= 0 {
		return false
	}
	if redis.PostRepostsSet == nil || !redis.PostRepostsSet.IsReady() {
		return !hasUserRepostedInStorage(ctx, originalPostID, userID)
	}
	truncated := ensurePostRepostsSetRehydrated(ctx, originalPostID)
	added, err := redis.PostRepostsSet.SAddCount(ctx, originalPostID, userID)
	if err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).PostID(originalPostID).TargetUserID(userID).Msg("repost_idempotency_sadd_failed")
		return !hasUserRepostedInStorage(ctx, originalPostID, userID)
	}
	_ = redis.PostRepostsSet.RefreshTTL(ctx, originalPostID)
	if added == 0 {
		return false
	}
	if truncated && hasUserRepostedInStorage(ctx, originalPostID, userID) {
		return false
	}
	return true
}

// TryRemoveRepostIdempotency retire l'utilisateur du SET d'idempotence.
// Retourne true si la republication existait et a été retirée, false sinon.
func TryRemoveRepostIdempotency(ctx context.Context, originalPostID, userID int64) bool {
	if originalPostID <= 0 || userID <= 0 {
		return false
	}
	if redis.PostRepostsSet == nil || !redis.PostRepostsSet.IsReady() {
		return hasUserRepostedInStorage(ctx, originalPostID, userID)
	}
	truncated := ensurePostRepostsSetRehydrated(ctx, originalPostID)
	removed, err := redis.PostRepostsSet.SRemCount(ctx, originalPostID, userID)
	if err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).PostID(originalPostID).TargetUserID(userID).Msg("repost_idempotency_srem_failed")
		return hasUserRepostedInStorage(ctx, originalPostID, userID)
	}
	if removed > 0 {
		return true
	}
	if truncated {
		return hasUserRepostedInStorage(ctx, originalPostID, userID)
	}
	return false
}

// HasUserReposted vérifie en O(1) L1 (avec fallback L2/L3) si userID a republié originalPostID.
func HasUserReposted(ctx context.Context, originalPostID, userID int64) bool {
	if originalPostID <= 0 || userID <= 0 {
		return false
	}
	if redis.PostRepostsSet != nil && redis.PostRepostsSet.IsReady() {
		exists, err := redis.PostRepostsSet.Exists(ctx, originalPostID)
		if err == nil && exists {
			isMember, errMem := redis.PostRepostsSet.SIsMember(ctx, originalPostID, userID)
			if errMem == nil {
				return isMember
			}
		}
	}
	return false
}

// ############################################################################
// # 3. INDEXATION DU PROFIL UTILISATEUR (user_reposts_index — L1/L2/L3)
// ############################################################################

func formatUserRepostMember(repostID, originalPostID int64) string {
	return fmt.Sprintf("%d:%d", repostID, originalPostID)
}

func parseUserRepostMember(raw string) (repostID int64, originalPostID int64, ok bool) {
	if raw == "" || raw == variables.UserRepostsEmptyMarker {
		return 0, 0, false
	}
	parts := strings.SplitN(raw, ":", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	rid, err1 := strconv.ParseInt(parts[0], 10, 64)
	pid, err2 := strconv.ParseInt(parts[1], 10, 64)
	if err1 != nil || err2 != nil || rid <= 0 || pid <= 0 {
		return 0, 0, false
	}
	return rid, pid, true
}

func AddRepostToUserIndex(ctx context.Context, userID, repostID, originalPostID, createdAtMs int64) error {
	if userID <= 0 || repostID <= 0 || originalPostID <= 0 {
		return nil
	}
	if redis.UserRepostsIndex == nil || !redis.UserRepostsIndex.IsReady() {
		return nil
	}
	_ = redis.UserRepostsIndex.ZRem(ctx, userID, variables.UserRepostsEmptyMarker)
	return redis.UserRepostsIndex.ZAdd(ctx, userID, float64(createdAtMs), formatUserRepostMember(repostID, originalPostID))
}

func RemoveRepostFromUserIndex(ctx context.Context, userID, repostID, originalPostID int64) error {
	if userID <= 0 || redis.UserRepostsIndex == nil || !redis.UserRepostsIndex.IsReady() {
		return nil
	}
	if repostID > 0 && originalPostID > 0 {
		return redis.UserRepostsIndex.ZRem(ctx, userID, formatUserRepostMember(repostID, originalPostID))
	}
	if originalPostID <= 0 {
		return nil
	}
	// Fallback si seul originalPostID est connu : retire toute entrée pointant vers originalPostID
	members, err := redis.UserRepostsIndex.ZRevRange(ctx, userID, 0, -1)
	if err != nil || len(members) == 0 {
		return err
	}
	var toRemove []any
	for _, m := range members {
		_, pid, ok := parseUserRepostMember(m)
		if ok && pid == originalPostID {
			toRemove = append(toRemove, m)
		}
	}
	if len(toRemove) > 0 {
		return redis.UserRepostsIndex.ZRem(ctx, userID, toRemove...)
	}
	return nil
}

func MarkUserRepostsEmpty(ctx context.Context, userID int64) error {
	if userID <= 0 || redis.UserRepostsIndex == nil || !redis.UserRepostsIndex.IsReady() {
		return nil
	}
	return redis.UserRepostsIndex.ZAdd(ctx, userID, 0, variables.UserRepostsEmptyMarker)
}

// GetUserRepostsCascade lit l'onglet Reposts d'un utilisateur en suivant la cascade stricte :
// L1 Redis ZSET (user_reposts_index) -> fallback L2 MongoDB -> fallback L3 PostgreSQL avec réhydratation asynchrone L1.
func GetUserRepostsCascade(ctx context.Context, userID, offset, limit int64, force bool) ([]repost_models.RepostIndexEntry, error) {
	if userID <= 0 {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de l'utilisateur cible doit être strictement positif.", nil)
	}
	if limit <= 0 {
		limit = 20
	}
	if offset < 0 {
		offset = 0
	}

	// 1. L1 Redis ZSET
	if !force && redis.UserRepostsIndex != nil && redis.UserRepostsIndex.IsReady() {
		exists, errEx := redis.UserRepostsIndex.Exists(ctx, userID)
		if errEx == nil && exists {
			zItems, errRange := redis.UserRepostsIndex.ZRevRangeWithScores(ctx, userID, offset, offset+limit-1)
			if errRange == nil {
				entries := make([]repost_models.RepostIndexEntry, 0, len(zItems))
				for _, z := range zItems {
					raw, okStr := z.Member.(string)
					if !okStr {
						continue
					}
					rid, pid, ok := parseUserRepostMember(raw)
					if !ok {
						continue
					}
					entries = append(entries, repost_models.RepostIndexEntry{
						RepostID:       rid,
						OriginalPostID: pid,
						CreatedAt:      int64(z.Score),
					})
				}
				return entries, nil
			}
			numan_log.Warn(ctx).Err(errRange).Dep(numan_log.DepRedis).TargetUserID(userID).Msg("user_reposts_l1_read_failed")
		}
	}

	// 2. Fallback L2 MongoDB
	if mongo.Reposts != nil && mongo.Reposts.DB != nil {
		mongoItems, errM := mongo.MongoLoadUserReposts(ctx, userID, limit, offset)
		if errM == nil && len(mongoItems) > 0 {
			entries := make([]repost_models.RepostIndexEntry, 0, len(mongoItems))
			for _, item := range mongoItems {
				entries = append(entries, repost_models.RepostIndexEntry{
					RepostID:       item.ID,
					OriginalPostID: item.OriginalPostID,
					CreatedAt:      item.CreatedAt,
				})
				_ = AddRepostToUserIndex(ctx, userID, item.ID, item.OriginalPostID, item.CreatedAt)
				_ = SetRepostInObjectCache(ctx, item)
			}
			return entries, nil
		}
	}

	// 3. Fallback L3 PostgreSQL
	pgItems, errPG := postgres.FuncLoadUserRepostsKeyset(ctx, userID, int(limit), int(offset))
	if errPG != nil {
		return nil, errPG
	}
	if len(pgItems) == 0 {
		if offset == 0 {
			_ = MarkUserRepostsEmpty(ctx, userID)
		}
		return []repost_models.RepostIndexEntry{}, nil
	}

	entries := make([]repost_models.RepostIndexEntry, 0, len(pgItems))
	for _, item := range pgItems {
		entries = append(entries, repost_models.RepostIndexEntry{
			RepostID:       item.ID,
			OriginalPostID: item.OriginalPostID,
			CreatedAt:      item.CreatedAt,
		})
		_ = AddRepostToUserIndex(ctx, userID, item.ID, item.OriginalPostID, item.CreatedAt)
		_ = SetRepostInObjectCache(ctx, item)
	}
	return entries, nil
}

// ############################################################################
// # 4. TAGS TECHNIQUES CÉLÉBRITÉS (user:<B_id> — Fan-out-on-Read VIP)
// ############################################################################

// FormatVIPRepostTag retourne le tag technique d'identité célébrité `user:<B_id>`.
func FormatVIPRepostTag(actorID int64) string {
	return fmt.Sprintf("%s%d", variables.VIPRepostTagPrefix, actorID)
}

// InjectVIPRepostTag injecte dynamiquement le tag `user:<B_id>` dans l'index de tags du post original A
// (TagPosts, TrendTagDaily, TrendTagWeekly) et l'enregistre dans PostVIPRepostTags pour purge propre.
func InjectVIPRepostTag(ctx context.Context, post post_models.PostPayload, actorID int64, nowMs int64) error {
	if post.ID <= 0 || actorID <= 0 {
		return nil
	}
	if post.Visibility != variables.PostVisibilityAll {
		return nil
	}

	vipTag := FormatVIPRepostTag(actorID)
	normLang := variables.NormalizeLangForCache(post.Lang)
	postIDStr := strconv.FormatInt(post.ID, 10)
	if nowMs <= 0 {
		nowMs = domain.NowMillis()
	}
	nowTime := domain.MillisToTime(nowMs)
	bucketDate := nowTime.Format("20060102")
	year, week := nowTime.ISOWeek()
	bucketWeek := fmt.Sprintf("%dW%02d", year, week)
	score := float64(nowMs)

	if redis.TagPosts != nil && redis.TagPosts.IsReady() {
		_ = redis.TagPosts.ZAddWithCap(ctx, variables.TagIndexSubKey(normLang, vipTag), score, postIDStr, variables.MaxPostsPerTagInRAM)
		_ = redis.TagPosts.ZAddWithCap(ctx, vipTag, score, postIDStr, variables.MaxPostsPerTagInRAM)
	}
	if redis.TrendTagDaily != nil && redis.TrendTagDaily.IsReady() {
		_ = redis.TrendTagDaily.ZAddWithCap(ctx, variables.TrendTagDailySubKey(normLang, vipTag, bucketDate), 1.0, postIDStr, variables.TDDMaxZSET)
		_ = redis.TrendTagDaily.ZAddWithCap(ctx, fmt.Sprintf("%s:%s", vipTag, bucketDate), 1.0, postIDStr, variables.TDDMaxZSET)
	}
	if redis.TrendTagWeekly != nil && redis.TrendTagWeekly.IsReady() {
		_ = redis.TrendTagWeekly.ZAddWithCap(ctx, variables.TrendTagWeeklySubKey(normLang, vipTag, bucketWeek), 1.0, postIDStr, variables.TDDMaxZSET)
		_ = redis.TrendTagWeekly.ZAddWithCap(ctx, fmt.Sprintf("%s:%s", vipTag, bucketWeek), 1.0, postIDStr, variables.TDDMaxZSET)
	}
	if redis.PostVIPRepostTags != nil && redis.PostVIPRepostTags.IsReady() {
		_ = redis.PostVIPRepostTags.SAdd(ctx, post.ID, actorID)
		_ = redis.PostVIPRepostTags.RefreshTTL(ctx, post.ID)
	}
	return nil
}

// RemoveVIPRepostTag retire proprement le tag `user:<B_id>` de tous les index de tags du post A.
func RemoveVIPRepostTag(ctx context.Context, post post_models.PostPayload, actorID int64) error {
	if post.ID <= 0 || actorID <= 0 {
		return nil
	}
	vipTag := FormatVIPRepostTag(actorID)
	normLang := variables.NormalizeLangForCache(post.Lang)
	postIDStr := strconv.FormatInt(post.ID, 10)

	nowTime := domain.NowTime()
	createdTime := domain.MillisToTime(post.CreatedAt)
	if createdTime.IsZero() {
		createdTime = nowTime
	}

	dates := []string{nowTime.Format("20060102"), nowTime.AddDate(0, 0, -1).Format("20060102"), createdTime.Format("20060102")}
	y1, w1 := nowTime.ISOWeek()
	y2, w2 := createdTime.ISOWeek()
	weeks := []string{fmt.Sprintf("%dW%02d", y1, w1), fmt.Sprintf("%dW%02d", y2, w2)}

	if redis.TagPosts != nil && redis.TagPosts.IsReady() {
		_ = redis.TagPosts.ZRem(ctx, variables.TagIndexSubKey(normLang, vipTag), postIDStr)
		_ = redis.TagPosts.ZRem(ctx, vipTag, postIDStr)
	}
	if redis.TrendTagDaily != nil && redis.TrendTagDaily.IsReady() {
		for _, d := range dates {
			_ = redis.TrendTagDaily.ZRem(ctx, variables.TrendTagDailySubKey(normLang, vipTag, d), postIDStr)
			_ = redis.TrendTagDaily.ZRem(ctx, fmt.Sprintf("%s:%s", vipTag, d), postIDStr)
		}
	}
	if redis.TrendTagWeekly != nil && redis.TrendTagWeekly.IsReady() {
		for _, w := range weeks {
			_ = redis.TrendTagWeekly.ZRem(ctx, variables.TrendTagWeeklySubKey(normLang, vipTag, w), postIDStr)
			_ = redis.TrendTagWeekly.ZRem(ctx, fmt.Sprintf("%s:%s", vipTag, w), postIDStr)
		}
	}
	if redis.PostVIPRepostTags != nil && redis.PostVIPRepostTags.IsReady() {
		_ = redis.PostVIPRepostTags.SRem(ctx, post.ID, actorID)
	}
	return nil
}

// PurgeVIPRepostTagsForPost retire tous les tags `user:<B_id>` associés à un post supprimé ou masqué.
func PurgeVIPRepostTagsForPost(ctx context.Context, post post_models.PostPayload) {
	if post.ID <= 0 || redis.PostVIPRepostTags == nil || !redis.PostVIPRepostTags.IsReady() {
		return
	}
	members, err := redis.PostVIPRepostTags.SMembers(ctx, post.ID)
	if err != nil || len(members) == 0 {
		return
	}
	for _, m := range members {
		actorID, errParse := strconv.ParseInt(m, 10, 64)
		if errParse != nil || actorID <= 0 {
			continue
		}
		_ = RemoveVIPRepostTag(ctx, post, actorID)
	}
	_ = redis.PostVIPRepostTags.DeleteObject(ctx, post.ID)
}
