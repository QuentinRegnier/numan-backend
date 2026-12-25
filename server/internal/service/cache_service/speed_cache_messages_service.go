package cache_service

import (
	"context"
	"strconv"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
)

// ############################################################################
// # SERVICE : SPEED CACHE (MESSAGES ET TIMELINE)
// ############################################################################

// GetMessageIDsFromSpeedCache résout l'index en L1 (ZSET), en appliquant
// le Plafond Temporel (frozenID) pour gérer la pagination bidirectionnelle.
func GetMessageIDsFromSpeedCache(ctx context.Context, conversationID int64, offsetMessageID int64, paginationLimit int64, scrollDirection string, frozenMessageID int64) ([]int64, error) {
	var idStringsList []string
	var errRedis error

	// ── ÉTAPE 1 : TENTATIVE L1 (ZSET) ───────────────────────────────────────

	if scrollDirection == "top" {
		// Chargement de l'historique (les plus anciens)
		maxScoreThreshold := "+inf"

		// RÈGLE DE GEL : Si un plafond existe, c'est notre maximum absolu
		if frozenMessageID > 0 {
			maxScoreThreshold = strconv.FormatInt(frozenMessageID, 10)
		}

		// GESTION DU SCROLL : L'offset remplace le plafond SEULEMENT s'il est plus petit
		if offsetMessageID > 0 {
			if frozenMessageID > 0 && offsetMessageID > frozenMessageID {
				// Anti-triche : L'utilisateur scrolle depuis un ID du futur, on le cap au gel !
				maxScoreThreshold = strconv.FormatInt(frozenMessageID, 10)
			} else {
				// Parenthèse ouverte = borne exclusive dans la syntaxe Redis
				maxScoreThreshold = "(" + strconv.FormatInt(offsetMessageID, 10)
			}
		}

		idStringsList, errRedis = redis.MessagesIndex.ZRevRangeByScore(ctx, conversationID, maxScoreThreshold, "-inf", paginationLimit)

	} else {
		// Nouveaux messages (les plus récents)
		minScoreThreshold := "-inf"
		if offsetMessageID > 0 {
			minScoreThreshold = "(" + strconv.FormatInt(offsetMessageID, 10) // Exclusif
		}

		maxScoreThreshold := "+inf"
		if frozenMessageID > 0 {
			maxScoreThreshold = strconv.FormatInt(frozenMessageID, 10) // Ne doit jamais dépasser le gel
		}

		idStringsList, errRedis = redis.MessagesIndex.ZRangeByScore(ctx, conversationID, minScoreThreshold, maxScoreThreshold, paginationLimit)
	}

	// ── ÉTAPE 2 : VÉRIFICATION DU CACHE HOLE ET FALLBACK L3 ─────────────────

	if errRedis != nil || len(idStringsList) < int(paginationLimit) {

		if errRedis != nil {
			numan_log.Warn(ctx).Err(errRedis).Dep(numan_log.DepRedis).ConversationID(conversationID).Msg("messages_index_l1_read_failed")
		}

		// FALLBACK ABSOLU L3 (Cold Storage)
		postgresIDsList, errPg := postgres.FuncLoadMessageIDsPaginated(ctx, conversationID, offsetMessageID, paginationLimit, scrollDirection, frozenMessageID)
		if errPg != nil {
			// Error already wrapped by FuncLoadMessageIDsPaginated; propagate it without wrapping again.
			return nil, errPg
		}

		// RÉHYDRATATION DE L'INDEX L1 (Auto-guérison massive et asynchrone en 1 pipeline)
		if len(postgresIDsList) > 0 {
			go func(repairedIDs []int64) {
				backgroundCtx := numan_log.DetachContext(ctx)
				items := make([]redis.ZAddItem, len(repairedIDs))
				for i, repairedID := range repairedIDs {
					items[i] = redis.ZAddItem{
						Score:  float64(repairedID),
						Member: strconv.FormatInt(repairedID, 10),
					}
				}
				if err := redis.MessagesIndex.ZAddBatchMembers(backgroundCtx, conversationID, items); err != nil {
					numan_log.Warn(backgroundCtx).Err(err).Dep(numan_log.DepRedis).ConversationID(conversationID).Action(numan_log.ActionHydrate).Msg("messages_index_l1_rehydration_failed")
				}
				if err := redis.MessagesIndex.RefreshTTL(backgroundCtx, conversationID); err != nil {
					numan_log.Warn(backgroundCtx).Err(err).Dep(numan_log.DepRedis).ConversationID(conversationID).Msg("messages_index_ttl_refresh_failed")
				}
			}(postgresIDsList)
		}

		return postgresIDsList, nil
	}

	// ── ÉTAPE 3 : PARSING DES IDs TROUVÉS EN L1 ─────────────────────────────

	finalParsedIDs := pkg.ParseInt64List(idStringsList)

	return finalParsedIDs, nil
}
