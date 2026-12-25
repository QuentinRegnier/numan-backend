package cache_service

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : SPEED CACHE (COMMUNAUTÉS)
// ############################################################################

// StoreCommunityLiteInSpeedCache sauvegarde un objet CommunityLiteRequest
// et met à jour l'index Lexicographique pour l'autocomplétion.
func StoreCommunityLiteInSpeedCache(ctx context.Context, communityLitePayload lite_models.CommunityLiteRequest) error {
	lexicographicValue := fmt.Sprintf("%s:%d", strings.ToLower(communityLitePayload.Name), communityLitePayload.ID)

	errZAdd := redis.CommunitiesLex.ZAdd(ctx, variables.LexicographicGlobalKey, 0, lexicographicValue)
	if errZAdd != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible d'indexer la communauté dans le dictionnaire du cache.",
			errZAdd,
		)
	}

	errSet := redis.SpeedCommunity.SetObject(ctx, communityLitePayload.ID, communityLitePayload)
	if errSet != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de sauvegarder la communauté dans le cache.",
			errSet,
		)
	}

	return nil
}

// updateCommunityMemberCountInSpeedCache met à jour le compteur de membres en RAM (O(1)).
func updateCommunityMemberCountInSpeedCache(ctx context.Context, communityID int64, delta int) {
	if delta == 0 {
		return
	}

	var communityLitePayload lite_models.CommunityLiteRequest

	// On modifie silencieusement seulement si la communauté est bien présente en L1
	errGet := redis.SpeedCommunity.GetObject(ctx, communityID, &communityLitePayload)
	if errGet != nil && !numan_error.Is(errGet, redis.ErrNotFound) {
		numan_log.Warn(ctx).Err(errGet).Dep(numan_log.DepRedis).ConversationID(communityID).Msg("speed_community_l1_read_failed")
	}
	if errGet == nil && communityLitePayload.ID != 0 {
		communityLitePayload.MemberCount += delta
		if communityLitePayload.MemberCount < 0 {
			communityLitePayload.MemberCount = 0
		}

		errSet := redis.SpeedCommunity.SetObject(ctx, communityLitePayload.ID, communityLitePayload)
		if errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).ConversationID(communityID).Msg("speed_community_member_count_update_failed")
		}
	}
}

// SearchCommunitiesByPrefix recherche des communautés en O(log(N)) RAM et les réhydrate.
func SearchCommunitiesByPrefix(ctx context.Context, searchPrefix string, resultOffset, resultLimit int64) ([]lite_models.CommunityLiteRequest, error) {

	// 1. Recherche ultra-rapide dans l'index lexicographique
	lexicographicResultsList, errLex := redis.CommunitiesLex.ZRangeByLex(ctx, variables.LexicographicGlobalKey, strings.ToLower(searchPrefix), resultOffset, resultLimit)
	if errLex != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de rechercher les communautés dans le cache.",
			errLex,
		)
	}

	if len(lexicographicResultsList) == 0 {
		return []lite_models.CommunityLiteRequest{}, nil
	}

	// 2. Extraction des IDs
	extractedCommunityIDs := make([]int64, 0, len(lexicographicResultsList))
	for _, lexResultString := range lexicographicResultsList {
		// Le format stocké est "nom:id"
		if _, idPart, ok := strings.Cut(lexResultString, ":"); ok && strings.IndexByte(idPart, ':') < 0 {
			if parsedID := pkg.ParseInt64(idPart); parsedID != 0 {
				extractedCommunityIDs = append(extractedCommunityIDs, parsedID)
			}
		}
	}

	if len(extractedCommunityIDs) == 0 {
		return []lite_models.CommunityLiteRequest{}, nil
	}

	// 3. Hydratation via MGET sans allocation de map sur la collection SpeedCommunity
	raws, found, errMGet := redis.SpeedCommunity.MGetInt64Strings(ctx, extractedCommunityIDs)
	if errMGet != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible d'hydrater les communautés depuis le cache.",
			errMGet,
		)
	}

	hydratedCommunitiesList := make([]lite_models.CommunityLiteRequest, 0, len(extractedCommunityIDs))

	// 4. On boucle sur l'array originel pour conserver l'ordre alphabétique exact renvoyé par l'index
	for i, requestedID := range extractedCommunityIDs {
		if found[i] {
			var communityLitePayload lite_models.CommunityLiteRequest
			if errUnmarshal := redis.UnmarshalMsgPackString(raws[i], &communityLitePayload); errUnmarshal == nil {
				hydratedCommunitiesList = append(hydratedCommunitiesList, communityLitePayload)
			} else {
				numan_log.Warn(ctx).Err(errUnmarshal).Dep(numan_log.DepRedis).ConversationID(requestedID).Msg("speed_community_unmarshal_failed")
			}
		}
	}

	return hydratedCommunitiesList, nil
}
