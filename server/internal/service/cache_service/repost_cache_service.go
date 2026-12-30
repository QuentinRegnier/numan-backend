package cache_service

import (
	"context"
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
	return setRepostInObjectCacheValidated(ctx, payload)
}

// SetRepostInObjectCacheValidated stocke un RepostPayload déjà validé sans re-exécuter Validate().
func SetRepostInObjectCacheValidated(ctx context.Context, payload repost_models.RepostPayload) error {
	return setRepostInObjectCacheValidated(ctx, payload)
}

func setRepostInObjectCacheValidated(ctx context.Context, payload repost_models.RepostPayload) error {
	if redis.RepostObjects == nil || !redis.RepostObjects.IsReady() {
		return nil
	}
	return redis.RepostObjects.SetObjectInt64(ctx, payload.ID, payload)
}

func GetRepostFromObjectCache(ctx context.Context, repostID int64) (repost_models.RepostPayload, error) {
	if repostID <= 0 || redis.RepostObjects == nil || !redis.RepostObjects.IsReady() {
		return repost_models.RepostPayload{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Republication absente du cache L1.", nil)
	}
	var payload repost_models.RepostPayload
	if err := redis.RepostObjects.GetObjectInt64(ctx, repostID, &payload); err != nil {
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
	added, err := redis.PostRepostsSet.SAddCountAndRefreshTTL(ctx, originalPostID, userID)
	if err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).PostID(originalPostID).TargetUserID(userID).Msg("repost_idempotency_sadd_failed")
		return !hasUserRepostedInStorage(ctx, originalPostID, userID)
	}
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
		isMember, errMem := redis.PostRepostsSet.SIsMember(ctx, originalPostID, userID)
		if errMem == nil {
			return isMember
		}
	}
	return false
}

// HasUserRepostedSlice vérifie en 1 seul RTT (EVALSHA / pipeline slab) si userID a republié
// chacun des originalPostIDs et retourne une tranche []bool alignée 1:1 sans allocation de map.
func HasUserRepostedSlice(ctx context.Context, originalPostIDs []int64, userID int64) []bool {
	n := len(originalPostIDs)
	if n == 0 {
		return nil
	}
	flags := make([]bool, n)
	if userID <= 0 || redis.PostRepostsSet == nil || !redis.PostRepostsSet.IsReady() {
		return flags
	}
	res, err := redis.PostRepostsSet.SIsMemberSameMemberBatchInt64(ctx, originalPostIDs, userID)
	if err != nil {
		for i, pid := range originalPostIDs {
			flags[i] = HasUserReposted(ctx, pid, userID)
		}
		return flags
	}
	return res
}

// HasUserRepostedBatch vérifie en 1 seul RTT (EVALSHA / pipeline slab) si userID a republié chacun des originalPostIDs.
func HasUserRepostedBatch(ctx context.Context, originalPostIDs []int64, userID int64) map[int64]bool {
	out := make(map[int64]bool, len(originalPostIDs))
	if userID <= 0 || len(originalPostIDs) == 0 || redis.PostRepostsSet == nil || !redis.PostRepostsSet.IsReady() {
		return out
	}
	flags, err := redis.PostRepostsSet.SIsMemberSameMemberBatchInt64(ctx, originalPostIDs, userID)
	if err != nil {
		for _, pid := range originalPostIDs {
			out[pid] = HasUserReposted(ctx, pid, userID)
		}
		return out
	}
	for i, pid := range originalPostIDs {
		if flags[i] {
			out[pid] = true
		}
	}
	return out
}

// ############################################################################
// # 3. INDEXATION DU PROFIL UTILISATEUR (user_reposts_index — L1/L2/L3)
// ############################################################################

func formatUserRepostMember(repostID, originalPostID int64) string {
	var stack [48]byte
	buf := strconv.AppendInt(stack[:0], repostID, 10)
	buf = append(buf, ':')
	buf = strconv.AppendInt(buf, originalPostID, 10)
	return string(buf)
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
	return redis.UserRepostsIndex.ZRemAndAddInt64(ctx, userID, variables.UserRepostsEmptyMarker, float64(createdAtMs), formatUserRepostMember(repostID, originalPostID))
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

	// 1. L1 Redis ZSET (lecture directe sans EXISTS redondant sur les cache hits)
	if !force && redis.UserRepostsIndex != nil && redis.UserRepostsIndex.IsReady() {
		zItems, errRange := redis.UserRepostsIndex.ZRevRangeWithScores(ctx, userID, offset, offset+limit-1)
		if errRange == nil {
			if len(zItems) > 0 {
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
			// ZSET vide : vérifier si la clé existe réellement (marqueur vide / offset hors bornes)
			if exists, errEx := redis.UserRepostsIndex.Exists(ctx, userID); errEx == nil && exists {
				return []repost_models.RepostIndexEntry{}, nil
			}
		} else {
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
	var stack [32]byte
	buf := append(stack[:0], variables.VIPRepostTagPrefix...)
	buf = strconv.AppendInt(buf, actorID, 10)
	return string(buf)
}

func formatISOWeek(year, week int) string {
	var stack [12]byte
	buf := strconv.AppendInt(stack[:0], int64(year), 10)
	buf = append(buf, 'W')
	if week < 10 {
		buf = append(buf, '0')
	}
	buf = strconv.AppendInt(buf, int64(week), 10)
	return string(buf)
}

func formatTagBucketKey(tag, bucket string) string {
	var stack [64]byte
	buf := append(stack[:0], tag...)
	buf = append(buf, ':')
	buf = append(buf, bucket...)
	return string(buf)
}

func appendUniqueString(dst []string, val string) []string {
	for _, existing := range dst {
		if existing == val {
			return dst
		}
	}
	return append(dst, val)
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
	bucketWeek := formatISOWeek(year, week)
	score := float64(nowMs)

	if redis.TagPosts != nil && redis.TagPosts.IsReady() {
		_ = redis.TagPosts.ZAddWithCap(ctx, variables.TagIndexSubKey(normLang, vipTag), score, postIDStr, variables.MaxPostsPerTagInRAM)
		_ = redis.TagPosts.ZAddWithCap(ctx, vipTag, score, postIDStr, variables.MaxPostsPerTagInRAM)
	}
	if redis.TrendTagDaily != nil && redis.TrendTagDaily.IsReady() {
		_ = redis.TrendTagDaily.ZAddWithCap(ctx, variables.TrendTagDailySubKey(normLang, vipTag, bucketDate), 1.0, postIDStr, variables.TDDMaxZSET)
		_ = redis.TrendTagDaily.ZAddWithCap(ctx, formatTagBucketKey(vipTag, bucketDate), 1.0, postIDStr, variables.TDDMaxZSET)
	}
	if redis.TrendTagWeekly != nil && redis.TrendTagWeekly.IsReady() {
		_ = redis.TrendTagWeekly.ZAddWithCap(ctx, variables.TrendTagWeeklySubKey(normLang, vipTag, bucketWeek), 1.0, postIDStr, variables.TDDMaxZSET)
		_ = redis.TrendTagWeekly.ZAddWithCap(ctx, formatTagBucketKey(vipTag, bucketWeek), 1.0, postIDStr, variables.TDDMaxZSET)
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
	// Fast-path O(1) : si l'utilisateur n'a pas posé de tag VIP sur ce post, aucun ZREM nécessaire (13 RTT -> 1 RTT).
	if redis.PostVIPRepostTags != nil && redis.PostVIPRepostTags.IsReady() {
		removed, err := redis.PostVIPRepostTags.SRemCount(ctx, post.ID, actorID)
		if err == nil && removed == 0 {
			return nil
		}
	}

	vipTag := FormatVIPRepostTag(actorID)
	normLang := variables.NormalizeLangForCache(post.Lang)
	postIDStr := strconv.FormatInt(post.ID, 10)

	nowTime := domain.NowTime()
	createdTime := domain.MillisToTime(post.CreatedAt)
	if createdTime.IsZero() {
		createdTime = nowTime
	}

	var dateBuf [3]string
	dates := appendUniqueString(dateBuf[:0], nowTime.Format("20060102"))
	dates = appendUniqueString(dates, nowTime.AddDate(0, 0, -1).Format("20060102"))
	dates = appendUniqueString(dates, createdTime.Format("20060102"))

	y1, w1 := nowTime.ISOWeek()
	y2, w2 := createdTime.ISOWeek()
	var weekBuf [2]string
	weeks := appendUniqueString(weekBuf[:0], formatISOWeek(y1, w1))
	weeks = appendUniqueString(weeks, formatISOWeek(y2, w2))

	if redis.TagPosts != nil && redis.TagPosts.IsReady() {
		_ = redis.TagPosts.ZRemBatch(ctx, []string{variables.TagIndexSubKey(normLang, vipTag), vipTag}, postIDStr)
	}
	if redis.TrendTagDaily != nil && redis.TrendTagDaily.IsReady() {
		dailyKeys := make([]string, 0, len(dates)*2)
		for _, d := range dates {
			dailyKeys = append(dailyKeys, variables.TrendTagDailySubKey(normLang, vipTag, d), formatTagBucketKey(vipTag, d))
		}
		_ = redis.TrendTagDaily.ZRemBatch(ctx, dailyKeys, postIDStr)
	}
	if redis.TrendTagWeekly != nil && redis.TrendTagWeekly.IsReady() {
		weeklyKeys := make([]string, 0, len(weeks)*2)
		for _, w := range weeks {
			weeklyKeys = append(weeklyKeys, variables.TrendTagWeeklySubKey(normLang, vipTag, w), formatTagBucketKey(vipTag, w))
		}
		_ = redis.TrendTagWeekly.ZRemBatch(ctx, weeklyKeys, postIDStr)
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
