package cache_service

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"go.mongodb.org/mongo-driver/bson"
)

// ############################################################################
// # MOTEUR DE RECOMMANDATION ET CLASSEMENTS (MOST CACHE)
// ############################################################################

// computeMediaCount extrait le nombre réel de médias attachés à une publication.
func computeMediaCount(postPayload post_models.PostPayload) int {
	if len(postPayload.MediaIDs) > 0 {
		return len(postPayload.MediaIDs)
	}
	if postPayload.HasMedia {
		return 1
	}
	return 0
}

// ComputeBoundedPriorityMultiplier calcule un multiplicateur de priorité borné [1.0, 2.5]
// appliqué une seule fois dans le pipeline MOST Cache (évite la double multiplication x45).
func ComputeBoundedPriorityMultiplier(priorityLevel int) float64 {
	switch {
	case priorityLevel <= 0:
		return 1.0
	case priorityLevel == 1:
		return 1.15 // Certifié
	case priorityLevel == 2:
		return 1.35 // Partenaire (VIP)
	case priorityLevel == 3:
		return 1.50 // Modérateur
	default:
		return 1.75 // Admin (borné)
	}
}

// TrackAndCountAuthorPostsInWindow enregistre la publication dans la fenêtre glissante 24h de l'auteur
// et retourne le nombre de publications de cet auteur sur les dernières 24 heures (anti-flood).
// Exécuté en 1 seul RTT atomique via script Lua (ZREMRANGEBYSCORE + ZADD + EXPIRE + ZCARD).
func TrackAndCountAuthorPostsInWindow(ctx context.Context, authorID int64, postID int64, createdAt time.Time) int {
	if authorID <= 0 || !redis.AuthorPostWindows.IsReady() {
		return 1
	}
	now := domain.NowTime()
	cutoffMs := domain.TimeToMillis(now.Add(-variables.AuthorPostWindowTTL))
	createdMs := domain.TimeToMillis(createdAt)
	postIDStr := strconv.FormatInt(postID, 10)

	count, err := redis.AuthorPostWindows.ZWindowTrackAndCount(ctx, authorID, cutoffMs, createdMs, postIDStr, variables.AuthorPostWindowTTL)
	if err != nil || count < 1 {
		if err != nil {
			numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Int64("author_id", authorID).PostID(postID).Msg("author_post_window_track_failed")
		}
		return 1
	}
	return int(count)
}

// UpdatePostRecommendationScore recalcule le score à partir de l'entité déjà chargée en RAM.
func UpdatePostRecommendationScore(ctx context.Context, postPayload post_models.PostPayload) {
	UpdatePostRecommendationScoreWithAuthorLite(ctx, postPayload, nil)
}

// UpdatePostRecommendationScoreWithAuthorLite recalcule le score en réutilisant l'empreinte auteur
// déjà chargée en mémoire lorsque disponible (évite un RTT GetUserLite redondant).
func UpdatePostRecommendationScoreWithAuthorLite(ctx context.Context, postPayload post_models.PostPayload, authorLite *lite_models.UserLiteRequest) {
	if postPayload.Visibility != variables.PostVisibilityAll {
		EvictPostFromPublicTrends(ctx, postPayload)
		return
	}

	updateScoreWithMetricsInternal(
		ctx,
		postPayload.ID,
		postPayload.LikeCount,
		postPayload.CommentCount,
		postPayload.ViewCount,
		computeMediaCount(postPayload),
		domain.MillisToTime(postPayload.CreatedAt),
		postPayload.Hashtags,
		postPayload.IndirectHashtags,
		postPayload.Visibility,
		postPayload.ReportCount,
		postPayload.PriorityLevel,
		variables.NormalizeLangForCache(postPayload.Lang),
		postPayload.UserID,
		authorLite,
	)
}

// EvaluatePostAfterLike force l'insertion du post avec sa valeur absolue dans les classements stricts
// et regroupe toutes les écritures ZSET (strict:likes + tendances) en 1 seul pipeline Redis.
func EvaluatePostAfterLike(ctx context.Context, postPayload post_models.PostPayload) {
	if postPayload.Visibility != variables.PostVisibilityAll {
		EvictPostFromPublicTrends(ctx, postPayload)
		return
	}

	normLang := variables.NormalizeLangForCache(postPayload.Lang)
	postIDStr := strconv.FormatInt(postPayload.ID, 10)
	ops := make([]redis.ZAddWithCapBatchItem, 0, 8+(len(postPayload.Hashtags)+len(postPayload.IndirectHashtags))*6)
	if redis.RankedPosts.IsReady() {
		ops = append(ops, redis.ZAddWithCapBatchItem{
			Collection: redis.RankedPosts,
			ID:         variables.StrictRankSubKey(variables.StrictTypeLikes, normLang),
			Score:      float64(postPayload.LikeCount),
			Member:     postIDStr,
			MaxSize:    variables.MaxStrictElements,
		})
		if normLang == variables.DefaultContentLanguage {
			ops = append(ops, redis.ZAddWithCapBatchItem{
				Collection: redis.RankedPosts,
				ID:         "strict:likes",
				Score:      float64(postPayload.LikeCount),
				Member:     postIDStr,
				MaxSize:    variables.MaxStrictElements,
			})
		}
	}
	ops = appendScoreOpsWithMetrics(
		ctx, ops, domain.NowTime(),
		postPayload.ID, postIDStr, postPayload.LikeCount, postPayload.CommentCount, postPayload.ViewCount,
		computeMediaCount(postPayload), domain.MillisToTime(postPayload.CreatedAt),
		postPayload.Hashtags, postPayload.IndirectHashtags,
		postPayload.Visibility, postPayload.ReportCount, postPayload.PriorityLevel,
		normLang, postPayload.UserID, nil, false, 0, nil, nil,
	)
	if len(ops) == 0 {
		return
	}
	if err := redis.ZAddWithCapBatch(ctx, ops); err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).PostID(postPayload.ID).Msg("strict_likes_ranking_update_failed")
	}
}

// EvaluatePostAfterView force l'insertion du post avec sa valeur absolue dans les classements stricts.
func EvaluatePostAfterView(ctx context.Context, postPayload post_models.PostPayload) {
	if postPayload.Visibility != variables.PostVisibilityAll {
		EvictPostFromPublicTrends(ctx, postPayload)
		return
	}

	normLang := variables.NormalizeLangForCache(postPayload.Lang)
	postIDStr := strconv.FormatInt(postPayload.ID, 10)
	if redis.RankedPosts.IsReady() {
		errRedis := redis.RankedPosts.ZAddWithCap(ctx, variables.StrictRankSubKey(variables.StrictTypeViews, normLang), float64(postPayload.ViewCount), postIDStr, variables.MaxStrictElements)
		if errRedis != nil {
			numan_log.Warn(ctx).Err(errRedis).Dep(numan_log.DepRedis).PostID(postPayload.ID).Msg("strict_views_ranking_update_failed")
		}
		if normLang == variables.DefaultContentLanguage {
			if errLegacy := redis.RankedPosts.ZAddWithCap(ctx, "strict:views", float64(postPayload.ViewCount), postIDStr, variables.MaxStrictElements); errLegacy != nil {
				numan_log.Warn(ctx).Err(errLegacy).Dep(numan_log.DepRedis).PostID(postPayload.ID).Msg("strict_views_legacy_ranking_update_failed")
			}
		}
	}
	UpdatePostRecommendationScore(ctx, postPayload)
}

// ############################################################################
// # LECTURE ET FALLBACKS (L1 -> L2 -> L3)
// ############################################################################

// GetRankedPosts récupère les classements stricts avec auto-bascule sur Mongo/Postgres si hors RAM.
// Paramètre optionnel lang ...int : filtre le magasin linguistique correspondant.
func GetRankedPosts(ctx context.Context, rankType string, offset int64, limit int64, lang ...int) ([]post_models.PostPayload, error) {
	hasLang := len(lang) > 0 && variables.IsSupportedLanguage(lang[0])
	resolvedLang := variables.DefaultContentLanguage
	if hasLang {
		resolvedLang = lang[0]
	}
	cleanType := variables.NormalizeStrictRankType(rankType)

	// Si on dépasse la capacité RAM (MaxStrictElements), on interroge les bases de données froides.
	if offset >= int64(variables.MaxStrictElements) {
		mongoFilter := map[string]any{
			"visibility": variables.PostVisibilityAll,
		}
		if hasLang {
			mongoFilter["lang"] = resolvedLang
		}

		var mongoSort bson.D
		switch cleanType {
		case variables.StrictTypeLikes:
			mongoSort = bson.D{{Key: "like_count", Value: -1}, {Key: "created_at", Value: -1}}
		case variables.StrictTypeViews:
			mongoSort = bson.D{{Key: "view_count", Value: -1}, {Key: "created_at", Value: -1}}
		default:
			mongoSort = bson.D{{Key: "created_at", Value: -1}}
		}

		// TENTATIVE L2 (MongoDB)
		mongoDocuments, errMongo := mongo.Posts.GetPaginated(mongoFilter, mongoSort, offset, limit)
		if errMongo != nil {
			numan_log.Warn(ctx).Err(errMongo).Dep(numan_log.DepMongo).Str("rank_type", rankType).Msg("ranked_posts_l2_fallback_failed")
			// FALLBACK L3 (PostgreSQL)
			if hasLang {
				// Error already wrapped by getPostsFromPostgresPaginated; propagate it without wrapping again.
				return getPostsFromPostgresPaginated(ctx, rankType, offset, limit, resolvedLang)
			}
			// Error already wrapped by getPostsFromPostgresPaginated; propagate it without wrapping again.
			return getPostsFromPostgresPaginated(ctx, rankType, offset, limit)
		}

		var hydratedPosts []post_models.PostPayload
		for _, document := range mongoDocuments {
			var postPayload post_models.PostPayload
			if errStruct := pkg.ToStruct(document, &postPayload); errStruct == nil {
				if postPayload.Visibility == variables.PostVisibilityAll {
					hydratedPosts = append(hydratedPosts, postPayload)
				}
			} else {
				numan_log.Warn(ctx).Err(errStruct).Dep(numan_log.DepMongo).Msg("ranked_posts_bson_decode_failed")
			}
		}
		return hydratedPosts, nil
	}

	// TENTATIVE L1 (RAM) : Lecture du ZSET partitionné par langue, avec fallback legacy si non spécifié
	langSubKey := variables.StrictRankSubKey(cleanType, resolvedLang)
	var langPosts []post_models.PostPayload
	var langErr error
	if hasLang {
		langPosts, langErr = fetchAndHydrateFromCollection(ctx, redis.RankedPosts, langSubKey, offset, limit)
		if langErr == nil && len(langPosts) > 0 {
			return langPosts, nil
		}
	}

	// Lecture sur la partition par défaut ou la sous-clé legacy ("strict:likes", "strict:views", "strict:recent")
	legacySubKey := strings.TrimPrefix(rankType, "most_cache:")
	if legacySubKey != langSubKey || !hasLang {
		posts, err := fetchAndHydrateFromCollection(ctx, redis.RankedPosts, legacySubKey, offset, limit)
		if err == nil && len(posts) > 0 {
			return posts, nil
		}
		if hasLang {
			if langErr != nil {
				// Error already wrapped by fetchAndHydrateFromCollection; propagate it without wrapping again.
				return nil, langErr
			}
			return langPosts, nil
		}
		if err != nil {
			// Error already wrapped by fetchAndHydrateFromCollection; propagate it without wrapping again.
			return nil, err
		}
	}
	if hasLang {
		if langErr != nil {
			// Error already wrapped by fetchAndHydrateFromCollection; propagate it without wrapping again.
			return nil, langErr
		}
		return langPosts, nil
	}
	// Error already wrapped by fetchAndHydrateFromCollection; propagate it without wrapping again.
	return fetchAndHydrateFromCollection(ctx, redis.RankedPosts, langSubKey, offset, limit)
}

// GetTagPosts récupère la timeline d'un hashtag précis (uniquement publications publiques visibility == 0).
// Paramètre optionnel lang ...int : filtre par langue si fourni.
func GetTagPosts(ctx context.Context, slug string, offset int64, limit int64, lang ...int) ([]post_models.PostPayload, error) {
	hasLang := len(lang) > 0 && variables.IsSupportedLanguage(lang[0])
	resolvedLang := variables.DefaultContentLanguage
	if hasLang {
		resolvedLang = lang[0]
	}
	canonicalSlug := service.ResolveCanonicalTag(ctx, slug, resolvedLang)
	if canonicalSlug == "" {
		canonicalSlug = slug
	}

	// Si on dépasse la capacité RAM
	if offset >= int64(variables.MaxTagElements) {
		var (
			postsFromMongo []post_models.PostPayload
			errMongo       error
		)
		if hasLang {
			postsFromMongo, errMongo = getPostsFromMongoPaginated("hashtags", canonicalSlug, offset, limit, resolvedLang)
		} else {
			postsFromMongo, errMongo = getPostsFromMongoPaginated("hashtags", canonicalSlug, offset, limit)
		}
		if errMongo != nil {
			numan_log.Warn(ctx).Err(errMongo).Dep(numan_log.DepMongo).Str("slug", canonicalSlug).Msg("tag_posts_l2_fallback_failed")
			// FALLBACK L3 (PostgreSQL) - Pur DDD
			var (
				pgIDs []int64
				errPg error
			)
			if hasLang {
				pgIDs, errPg = postgres.FuncLoadPostIDsByTagPaginated(ctx, canonicalSlug, offset, limit, resolvedLang)
			} else {
				pgIDs, errPg = postgres.FuncLoadPostIDsByTagPaginated(ctx, canonicalSlug, offset, limit)
			}
			if errPg != nil {
				// Error already wrapped by FuncLoadPostIDsByTagPaginated; propagate it without wrapping again.
				return []post_models.PostPayload{}, errPg
			}
			return object_cache_service.GetPostsView(ctx, pgIDs)
		}
		return postsFromMongo, nil
	}

	if hasLang {
		posts, err := fetchAndHydrateFromCollection(ctx, redis.TagPosts, variables.TagIndexSubKey(resolvedLang, canonicalSlug), offset, limit)
		if err == nil && len(posts) > 0 {
			return posts, nil
		}
	}
	posts, err := fetchAndHydrateFromCollection(ctx, redis.TagPosts, canonicalSlug, offset, limit)
	if err == nil && len(posts) > 0 {
		return posts, nil
	}
	// Error already wrapped by fetchAndHydrateFromCollection; propagate it without wrapping again.
	return fetchAndHydrateFromCollection(ctx, redis.TagPosts, variables.TagIndexSubKey(resolvedLang, canonicalSlug), offset, limit)
}

// updateTrendZSETs distribue le score de tendance global dans les différents rayons Redis partitionnés par langue.
// Note architecturale :
// - Les membres des ZSETs sont systématiquement des postID en ASCII décimal (compatibles ParseInt64List / ZREM / ZSCORE / ZUNIONSTORE).
// - Le poids des tags indirects (0.65) est directement appliqué au score lors de l'insertion dans TrendTagDaily/Weekly.
// - HashtagLeaderboard n'est PLUS écrasé ici : il est géré exclusivement par algo_trend_worker.go.
// appendTrendZSETOps prépare toutes les opérations ZAddWithCap des tendances globales et par tags
// pour une exécution groupée en 1 seul pipeline Redis.
func appendTrendZSETOps(
	ctx context.Context,
	ops []redis.ZAddWithCapBatchItem,
	postIDStr string,
	score float64,
	createdAt time.Time,
	directTags []string,
	indirectTags []string,
	bucketDate string,
	bucketHour string,
	bucketWeek string,
	normLang int,
	includeHourly bool,
	includeDaily bool,
	includeWeekly bool,
	resolvedTags map[redis.TagLookupRequest]string,
) []redis.ZAddWithCapBatchItem {
	createdAtMs := float64(domain.TimeToMillis(createdAt))
	isDefaultLang := normLang == variables.DefaultContentLanguage

	// 1. Buckets Globaux par langue (+ sous-clé legacy pour compatibilité ascendante)
	if includeHourly {
		ops = append(ops, redis.ZAddWithCapBatchItem{
			Collection: redis.TrendGlobalHourly,
			ID:         variables.TrendGlobalHourlySubKey(normLang, bucketHour),
			Score:      score,
			Member:     postIDStr,
			MaxSize:    variables.TDDMaxZSET,
		})
		if isDefaultLang {
			ops = append(ops, redis.ZAddWithCapBatchItem{
				Collection: redis.TrendGlobalHourly,
				ID:         bucketHour,
				Score:      score,
				Member:     postIDStr,
				MaxSize:    variables.TDDMaxZSET,
			})
		}
	}

	if includeDaily {
		ops = append(ops, redis.ZAddWithCapBatchItem{
			Collection: redis.TrendGlobalDaily,
			ID:         variables.TrendGlobalDailySubKey(normLang, bucketDate),
			Score:      score,
			Member:     postIDStr,
			MaxSize:    variables.TDDMaxZSET,
		})
		if isDefaultLang {
			ops = append(ops, redis.ZAddWithCapBatchItem{
				Collection: redis.TrendGlobalDaily,
				ID:         bucketDate,
				Score:      score,
				Member:     postIDStr,
				MaxSize:    variables.TDDMaxZSET,
			})
		}
	}

	// 2. Buckets par Tags (Directs = 100% du score, Indirects = 65% du score)
	appendTagOps := func(tagsList []string, isIndirect bool) {
		if len(tagsList) == 0 {
			return
		}
		tagScore := score
		if isIndirect {
			tagScore = score * variables.IndirectTagScoreWeight
		}
		tagPostsReady := redis.TagPosts.IsReady()

		for _, hashtag := range tagsList {
			var cleanSlug string
			var isFound bool
			if resolvedTags != nil {
				if clean, isAuto, ok := service.NormalizeTagForBatch(ctx, hashtag); ok {
					if isAuto {
						cleanSlug = clean
						isFound = true
					} else if slug, exists := resolvedTags[redis.TagLookupRequest{Lang: normLang, CleanTag: clean}]; exists && slug != "" {
						cleanSlug = slug
						isFound = true
					}
				}
			} else {
				cleanSlug, isFound = service.GetTagFromKeywordWithLang(ctx, hashtag, normLang, 0)
			}
			if !isFound || cleanSlug == "" {
				continue
			}

			// Indexation dans redis.TagPosts pour l'UI et la recherche par tag
			if tagPostsReady {
				ops = append(ops, redis.ZAddWithCapBatchItem{
					Collection: redis.TagPosts,
					ID:         variables.TagIndexSubKey(normLang, cleanSlug),
					Score:      createdAtMs,
					Member:     postIDStr,
					MaxSize:    variables.MaxPostsPerTagInRAM,
				})
				if isDefaultLang {
					ops = append(ops, redis.ZAddWithCapBatchItem{
						Collection: redis.TagPosts,
						ID:         cleanSlug,
						Score:      createdAtMs,
						Member:     postIDStr,
						MaxSize:    variables.MaxPostsPerTagInRAM,
					})
				}
			}

			if includeDaily {
				ops = append(ops, redis.ZAddWithCapBatchItem{
					Collection: redis.TrendTagDaily,
					ID:         variables.TrendTagDailySubKey(normLang, cleanSlug, bucketDate),
					Score:      tagScore,
					Member:     postIDStr,
					MaxSize:    variables.TDDMaxZSET,
				})
				if isDefaultLang {
					ops = append(ops, redis.ZAddWithCapBatchItem{
						Collection: redis.TrendTagDaily,
						ID:         cleanSlug + ":" + bucketDate,
						Score:      tagScore,
						Member:     postIDStr,
						MaxSize:    variables.TDDMaxZSET,
					})
				}
			}

			if includeWeekly {
				ops = append(ops, redis.ZAddWithCapBatchItem{
					Collection: redis.TrendTagWeekly,
					ID:         variables.TrendTagWeeklySubKey(normLang, cleanSlug, bucketWeek),
					Score:      tagScore,
					Member:     postIDStr,
					MaxSize:    variables.TDDMaxZSET,
				})
				if isDefaultLang {
					ops = append(ops, redis.ZAddWithCapBatchItem{
						Collection: redis.TrendTagWeekly,
						ID:         cleanSlug + ":" + bucketWeek,
						Score:      tagScore,
						Member:     postIDStr,
						MaxSize:    variables.TDDMaxZSET,
					})
				}
			}
		}
	}

	appendTagOps(directTags, false)
	appendTagOps(indirectTags, true)

	return ops
}

func updateTrendZSETs(
	ctx context.Context,
	postID int64,
	score float64,
	createdAt time.Time,
	directTags []string,
	indirectTags []string,
	bucketDate string,
	bucketHour string,
	bucketWeek string,
	lang int,
	includeHourly bool,
	includeDaily bool,
	includeWeekly bool,
) error {
	normLang := variables.NormalizeLangForCache(lang)
	postIDStr := strconv.FormatInt(postID, 10)
	ops := make([]redis.ZAddWithCapBatchItem, 0, 4+(len(directTags)+len(indirectTags))*6)
	ops = appendTrendZSETOps(ctx, ops, postIDStr, score, createdAt, directTags, indirectTags, bucketDate, bucketHour, bucketWeek, normLang, includeHourly, includeDaily, includeWeekly, nil)
	if err := redis.ZAddWithCapBatch(ctx, ops); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de mettre à jour les tendances dans le cache.",
			err,
		)
	}
	return nil
}

// UpdateScoreWithMetrics orchestre le calcul mathématique et la distribution des scores.
// Paramètres optionnels extraParams ...int :
//   - extraParams[0] : code langue du post (lang)
//   - extraParams[1] : identifiant de l'auteur (authorID) pour charger AuthorGrade, AuthorTrustScore et AuthorPostsInWindow
func UpdateScoreWithMetrics(
	ctx context.Context,
	postID int64,
	likesCount int,
	commentsCount int,
	viewsCount int,
	mediaCount int,
	createdAt time.Time,
	directTags []string,
	indirectTags []string,
	visibility int,
	reportCount int,
	priorityLevel int,
	extraParams ...int,
) {
	lang := variables.DefaultContentLanguage
	if len(extraParams) > 0 {
		lang = variables.NormalizeLangForCache(extraParams[0])
	}
	var authorID int64
	if len(extraParams) > 1 && extraParams[1] > 0 {
		authorID = int64(extraParams[1])
	}

	updateScoreWithMetricsInternal(
		ctx, postID, likesCount, commentsCount, viewsCount, mediaCount,
		createdAt, directTags, indirectTags, visibility, reportCount, priorityLevel,
		lang, authorID, nil,
	)
}

// bucketTimeCache évite de recalculer Format("20060102"), Format("2006010215") et ISOWeek
// pour plusieurs posts créés dans la même heure UTC (0 allocation map via tableau fixe sur stack).
type bucketTimeCache struct {
	entries [4]struct {
		valid    bool
		unixHour int64
		dateStr  string
		hourStr  string
		weekStr  string
	}
	nextSlot int
}

func (c *bucketTimeCache) get(bucketTime time.Time) (dateStr, hourStr, weekStr string) {
	uh := bucketTime.Unix() / 3600
	for i := range c.entries {
		if c.entries[i].valid && c.entries[i].unixHour == uh {
			return c.entries[i].dateStr, c.entries[i].hourStr, c.entries[i].weekStr
		}
	}
	year, isoWeek := bucketTime.ISOWeek()
	var wBuf [16]byte
	wb := strconv.AppendInt(wBuf[:0], int64(year), 10)
	wb = append(wb, '-', 'W')
	if isoWeek < 10 {
		wb = append(wb, '0')
	}
	wb = strconv.AppendInt(wb, int64(isoWeek), 10)
	weekStr = string(wb)

	y, m, d := bucketTime.Date()
	h := bucketTime.Hour()
	var dBuf [10]byte
	dBuf[0] = byte('0' + (y/1000)%10)
	dBuf[1] = byte('0' + (y/100)%10)
	dBuf[2] = byte('0' + (y/10)%10)
	dBuf[3] = byte('0' + y%10)
	dBuf[4] = byte('0' + int(m)/10)
	dBuf[5] = byte('0' + int(m)%10)
	dBuf[6] = byte('0' + d/10)
	dBuf[7] = byte('0' + d%10)
	dBuf[8] = byte('0' + h/10)
	dBuf[9] = byte('0' + h%10)
	hourStr = string(dBuf[:10])
	dateStr = hourStr[:8]

	slot := c.nextSlot
	c.nextSlot = (c.nextSlot + 1) & 3
	c.entries[slot].valid = true
	c.entries[slot].unixHour = uh
	c.entries[slot].dateStr = dateStr
	c.entries[slot].hourStr = hourStr
	c.entries[slot].weekStr = weekStr
	return dateStr, hourStr, weekStr
}

// BuildTelemetryRankingOpsFromPreloaded calcule les opérations ZSET typées (sans boxing any)
// pour un lot de posts publics déjà préchargés en Phase 2 (auteurs, fenêtres glissantes, tags),
// sans aucun appel Redis synchrone.
func BuildTelemetryRankingOpsFromPreloaded(
	ctx context.Context,
	now time.Time,
	posts []redis.TelemetryPostMeta,
	postIDStrs []string,
	authorsByID map[int64]lite_models.UserLiteRequest,
	windowCounts []int64,
	resolvedTags map[redis.TagLookupRequest]string,
) []redis.TelemetryZAddItem {
	if len(posts) == 0 {
		return nil
	}

	rankedReady := redis.RankedPosts.IsReady()
	tagPostsReady := redis.TagPosts.IsReady()
	estimatedOps := len(posts) * 8
	for i := range posts {
		estimatedOps += (len(posts[i].Hashtags) + len(posts[i].IndirectHashtags)) * 6
	}
	ops := make([]redis.TelemetryZAddItem, 0, estimatedOps)

	var timeCache bucketTimeCache
	// Petits caches locaux par langue pour éviter de reconstruire les sous-clés à chaque post.
	var strictViewsByLang [16]string
	var strictRecentByLang [16]string
	type langTimeKey struct {
		lang int
		ts   string
	}
	var hourlySubKeys map[langTimeKey]string
	var dailySubKeys map[langTimeKey]string

	getStrictViewsKey := func(normLang int) string {
		if normLang >= 0 && normLang < len(strictViewsByLang) {
			if s := strictViewsByLang[normLang]; s != "" {
				return s
			}
			s := variables.StrictRankSubKey(variables.StrictTypeViews, normLang)
			strictViewsByLang[normLang] = s
			return s
		}
		return variables.StrictRankSubKey(variables.StrictTypeViews, normLang)
	}
	getStrictRecentKey := func(normLang int) string {
		if normLang >= 0 && normLang < len(strictRecentByLang) {
			if s := strictRecentByLang[normLang]; s != "" {
				return s
			}
			s := variables.StrictRankSubKey(variables.StrictTypeRecent, normLang)
			strictRecentByLang[normLang] = s
			return s
		}
		return variables.StrictRankSubKey(variables.StrictTypeRecent, normLang)
	}

	for i := range posts {
		p := &posts[i]
		if p.Visibility != variables.PostVisibilityAll {
			continue
		}
		normLang := variables.NormalizeLangForCache(p.Lang)
		isDefaultLang := normLang == variables.DefaultContentLanguage
		postIDStr := postIDStrs[i]

		if rankedReady {
			ops = append(ops, redis.TelemetryZAddItem{
				Collection: redis.RankedPosts,
				SubKey:     getStrictViewsKey(normLang),
				Score:      float64(p.ViewCount),
				Member:     postIDStr,
				MaxSize:    variables.MaxStrictElements,
			})
			if isDefaultLang {
				ops = append(ops, redis.TelemetryZAddItem{
					Collection: redis.RankedPosts,
					SubKey:     "strict:views",
					Score:      float64(p.ViewCount),
					Member:     postIDStr,
					MaxSize:    variables.MaxStrictElements,
				})
			}
		}

		authorGrade := variables.UserGradeUser
		authorTrustScore := 50.0
		if p.UserID > 0 && authorsByID != nil {
			if a, ok := authorsByID[p.UserID]; ok {
				authorGrade = a.Grade
				if a.TrustScore > 0 {
					authorTrustScore = float64(a.TrustScore)
				}
			}
		}
		authorPostsInWindow := 1
		if i < len(windowCounts) && windowCounts[i] > 1 {
			authorPostsInWindow = int(windowCounts[i])
		}

		createdAt := domain.MillisToTime(p.CreatedAt)
		ageDuration := now.Sub(createdAt)
		if ageDuration < 0 {
			ageDuration = 0
		}

		globalScore := service.CalculateRecommendationScore(service.ScoreOptions{
			LikesCount:          p.LikeCount,
			CommentsCount:       p.CommentCount,
			ViewCount:           p.ViewCount,
			MediaCount:          p.MediaCount,
			ReportCount:         p.ReportCount,
			AgeSeconds:          ageDuration.Seconds(),
			AuthorGrade:         authorGrade,
			AuthorTrustScore:    authorTrustScore,
			AuthorPostsInWindow: authorPostsInWindow,
			IsDeleted:           false,
		})
		if globalScore <= 0.0 {
			continue
		}
		globalScore *= ComputeBoundedPriorityMultiplier(p.PriorityLevel)

		scoreStrictRecent := float64(p.CreatedAt)
		if rankedReady {
			ops = append(ops, redis.TelemetryZAddItem{
				Collection: redis.RankedPosts,
				SubKey:     getStrictRecentKey(normLang),
				Score:      scoreStrictRecent,
				Member:     postIDStr,
				MaxSize:    variables.MaxStrictElements,
			})
			if isDefaultLang {
				ops = append(ops, redis.TelemetryZAddItem{
					Collection: redis.RankedPosts,
					SubKey:     "strict:recent",
					Score:      scoreStrictRecent,
					Member:     postIDStr,
					MaxSize:    variables.MaxStrictElements,
				})
			}
		}

		bucketTime := createdAt.UTC()
		if createdAt.IsZero() {
			bucketTime = now.UTC()
		}
		includeHourly := ageDuration <= variables.TrendGlobalHourlyTTL
		includeDaily := ageDuration <= variables.TrendGlobalDailyTTL
		includeWeekly := ageDuration <= variables.TrendTagWeeklyTTL
		if !includeHourly && !includeDaily && !includeWeekly {
			continue
		}

		dateStr, hourStr, weekStr := timeCache.get(bucketTime)

		if includeHourly {
			if hourlySubKeys == nil {
				hourlySubKeys = make(map[langTimeKey]string, 8)
			}
			hk := langTimeKey{lang: normLang, ts: hourStr}
			sub, ok := hourlySubKeys[hk]
			if !ok {
				sub = variables.TrendGlobalHourlySubKey(normLang, hourStr)
				hourlySubKeys[hk] = sub
			}
			ops = append(ops, redis.TelemetryZAddItem{
				Collection: redis.TrendGlobalHourly,
				SubKey:     sub,
				Score:      globalScore,
				Member:     postIDStr,
				MaxSize:    variables.TDDMaxZSET,
			})
			if isDefaultLang {
				ops = append(ops, redis.TelemetryZAddItem{
					Collection: redis.TrendGlobalHourly,
					SubKey:     hourStr,
					Score:      globalScore,
					Member:     postIDStr,
					MaxSize:    variables.TDDMaxZSET,
				})
			}
		}

		if includeDaily {
			if dailySubKeys == nil {
				dailySubKeys = make(map[langTimeKey]string, 8)
			}
			dk := langTimeKey{lang: normLang, ts: dateStr}
			sub, ok := dailySubKeys[dk]
			if !ok {
				sub = variables.TrendGlobalDailySubKey(normLang, dateStr)
				dailySubKeys[dk] = sub
			}
			ops = append(ops, redis.TelemetryZAddItem{
				Collection: redis.TrendGlobalDaily,
				SubKey:     sub,
				Score:      globalScore,
				Member:     postIDStr,
				MaxSize:    variables.TDDMaxZSET,
			})
			if isDefaultLang {
				ops = append(ops, redis.TelemetryZAddItem{
					Collection: redis.TrendGlobalDaily,
					SubKey:     dateStr,
					Score:      globalScore,
					Member:     postIDStr,
					MaxSize:    variables.TDDMaxZSET,
				})
			}
		}

		if len(p.Hashtags) == 0 && len(p.IndirectHashtags) == 0 {
			continue
		}

		appendTagItems := func(tagsList []string, isIndirect bool) {
			if len(tagsList) == 0 {
				return
			}
			tagScore := globalScore
			if isIndirect {
				tagScore = globalScore * variables.IndirectTagScoreWeight
			}
			for _, rawTag := range tagsList {
				clean, isAuto, ok := service.NormalizeTagForBatch(ctx, rawTag)
				if !ok {
					continue
				}
				var cleanSlug string
				if isAuto {
					cleanSlug = clean
				} else if resolvedTags != nil {
					cleanSlug = resolvedTags[redis.TagLookupRequest{Lang: normLang, CleanTag: clean}]
				}
				if cleanSlug == "" {
					continue
				}

				if tagPostsReady {
					ops = append(ops, redis.TelemetryZAddItem{
						Collection: redis.TagPosts,
						SubKey:     variables.TagIndexSubKey(normLang, cleanSlug),
						Score:      scoreStrictRecent,
						Member:     postIDStr,
						MaxSize:    variables.MaxPostsPerTagInRAM,
					})
					if isDefaultLang {
						ops = append(ops, redis.TelemetryZAddItem{
							Collection: redis.TagPosts,
							SubKey:     cleanSlug,
							Score:      scoreStrictRecent,
							Member:     postIDStr,
							MaxSize:    variables.MaxPostsPerTagInRAM,
						})
					}
				}
				if includeDaily {
					ops = append(ops, redis.TelemetryZAddItem{
						Collection: redis.TrendTagDaily,
						SubKey:     variables.TrendTagDailySubKey(normLang, cleanSlug, dateStr),
						Score:      tagScore,
						Member:     postIDStr,
						MaxSize:    variables.TDDMaxZSET,
					})
					if isDefaultLang {
						ops = append(ops, redis.TelemetryZAddItem{
							Collection: redis.TrendTagDaily,
							SubKey:     cleanSlug + ":" + dateStr,
							Score:      tagScore,
							Member:     postIDStr,
							MaxSize:    variables.TDDMaxZSET,
						})
					}
				}
				if includeWeekly {
					ops = append(ops, redis.TelemetryZAddItem{
						Collection: redis.TrendTagWeekly,
						SubKey:     variables.TrendTagWeeklySubKey(normLang, cleanSlug, weekStr),
						Score:      tagScore,
						Member:     postIDStr,
						MaxSize:    variables.TDDMaxZSET,
					})
					if isDefaultLang {
						ops = append(ops, redis.TelemetryZAddItem{
							Collection: redis.TrendTagWeekly,
							SubKey:     cleanSlug + ":" + weekStr,
							Score:      tagScore,
							Member:     postIDStr,
							MaxSize:    variables.TDDMaxZSET,
						})
					}
				}
			}
		}
		appendTagItems(p.Hashtags, false)
		appendTagItems(p.IndirectHashtags, true)
	}

	return ops
}

// EvaluatePostsAfterViewBatch réévalue en lot les posts après une ou plusieurs vues cognitives :
// - charge les auteurs uniques en une seule passe via GetUsersLiteBatch
// - résout tous les tags uniques en un seul pipeline via ResolveTagsFromKeywordsBatch
// - regroupe toutes les mises à jour strict:views et tendances en un seul pipeline ZAddWithCapBatch.
func EvaluatePostsAfterViewBatch(ctx context.Context, posts []post_models.PostPayload) {
	if len(posts) == 0 {
		return
	}
	if len(posts) == 1 {
		EvaluatePostAfterView(ctx, posts[0])
		return
	}

	publicPosts := make([]post_models.PostPayload, 0, len(posts))
	authorSeen := make(map[int64]struct{}, len(posts))
	authorIDs := make([]int64, 0, len(posts))
	var tagSeen map[redis.TagLookupRequest]struct{}
	var tagReqs []redis.TagLookupRequest
	for _, p := range posts {
		if p.Visibility != variables.PostVisibilityAll {
			EvictPostFromPublicTrends(ctx, p)
			continue
		}
		publicPosts = append(publicPosts, p)
		if p.UserID > 0 {
			if _, ok := authorSeen[p.UserID]; !ok {
				authorSeen[p.UserID] = struct{}{}
				authorIDs = append(authorIDs, p.UserID)
			}
		}
		if len(p.Hashtags) > 0 || len(p.IndirectHashtags) > 0 {
			normLang := variables.NormalizeLangForCache(p.Lang)
			if tagSeen == nil {
				tagSeen = make(map[redis.TagLookupRequest]struct{}, 32)
			}
			collectTags := func(list []string) {
				for _, rawTag := range list {
					clean, isAuto, ok := service.NormalizeTagForBatch(ctx, rawTag)
					if !ok || isAuto {
						continue
					}
					req := redis.TagLookupRequest{Lang: normLang, CleanTag: clean}
					if _, dup := tagSeen[req]; !dup {
						tagSeen[req] = struct{}{}
						tagReqs = append(tagReqs, req)
					}
				}
			}
			collectTags(p.Hashtags)
			collectTags(p.IndirectHashtags)
		}
	}
	if len(publicPosts) == 0 {
		return
	}

	var authorsByID map[int64]lite_models.UserLiteRequest
	authorsLoaded := false
	if len(authorIDs) > 0 {
		if loaded, err := GetUsersLiteBatch(ctx, authorIDs); err == nil {
			authorsByID = loaded
			authorsLoaded = true
		}
	}

	var resolvedTags map[redis.TagLookupRequest]string
	if len(tagReqs) > 0 {
		resolvedTags = service.ResolveTagsFromKeywordsBatch(ctx, tagReqs)
	}

	now := domain.NowTime()

	postIDStrs := make([]string, len(publicPosts))
	for i, p := range publicPosts {
		postIDStrs[i] = strconv.FormatInt(p.ID, 10)
	}

	// Pré-calcul en 1 seul pipeline de la fenêtre glissante auteur pour tous les posts publics
	var windowCounts []int64
	if redis.AuthorPostWindows.IsReady() {
		cutoffMs := domain.TimeToMillis(now.Add(-variables.AuthorPostWindowTTL))
		winItems := make([]redis.ZWindowTrackAndCountItem, len(publicPosts))
		for i, p := range publicPosts {
			winItems[i] = redis.ZWindowTrackAndCountItem{
				ID:        p.UserID,
				CutoffMs:  cutoffMs,
				CreatedMs: p.CreatedAt,
				Member:    postIDStrs[i],
				TTL:       variables.AuthorPostWindowTTL,
			}
		}
		if counts, err := redis.AuthorPostWindows.ZWindowTrackAndCountBatch(ctx, winItems); err == nil && len(counts) == len(publicPosts) {
			windowCounts = counts
		}
	}

	rankedReady := redis.RankedPosts.IsReady()
	ops := make([]redis.ZAddWithCapBatchItem, 0, len(publicPosts)*8)
	var timeCache bucketTimeCache

	for i, p := range publicPosts {
		normLang := variables.NormalizeLangForCache(p.Lang)
		postIDStr := postIDStrs[i]
		if rankedReady {
			ops = append(ops, redis.ZAddWithCapBatchItem{
				Collection: redis.RankedPosts,
				ID:         variables.StrictRankSubKey(variables.StrictTypeViews, normLang),
				Score:      float64(p.ViewCount),
				Member:     postIDStr,
				MaxSize:    variables.MaxStrictElements,
			})
			if normLang == variables.DefaultContentLanguage {
				ops = append(ops, redis.ZAddWithCapBatchItem{
					Collection: redis.RankedPosts,
					ID:         "strict:views",
					Score:      float64(p.ViewCount),
					Member:     postIDStr,
					MaxSize:    variables.MaxStrictElements,
				})
			}
		}

		var authorPtr *lite_models.UserLiteRequest
		if authorsByID != nil {
			if a, ok := authorsByID[p.UserID]; ok {
				aCopy := a
				authorPtr = &aCopy
			}
		}
		preloadedWin := 0
		if windowCounts != nil {
			preloadedWin = int(windowCounts[i])
			if preloadedWin < 1 {
				preloadedWin = 1
			}
		}
		ops = appendScoreOpsWithMetrics(
			ctx, ops, now,
			p.ID, postIDStr, p.LikeCount, p.CommentCount, p.ViewCount, len(p.MediaIDs),
			domain.MillisToTime(p.CreatedAt), p.Hashtags, p.IndirectHashtags,
			p.Visibility, p.ReportCount, p.PriorityLevel, normLang, p.UserID, authorPtr,
			authorsLoaded, preloadedWin, resolvedTags, &timeCache,
		)
	}

	if len(ops) > 0 {
		if err := redis.ZAddWithCapBatch(ctx, ops); err != nil {
			numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Msg("batch_post_views_ranking_update_failed")
		}
	}
}

func appendScoreOpsWithMetrics(
	ctx context.Context,
	ops []redis.ZAddWithCapBatchItem,
	now time.Time,
	postID int64,
	postIDStr string,
	likesCount int,
	commentsCount int,
	viewsCount int,
	mediaCount int,
	createdAt time.Time,
	directTags []string,
	indirectTags []string,
	visibility int,
	reportCount int,
	priorityLevel int,
	lang int,
	authorID int64,
	preloadedAuthorLite *lite_models.UserLiteRequest,
	skipAuthorFallback bool,
	preloadedAuthorWindow int,
	resolvedTags map[redis.TagLookupRequest]string,
	timeCache *bucketTimeCache,
) []redis.ZAddWithCapBatchItem {
	// P0 ISOLATION DE VISIBILITÉ STRICTE :
	// Seules les publications strictement publiques (visibility == 0 / PostVisibilityAll)
	// peuvent intégrer les classements et tendances publics du Magasin.
	if visibility != variables.PostVisibilityAll {
		return ops
	}

	authorGrade := variables.UserGradeUser
	authorTrustScore := 50.0
	authorPostsInWindow := 1
	if authorID > 0 {
		needAuthor := (preloadedAuthorLite == nil || preloadedAuthorLite.ID != authorID) && !skipAuthorFallback
		needWindow := preloadedAuthorWindow <= 0
		if needAuthor && needWindow {
			var (
				userLite lite_models.UserLiteRequest
				errLite  error
				wgMeta   sync.WaitGroup
			)
			wgMeta.Add(2)
			go func() {
				defer wgMeta.Done()
				userLite, errLite = GetUserLite(ctx, authorID)
			}()
			go func() {
				defer wgMeta.Done()
				authorPostsInWindow = TrackAndCountAuthorPostsInWindow(ctx, authorID, postID, createdAt)
			}()
			wgMeta.Wait()
			if errLite == nil {
				authorGrade = userLite.Grade
				if userLite.TrustScore > 0 {
					authorTrustScore = float64(userLite.TrustScore)
				}
			}
		} else {
			if preloadedAuthorLite != nil && preloadedAuthorLite.ID == authorID {
				authorGrade = preloadedAuthorLite.Grade
				if preloadedAuthorLite.TrustScore > 0 {
					authorTrustScore = float64(preloadedAuthorLite.TrustScore)
				}
			} else if needAuthor {
				if userLite, errLite := GetUserLite(ctx, authorID); errLite == nil {
					authorGrade = userLite.Grade
					if userLite.TrustScore > 0 {
						authorTrustScore = float64(userLite.TrustScore)
					}
				}
			}
			if preloadedAuthorWindow > 0 {
				authorPostsInWindow = preloadedAuthorWindow
			} else {
				authorPostsInWindow = TrackAndCountAuthorPostsInWindow(ctx, authorID, postID, createdAt)
			}
		}
	}

	ageDuration := now.Sub(createdAt)
	if ageDuration < 0 {
		ageDuration = 0
	}
	ageInSeconds := ageDuration.Seconds()

	baseOptions := service.ScoreOptions{
		LikesCount:          likesCount,
		CommentsCount:       commentsCount,
		ViewCount:           viewsCount,
		MediaCount:          mediaCount,
		ReportCount:         reportCount,
		AgeSeconds:          ageInSeconds,
		AuthorGrade:         authorGrade,
		AuthorTrustScore:    authorTrustScore,
		AuthorPostsInWindow: authorPostsInWindow,
		IsDeleted:           false,
	}

	globalScore := service.CalculateRecommendationScore(baseOptions)
	// Coupe-circuit Quarantaine / Shadowban / Score nul : ne jamais indexer dans les rayons publics du Magasin.
	if globalScore <= 0.0 {
		return ops
	}
	globalScore *= ComputeBoundedPriorityMultiplier(priorityLevel)

	if postIDStr == "" {
		postIDStr = strconv.FormatInt(postID, 10)
	}
	scoreStrictRecent := float64(domain.TimeToMillis(createdAt))

	if redis.RankedPosts.IsReady() {
		ops = append(ops, redis.ZAddWithCapBatchItem{
			Collection: redis.RankedPosts,
			ID:         variables.StrictRankSubKey(variables.StrictTypeRecent, lang),
			Score:      scoreStrictRecent,
			Member:     postIDStr,
			MaxSize:    variables.MaxStrictElements,
		})
		if lang == variables.DefaultContentLanguage {
			ops = append(ops, redis.ZAddWithCapBatchItem{
				Collection: redis.RankedPosts,
				ID:         "strict:recent",
				Score:      scoreStrictRecent,
				Member:     postIDStr,
				MaxSize:    variables.MaxStrictElements,
			})
		}
	}

	// Buckets déterministes basés sur la date de création du post (et non NowTime())
	// avec garde-fous temporels pour que le Time-Decay Tier 4 (>7j) ne réinjecte jamais un vieux post dans le bucket du jour/heure courant.
	bucketTime := createdAt.UTC()
	if createdAt.IsZero() {
		bucketTime = now.UTC()
	}

	includeHourly := ageDuration <= variables.TrendGlobalHourlyTTL
	includeDaily := ageDuration <= variables.TrendGlobalDailyTTL
	includeWeekly := ageDuration <= variables.TrendTagWeeklyTTL

	if includeHourly || includeDaily || includeWeekly {
		var dateString, hourString, weekString string
		if timeCache != nil {
			dateString, hourString, weekString = timeCache.get(bucketTime)
		} else {
			var localCache bucketTimeCache
			dateString, hourString, weekString = localCache.get(bucketTime)
		}
		ops = appendTrendZSETOps(
			ctx, ops, postIDStr, globalScore, createdAt,
			directTags, indirectTags, dateString, hourString, weekString,
			lang, includeHourly, includeDaily, includeWeekly, resolvedTags,
		)
	}

	return ops
}

func updateScoreWithMetricsInternal(
	ctx context.Context,
	postID int64,
	likesCount int,
	commentsCount int,
	viewsCount int,
	mediaCount int,
	createdAt time.Time,
	directTags []string,
	indirectTags []string,
	visibility int,
	reportCount int,
	priorityLevel int,
	lang int,
	authorID int64,
	preloadedAuthorLite *lite_models.UserLiteRequest,
) {
	ops := make([]redis.ZAddWithCapBatchItem, 0, 6+(len(directTags)+len(indirectTags))*6)
	ops = appendScoreOpsWithMetrics(
		ctx, ops, domain.NowTime(),
		postID, "", likesCount, commentsCount, viewsCount, mediaCount,
		createdAt, directTags, indirectTags,
		visibility, reportCount, priorityLevel, lang, authorID, preloadedAuthorLite,
		false, 0, nil, nil,
	)
	if len(ops) == 0 {
		return
	}
	if err := redis.ZAddWithCapBatch(ctx, ops); err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).PostID(postID).Msg("post_trends_update_failed")
	}
}

// EvictPostFromPublicTrends purge intégralement une publication de tous les ZSETs publics du Magasin
// (TrendGlobalHourly, TrendGlobalDaily, TrendTagDaily, TrendTagWeekly, RankedPosts strict:likes/views/recent, TagPosts)
// lors d'une suppression, d'une mise en quarantaine, d'un changement de visibilité (0 -> 1/2/3/<0) ou d'un changement de langue.
func EvictPostFromPublicTrends(ctx context.Context, post post_models.PostPayload) {
	postIDStr := strconv.FormatInt(post.ID, 10)
	normLang := variables.NormalizeLangForCache(post.Lang)

	// Collecte des timestamps déterministes (date de création du post + instant courant en filet de sécurité)
	timestamps := []time.Time{domain.NowTime().UTC()}
	if post.CreatedAt > 0 {
		timestamps = append(timestamps, domain.MillisToTime(post.CreatedAt).UTC())
	}

	// Collecte de toutes les variantes des tags directs et indirects (bruts, normalisés, canoniques)
	var tagSet map[string]struct{}
	if len(post.Hashtags) > 0 || len(post.IndirectHashtags) > 0 {
		tagSet = make(map[string]struct{}, (len(post.Hashtags)+len(post.IndirectHashtags))*3)
		addTagVariants := func(raw string) {
			rawTrim := strings.TrimSpace(raw)
			if rawTrim == "" {
				return
			}
			tagSet[rawTrim] = struct{}{}
			norm := service.NormalizeHashtag(ctx, rawTrim)
			if norm != "" {
				tagSet[norm] = struct{}{}
			}
			canon := service.ResolveCanonicalTag(ctx, rawTrim, normLang)
			if canon != "" {
				tagSet[canon] = struct{}{}
			}
		}
		for _, t := range post.Hashtags {
			addTagVariants(t)
		}
		for _, t := range post.IndirectHashtags {
			addTagVariants(t)
		}
	}

	items := make([]redis.ZRemBatchItem, 0, 14+len(tagSet)*10)

	// 1. Purge des classements stricts (par langue + legacy)
	if redis.RankedPosts.IsReady() {
		for _, strictType := range []string{variables.StrictTypeLikes, variables.StrictTypeViews, variables.StrictTypeRecent} {
			items = append(items,
				redis.ZRemBatchItem{Collection: redis.RankedPosts, ID: variables.StrictRankSubKey(strictType, normLang), Member: postIDStr},
				redis.ZRemBatchItem{Collection: redis.RankedPosts, ID: "strict:" + strictType, Member: postIDStr},
			)
		}
	}

	// 2. Purge des index de tags (TagPosts)
	if len(tagSet) > 0 && redis.TagPosts.IsReady() {
		for tag := range tagSet {
			items = append(items,
				redis.ZRemBatchItem{Collection: redis.TagPosts, ID: variables.TagIndexSubKey(normLang, tag), Member: postIDStr},
				redis.ZRemBatchItem{Collection: redis.TagPosts, ID: tag, Member: postIDStr},
			)
		}
	}

	// 3. Purge des buckets temporels globaux et par tag (avec déduplication date/heure/semaine)
	hourlyReady := redis.TrendGlobalHourly.IsReady()
	dailyReady := redis.TrendGlobalDaily.IsReady()
	tagDailyReady := len(tagSet) > 0 && redis.TrendTagDaily.IsReady()
	tagWeeklyReady := len(tagSet) > 0 && redis.TrendTagWeekly.IsReady()

	var prevHourStr, prevDateStr, prevWeekStr string
	for i, ts := range timestamps {
		dateStr := ts.Format("20060102")
		hourStr := ts.Format("2006010215")
		year, isoWeek := ts.ISOWeek()
		weekStr := fmt.Sprintf("%d-W%02d", year, isoWeek)

		if hourlyReady && (i == 0 || hourStr != prevHourStr) {
			items = append(items,
				redis.ZRemBatchItem{Collection: redis.TrendGlobalHourly, ID: variables.TrendGlobalHourlySubKey(normLang, hourStr), Member: postIDStr},
				redis.ZRemBatchItem{Collection: redis.TrendGlobalHourly, ID: hourStr, Member: postIDStr},
			)
			prevHourStr = hourStr
		}
		if dailyReady && (i == 0 || dateStr != prevDateStr) {
			items = append(items,
				redis.ZRemBatchItem{Collection: redis.TrendGlobalDaily, ID: variables.TrendGlobalDailySubKey(normLang, dateStr), Member: postIDStr},
				redis.ZRemBatchItem{Collection: redis.TrendGlobalDaily, ID: dateStr, Member: postIDStr},
			)
		}

		if len(tagSet) > 0 {
			emitDaily := tagDailyReady && (i == 0 || dateStr != prevDateStr)
			emitWeekly := tagWeeklyReady && (i == 0 || weekStr != prevWeekStr)
			if emitDaily || emitWeekly {
				for tag := range tagSet {
					if emitDaily {
						items = append(items,
							redis.ZRemBatchItem{Collection: redis.TrendTagDaily, ID: variables.TrendTagDailySubKey(normLang, tag, dateStr), Member: postIDStr},
							redis.ZRemBatchItem{Collection: redis.TrendTagDaily, ID: tag + ":" + dateStr, Member: postIDStr},
						)
					}
					if emitWeekly {
						items = append(items,
							redis.ZRemBatchItem{Collection: redis.TrendTagWeekly, ID: variables.TrendTagWeeklySubKey(normLang, tag, weekStr), Member: postIDStr},
							redis.ZRemBatchItem{Collection: redis.TrendTagWeekly, ID: tag + ":" + weekStr, Member: postIDStr},
						)
					}
				}
			}
		}
		if i == 0 {
			prevDateStr = dateStr
			prevWeekStr = weekStr
		}
	}

	if err := redis.ZRemMultiBatch(ctx, items); err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).PostID(post.ID).Msg("public_trends_evict_batch_failed")
	}
}
