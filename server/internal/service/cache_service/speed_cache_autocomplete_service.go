package cache_service

import (
	"context"
	"net/http"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// AutocompleteTextL1Data regroupe les résultats L1 (utilisateurs, présence et communautés)
// résolus en un minimum de RTT Redis tout en préservant l'ordre lexicographique et la tolérance
// aux erreurs partielles par domaine.
type AutocompleteTextL1Data struct {
	Users       []lite_models.UserLiteRequest
	UserOnline  []bool
	Communities []lite_models.CommunityLiteRequest
	UsersErr    error
	CommErr     error
}

// AutocompleteTextL1 interroge en une seule passe L1 (EVALSHA sur Standalone/Sentinel ou
// pipeline/parallèle Cluster-safe) les index lexicographiques et caches rapides des utilisateurs,
// de la présence en ligne et des communautés.
func AutocompleteTextL1(ctx context.Context, prefix string, offset, limit int64) AutocompleteTextL1Data {
	lowerPrefix := strings.ToLower(prefix)
	rawRes := redis.AutocompleteTextL1(ctx, variables.LexicographicGlobalKey, lowerPrefix, offset, limit)

	var out AutocompleteTextL1Data

	if rawRes.UsersErr != nil {
		out.UsersErr = numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de rechercher les utilisateurs dans le cache.",
			rawRes.UsersErr,
		)
	} else if len(rawRes.UserRaws) > 0 {
		out.Users = make([]lite_models.UserLiteRequest, 0, len(rawRes.UserRaws))
		out.UserOnline = make([]bool, 0, len(rawRes.UserRaws))
		for i, raw := range rawRes.UserRaws {
			var userLitePayload lite_models.UserLiteRequest
			if errUnmarshal := redis.UnmarshalMsgPackString(raw, &userLitePayload); errUnmarshal == nil {
				out.Users = append(out.Users, userLitePayload)
				online := i < len(rawRes.UserOnline) && rawRes.UserOnline[i]
				out.UserOnline = append(out.UserOnline, online)
			} else {
				var targetID int64
				if i < len(rawRes.UserIDs) {
					targetID = rawRes.UserIDs[i]
				}
				numan_log.Warn(ctx).Err(errUnmarshal).Dep(numan_log.DepRedis).TargetUserID(targetID).Msg("user_lite_unmarshal_failed")
			}
		}
	}

	if rawRes.CommErr != nil {
		out.CommErr = numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de rechercher les communautés dans le cache.",
			rawRes.CommErr,
		)
	} else if len(rawRes.CommunityRaws) > 0 {
		out.Communities = make([]lite_models.CommunityLiteRequest, 0, len(rawRes.CommunityRaws))
		for i, raw := range rawRes.CommunityRaws {
			var communityLitePayload lite_models.CommunityLiteRequest
			if errUnmarshal := redis.UnmarshalMsgPackString(raw, &communityLitePayload); errUnmarshal == nil {
				out.Communities = append(out.Communities, communityLitePayload)
			} else {
				var targetID int64
				if i < len(rawRes.CommunityIDs) {
					targetID = rawRes.CommunityIDs[i]
				}
				numan_log.Warn(ctx).Err(errUnmarshal).Dep(numan_log.DepRedis).ConversationID(targetID).Msg("speed_community_unmarshal_failed")
			}
		}
	}

	return out
}
