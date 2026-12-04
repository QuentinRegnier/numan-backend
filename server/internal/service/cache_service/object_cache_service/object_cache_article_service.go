package object_cache_service

import (
	"context"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/article_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/vmihailenco/msgpack/v5"
)

var rebuildArticlesMu sync.Mutex

// SetArticleInCache enregistre ou met à jour un article dans l'index Redis L1 persistant (TTL = 0 / non-évictable sous volatile-lfu).
// Si l'article a une visibilité < 0 (soft-deleted), il est immédiatement retiré de l'index actif L1.
func SetArticleInCache(ctx context.Context, article article_models.ArticlePayload) error {
	if !repoRedis.IsObjectPoolReady() {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Le service de cache Redis L1 n'est pas initialisé.",
			numan_error.New("redis client is nil"),
		)
	}
	if article.ID <= 0 {
		return numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"L'identifiant de l'article est invalide.",
			numan_error.Errorf("invalid article ID: %d", article.ID),
		)
	}

	if article.Visibility < 0 {
		// Error already wrapped by DeleteArticleFromCache; propagate it without wrapping again.
		return DeleteArticleFromCache(ctx, article.ID)
	}

	article.Normalize()
	rawBytes, errMarshal := msgpack.Marshal(&article)
	if errMarshal != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeInternalError,
			"Impossible de sérialiser l'article pour le cache L1.",
			errMarshal,
		)
	}

	idStr := strconv.FormatInt(article.ID, 10)
	if err := repoRedis.HSetOnObjects(ctx, variables.RedisKeyArticlesIndexData, idStr, string(rawBytes)); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible d'écrire les données de l'article dans le HASH Redis L1.",
			err,
		)
	}

	if err := repoRedis.ZAddOnObjects(ctx, variables.RedisKeyArticlesIndexOrder, float64(article.CreatedAt), idStr); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible d'indexer l'article dans le ZSET d'ordre Redis L1.",
			err,
		)
	}

	// Marqueur d'initialisation persistant (TTL = 0 -> aucune expiration)
	if errInit := repoRedis.SetOnObjects(ctx, variables.RedisKeyArticlesIndexInit, "1", 0); errInit != nil {
		numan_log.Warn(ctx).Err(errInit).Entity("article", article.ID).Msg("Impossible de poser le marqueur d'initialisation de l'index des articles en L1")
	}
	return nil
}

// SetArticlesBatchInCache enregistre un lot d'articles actifs dans l'index Redis L1 persistant (TTL = 0).
func SetArticlesBatchInCache(ctx context.Context, articles []article_models.ArticlePayload) error {
	if !repoRedis.IsObjectPoolReady() {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Le service de cache Redis L1 n'est pas initialisé.",
			numan_error.New("redis client is nil"),
		)
	}

	for _, a := range articles {
		if a.ID <= 0 {
			continue
		}
		if a.Visibility < 0 {
			if errDel := DeleteArticleFromCache(ctx, a.ID); errDel != nil {
				numan_log.Warn(ctx).Err(errDel).Entity("article", a.ID).Action(numan_log.ActionEvict).Msg("Impossible d'évincer l'article soft-deleted du cache L1 lors du batch")
			}
			continue
		}
		if err := SetArticleInCache(ctx, a); err != nil {
			// Error already wrapped by SetArticleInCache; propagate it without wrapping again.
			return err
		}
	}

	if err := repoRedis.SetOnObjects(ctx, variables.RedisKeyArticlesIndexInit, "1", 0); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de marquer l'index des articles comme initialisé dans Redis L1.",
			err,
		)
	}
	return nil
}

// DeleteArticleFromCache retire un article de l'index Redis L1 (HASH data + ZSET order).
func DeleteArticleFromCache(ctx context.Context, articleID int64) error {
	if !repoRedis.IsObjectPoolReady() {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Le service de cache Redis L1 n'est pas initialisé.",
			numan_error.New("redis client is nil"),
		)
	}
	if articleID <= 0 {
		return nil
	}

	idStr := strconv.FormatInt(articleID, 10)
	if err := repoRedis.HDelOnObjects(ctx, variables.RedisKeyArticlesIndexData, idStr); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de supprimer l'article du HASH Redis L1.",
			err,
		)
	}
	if err := repoRedis.ZRemOnObjects(ctx, variables.RedisKeyArticlesIndexOrder, idStr); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de supprimer l'article du ZSET d'ordre Redis L1.",
			err,
		)
	}
	return nil
}

// DeleteArticlesBatchFromCache retire un lot d'articles de l'index Redis L1.
func DeleteArticlesBatchFromCache(ctx context.Context, articleIDs []int64) error {
	for _, id := range articleIDs {
		if err := DeleteArticleFromCache(ctx, id); err != nil {
			// Error already wrapped by DeleteArticleFromCache; propagate it without wrapping again.
			return err
		}
	}
	return nil
}

// GetArticleFromCache récupère un article par son ID avec cascade L1 (Redis) -> L2 (MongoDB) -> L3 (PostgreSQL) et auto-réparation.
func GetArticleFromCache(ctx context.Context, articleID int64) (article_models.ArticlePayload, error) {
	if articleID <= 0 {
		return article_models.ArticlePayload{}, numan_error.NewNotFound(
			numan_error.CodeNotFound,
			"Article introuvable.",
			numan_error.Errorf("invalid article ID: %d", articleID),
		)
	}

	idStr := strconv.FormatInt(articleID, 10)

	// 1. Tentative L1 (Redis HASH sur Tier 2 Object Pool)
	if repoRedis.IsObjectPoolReady() {
		rawStr, errHGet := repoRedis.HGetOnObjects(ctx, variables.RedisKeyArticlesIndexData, idStr)
		if errHGet == nil && len(rawStr) > 0 {
			var article article_models.ArticlePayload
			if errUnmarshal := msgpack.Unmarshal([]byte(rawStr), &article); errUnmarshal == nil && article.ID > 0 {
				article.Normalize()
				if article.Visibility < 0 {
					if errDel := DeleteArticleFromCache(ctx, articleID); errDel != nil {
						numan_log.Warn(ctx).Err(errDel).Entity("article", articleID).Action(numan_log.ActionEvict).Msg("Impossible d'évincer l'article soft-deleted du cache L1")
					}
					return article_models.ArticlePayload{}, numan_error.NewNotFound(
						numan_error.CodeNotFound,
						"Article introuvable.",
						numan_error.Errorf("article %d is soft-deleted", articleID),
					)
				}
				return article, nil
			}
			// Payload corrompu : on poursuit en cascade L2/L3 pour auto-réparer
			numan_log.Warn(ctx).Entity("article", articleID).Msg("Article L1 MsgPack corrompu, déclenchement cascade L2/L3")
		} else if errHGet != nil && !repoRedis.IsNotFound(errHGet) {
			numan_log.Warn(ctx).Err(errHGet).Entity("article", articleID).Msg("Erreur L1 lors de la lecture de l'article, déclenchement cascade L2/L3")
		}
	}

	// 2. Tentative L2 (MongoDB)
	artL2, foundL2, errL2 := mongo.MongoGetArticleByID(ctx, articleID)
	if errL2 != nil {
		numan_log.Warn(ctx).Err(errL2).Entity("article", articleID).Msg("Échec L2 lors de la lecture de l'article, fallback vers L3")
	} else if foundL2 && artL2.ID > 0 {
		if artL2.Visibility < 0 {
			if errDel := DeleteArticleFromCache(ctx, articleID); errDel != nil {
				numan_log.Warn(ctx).Err(errDel).Entity("article", articleID).Action(numan_log.ActionEvict).Msg("Impossible d'évincer l'article soft-deleted L2 du cache L1")
			}
			return article_models.ArticlePayload{}, numan_error.NewNotFound(
				numan_error.CodeNotFound,
				"Article introuvable.",
				numan_error.Errorf("article %d is soft-deleted in L2", articleID),
			)
		}
		if errSet := SetArticleInCache(ctx, artL2); errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Entity("article", articleID).Action(numan_log.ActionHydrate).Msg("Impossible de promouvoir l'article L2->L1")
		}
		return artL2, nil
	}

	// 3. Tentative L3 (PostgreSQL)
	artL3, foundL3, errL3 := postgres.FuncGetArticleByID(ctx, articleID)
	if errL3 != nil {
		numan_log.Warn(ctx).Err(errL3).Entity("article", articleID).Msg("Échec L3 lors de la lecture de l'article")
	} else if foundL3 && artL3.ID > 0 {
		if artL3.Visibility < 0 {
			if errDel := DeleteArticleFromCache(ctx, articleID); errDel != nil {
				numan_log.Warn(ctx).Err(errDel).Entity("article", articleID).Action(numan_log.ActionEvict).Msg("Impossible d'évincer l'article soft-deleted L3 du cache L1")
			}
			return article_models.ArticlePayload{}, numan_error.NewNotFound(
				numan_error.CodeNotFound,
				"Article introuvable.",
				numan_error.Errorf("article %d is soft-deleted in L3", articleID),
			)
		}
		if errSet := SetArticleInCache(ctx, artL3); errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Entity("article", articleID).Action(numan_log.ActionHydrate).Msg("Impossible de promouvoir l'article L3->L1")
		}
		if errUpsert := mongo.MongoUpsertArticle(ctx, artL3); errUpsert != nil {
			numan_log.Warn(ctx).Err(errUpsert).Entity("article", articleID).Action(numan_log.ActionSync).Msg("Impossible de réhydrater l'article L3->L2 Mongo")
		}
		return artL3, nil
	}

	return article_models.ArticlePayload{}, numan_error.NewNotFound(
		numan_error.CodeNotFound,
		"Article introuvable.",
		numan_error.Errorf("article %d not found in L1/L2/L3", articleID),
	)
}

// ListArticlesFromCache retourne tous les articles actifs depuis l'index Redis L1, triés par created_at DESC puis id DESC.
// Si l'index n'est pas initialisé ou désynchronisé, il déclenche une auto-réparation depuis L2/L3.
func ListArticlesFromCache(ctx context.Context) ([]article_models.ArticlePayload, error) {
	if !repoRedis.IsObjectPoolReady() {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Le service de cache Redis L1 n'est pas initialisé.",
			numan_error.New("redis client is nil"),
		)
	}

	idStrs, errZ := repoRedis.ZRevRangeOnObjects(ctx, variables.RedisKeyArticlesIndexOrder, 0, -1)
	if errZ != nil && !numan_error.Is(errZ, repoRedis.ErrNotFound) {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de lire le ZSET d'ordre des articles dans Redis L1.",
			errZ,
		)
	}

	if len(idStrs) == 0 {
		initExists, errInit := repoRedis.ExistsOnObjects(ctx, variables.RedisKeyArticlesIndexInit)
		if errInit == nil && initExists {
			hLen, errHLen := repoRedis.HLenOnObjects(ctx, variables.RedisKeyArticlesIndexData)
			if errHLen == nil && hLen == 0 {
				return []article_models.ArticlePayload{}, nil
			}
		}
		// Error already wrapped by RebuildArticlesIndex; propagate it without wrapping again.
		return RebuildArticlesIndex(ctx)
	}

	rawVals, errHMGet := repoRedis.HMGetOnObjects(ctx, variables.RedisKeyArticlesIndexData, idStrs...)
	if errHMGet != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de lire les payloads d'articles depuis le HASH Redis L1.",
			errHMGet,
		)
	}

	results := make([]article_models.ArticlePayload, 0, len(idStrs))
	var missingIDs []int64

	for i, idStr := range idStrs {
		parsedID, errParse := strconv.ParseInt(idStr, 10, 64)
		if errParse != nil || parsedID <= 0 {
			if errRem := repoRedis.ZRemOnObjects(ctx, variables.RedisKeyArticlesIndexOrder, idStr); errRem != nil {
				numan_log.Warn(ctx).Err(errRem).Str("article_id_raw", idStr).Action(numan_log.ActionEvict).Msg("Impossible de retirer un identifiant d'article corrompu du ZSET L1")
			}
			continue
		}

		var rawStr string
		if i < len(rawVals) && rawVals[i] != nil {
			if s, ok := rawVals[i].(string); ok {
				rawStr = s
			}
		}

		if len(rawStr) == 0 {
			missingIDs = append(missingIDs, parsedID)
			continue
		}

		var art article_models.ArticlePayload
		if errUnmarshal := msgpack.Unmarshal([]byte(rawStr), &art); errUnmarshal != nil || art.ID <= 0 {
			if errUnmarshal != nil {
				numan_log.Warn(ctx).Err(errUnmarshal).Entity("article", parsedID).Msg("Échec du décodage MessagePack de l'article en L1, auto-réparation déclenchée")
			}
			missingIDs = append(missingIDs, parsedID)
			continue
		}
		art.Normalize()

		if art.Visibility < 0 {
			if errDel := DeleteArticleFromCache(ctx, art.ID); errDel != nil {
				numan_log.Warn(ctx).Err(errDel).Entity("article", art.ID).Action(numan_log.ActionEvict).Msg("Impossible d'évincer l'article soft-deleted lors du listing L1")
			}
			continue
		}
		results = append(results, art)
	}

	if len(missingIDs) > 0 {
		healed := healMissingArticlesByIDs(ctx, missingIDs)
		results = append(results, healed...)
	}

	sortArticlesDescending(results)
	return results, nil
}

func healMissingArticlesByIDs(ctx context.Context, missingIDs []int64) []article_models.ArticlePayload {
	recoveredMap := make(map[int64]article_models.ArticlePayload, len(missingIDs))

	if l2List, errL2 := mongo.MongoLoadArticlesByIDs(ctx, missingIDs); errL2 != nil {
		numan_log.Warn(ctx).Err(errL2).Int("missing_count", len(missingIDs)).Msg("Échec L2 lors de l'auto-réparation des articles manquants")
	} else {
		for _, a := range l2List {
			if a.ID > 0 {
				recoveredMap[a.ID] = a
			}
		}
	}

	var stillMissing []int64
	for _, id := range missingIDs {
		if _, ok := recoveredMap[id]; !ok {
			stillMissing = append(stillMissing, id)
		}
	}

	if len(stillMissing) > 0 {
		if l3List, errL3 := postgres.FuncGetArticlesByIDs(ctx, stillMissing); errL3 != nil {
			numan_log.Warn(ctx).Err(errL3).Int("missing_count", len(stillMissing)).Msg("Échec L3 lors de l'auto-réparation des articles manquants")
		} else {
			for _, a := range l3List {
				if a.ID > 0 {
					recoveredMap[a.ID] = a
					if errUpsert := mongo.MongoUpsertArticle(ctx, a); errUpsert != nil {
						numan_log.Warn(ctx).Err(errUpsert).Entity("article", a.ID).Action(numan_log.ActionSync).Msg("Impossible de réhydrater l'article L3->L2 lors de l'auto-réparation")
					}
				}
			}
		}
	}

	healed := make([]article_models.ArticlePayload, 0, len(recoveredMap))
	for _, id := range missingIDs {
		art, ok := recoveredMap[id]
		if !ok || art.Visibility < 0 {
			if errDel := DeleteArticleFromCache(ctx, id); errDel != nil {
				numan_log.Warn(ctx).Err(errDel).Entity("article", id).Action(numan_log.ActionEvict).Msg("Impossible de purger l'article introuvable/soft-deleted de l'index L1")
			}
			continue
		}
		art.Normalize()
		if errSet := SetArticleInCache(ctx, art); errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Entity("article", art.ID).Action(numan_log.ActionHydrate).Msg("Impossible de promouvoir l'article auto-réparé en L1")
		}
		healed = append(healed, art)
	}
	return healed
}

// RebuildArticlesIndex reconstruit intégralement l'index Redis L1 des articles actifs depuis L3 (ou L2 en fallback),
// avec protection singleflight / verrou Redis contre les tempêtes de reconstruction.
func RebuildArticlesIndex(ctx context.Context) ([]article_models.ArticlePayload, error) {
	if !repoRedis.IsObjectPoolReady() {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Le service de cache Redis L1 n'est pas initialisé.",
			numan_error.New("redis client is nil"),
		)
	}

	rebuildArticlesMu.Lock()
	defer rebuildArticlesMu.Unlock()

	if initExists, errInit := repoRedis.ExistsOnObjects(ctx, variables.RedisKeyArticlesIndexInit); errInit == nil && initExists {
		idStrs, errZ := repoRedis.ZRevRangeOnObjects(ctx, variables.RedisKeyArticlesIndexOrder, 0, -1)
		hLen, errH := repoRedis.HLenOnObjects(ctx, variables.RedisKeyArticlesIndexData)
		if errZ == nil && errH == nil && int64(len(idStrs)) == hLen {
			if len(idStrs) == 0 {
				return []article_models.ArticlePayload{}, nil
			}
			if rawVals, errHM := repoRedis.HMGetOnObjects(ctx, variables.RedisKeyArticlesIndexData, idStrs...); errHM == nil {
				cached := make([]article_models.ArticlePayload, 0, len(idStrs))
				allValid := true
				for _, rv := range rawVals {
					s, ok := rv.(string)
					if !ok || len(s) == 0 {
						allValid = false
						break
					}
					var a article_models.ArticlePayload
					if errU := msgpack.Unmarshal([]byte(s), &a); errU != nil || a.ID <= 0 {
						allValid = false
						break
					}
					a.Normalize()
					if a.Visibility >= 0 {
						cached = append(cached, a)
					}
				}
				if allValid {
					sortArticlesDescending(cached)
					return cached, nil
				}
			}
		}
	}

	// Acquisition optionnelle du verrou distribué sur Tier 1 Core (repli Object Pool)
	if _, errLock := repoRedis.AcquireRawLockOnCore(ctx, variables.RedisKeyArticlesRebuildLck, 10*time.Second); errLock != nil {
		numan_log.Warn(ctx).Err(errLock).Msg("Impossible d'acquérir le verrou distribué RebuildArticlesIndex (poursuite sous verrou local)")
	}
	defer func() {
		if errRelease := repoRedis.ReleaseRawLockOnCore(ctx, variables.RedisKeyArticlesRebuildLck); errRelease != nil {
			numan_log.Warn(ctx).Err(errRelease).Msg("Impossible de libérer le verrou distribué RebuildArticlesIndex")
		}
	}()

	var activeArticles []article_models.ArticlePayload
	l3Articles, errL3 := postgres.FuncLoadActiveArticles(ctx)
	if errL3 == nil && len(l3Articles) > 0 {
		activeArticles = l3Articles
	} else {
		l2Articles, errL2 := mongo.MongoLoadActiveArticles(ctx)
		if errL2 == nil && len(l2Articles) > 0 {
			activeArticles = l2Articles
		} else if errL3 != nil && errL2 != nil {
			numan_log.Warn(ctx).Err(errL3).Msg("RebuildArticlesIndex : L3 et L2 indisponibles")
			return []article_models.ArticlePayload{}, nil
		}
	}

	// Suppression Cluster-safe (Pipeline de DEL unitaires, zéro CROSSSLOT)
	if errDel := repoRedis.DeleteKeysOnObjects(ctx, variables.RedisKeyArticlesIndexData, variables.RedisKeyArticlesIndexOrder); errDel != nil {
		numan_log.Warn(ctx).Err(errDel).Action(numan_log.ActionEvict).Msg("Impossible de nettoyer les clés d'index articles L1 avant reconstruction")
	}

	validArticles := make([]article_models.ArticlePayload, 0, len(activeArticles))
	for _, art := range activeArticles {
		if art.ID <= 0 || art.Visibility < 0 {
			continue
		}
		art.Normalize()
		if err := SetArticleInCache(ctx, art); err != nil {
			// Error already wrapped by SetArticleInCache; propagate it without wrapping again.
			return nil, err
		}
		validArticles = append(validArticles, art)
	}

	if err := repoRedis.SetOnObjects(ctx, variables.RedisKeyArticlesIndexInit, "1", 0); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible d'enregistrer le marqueur d'initialisation de l'index des articles.",
			err,
		)
	}

	sortArticlesDescending(validArticles)
	return validArticles, nil
}

func sortArticlesDescending(articles []article_models.ArticlePayload) {
	sort.Slice(articles, func(i, j int) bool {
		if articles[i].CreatedAt != articles[j].CreatedAt {
			return articles[i].CreatedAt > articles[j].CreatedAt
		}
		return articles[i].ID > articles[j].ID
	})
}
