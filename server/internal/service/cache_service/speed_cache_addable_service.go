package cache_service

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : SPEED CACHE (UTILISATEURS AJOUTABLES)
// ############################################################################

// GetAddableUsersFromSpeedCache résout le sous-cache ZSET (Ami > Abonné + Lexicographique) en O(log N).
func GetAddableUsersFromSpeedCache(ctx context.Context, callerID int64, limit int64, offset int64, forceRefresh bool) ([]lite_models.UserLiteRequest, error) {

	zsetTargetKey := redis.SpeedAddable.Key(callerID)

	// ── ÉTAPE 1 : GESTION DU RAFRAÎCHISSEMENT FORCÉ ─────────────────────────
	if forceRefresh {
		errDel := redis.Del(ctx, zsetTargetKey)
		if errDel != nil {
			numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).Msg("speed_addable_purge_failed")
		}
	}

	isZsetPresent, errExists := redis.Exists(ctx, zsetTargetKey)
	if errExists != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de vérifier le cache des utilisateurs ajoutables.",
			errExists,
		)
	}

	// ── ÉTAPE 2 : CACHE MISS (RECONSTRUCTION INTELLIGENTE) ──────────────────
	if !isZsetPresent {
		addableRelationsList, errPg := postgres.FuncLoadAddableRelations(ctx, callerID)
		if errPg != nil {
			// Error already wrapped by FuncLoadAddableRelations; propagate it without wrapping again.
			return nil, errPg
		}

		if len(addableRelationsList) > 0 {
			extractedTargetIDs := make([]int64, len(addableRelationsList))
			for i, relation := range addableRelationsList {
				extractedTargetIDs[i] = relation.TargetID
			}

			var members []string
			raws, found, errMGet := redis.UsersLite.MGetInt64Strings(ctx, extractedTargetIDs)
			if errMGet != nil {
				numan_log.Warn(ctx).Err(errMGet).Dep(numan_log.DepRedis).Msg("speed_addable_users_mget_failed")
			} else {
				members = make([]string, 0, len(extractedTargetIDs))
				for i, relation := range addableRelationsList {
					if !found[i] {
						continue
					}
					var userLitePayload lite_models.UserLiteRequest
					if errUnmarshal := redis.UnmarshalMsgPackString(raws[i], &userLitePayload); errUnmarshal == nil {
						// ASTUCE DE TRI :
						// State 2 (Ami) devient 0. State 1 (Abonné) devient 1.
						// Résultat : "0_alice_123" arrivera toujours avant "1_bob_456" dans l'ordre Lexicographique !
						invertedStateValue := variables.RelationStateFriend - relation.State
						var sb strings.Builder
						sb.Grow(len(userLitePayload.Username) + 24)
						sb.WriteString(strconv.Itoa(invertedStateValue))
						sb.WriteByte('_')
						sb.WriteString(strings.ToLower(userLitePayload.Username))
						sb.WriteByte('_')
						sb.WriteString(strconv.FormatInt(userLitePayload.ID, 10))
						members = append(members, sb.String())
					} else {
						numan_log.Warn(ctx).Err(errUnmarshal).Dep(numan_log.DepRedis).TargetUserID(relation.TargetID).Msg("speed_addable_user_unmarshal_failed")
					}
				}
			}

			// Insertion batchée ZADD + TTL Glissant de 5 minutes en 1 seul pipeline RTT
			if err := redis.SpeedAddable.ZAddManyMembersWithTTL(ctx, callerID, 0, members, 5*time.Minute); err != nil {
				return nil, numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeCacheError,
					"Impossible de reconstruire le cache des utilisateurs ajoutables.",
					err,
				)
			}

		} else {
			// Injection du Marqueur de vide + TTL 5 minutes en 1 seul pipeline RTT
			if err := redis.SpeedAddable.ZAddManyMembersWithTTL(ctx, callerID, 0, []string{variables.SpeedCacheEmptyMarker}, 5*time.Minute); err != nil {
				return nil, numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeCacheError,
					"Impossible de reconstruire le cache des utilisateurs ajoutables.",
					err,
				)
			}
		}
	}

	// ── ÉTAPE 3 : LECTURE PAGINÉE (O(log(N))) ───────────────────────────────
	memberStringsList, errZRange := redis.ZRange(ctx, zsetTargetKey, offset, offset+limit-1)
	if errZRange != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de lire les utilisateurs ajoutables depuis le cache.",
			errZRange,
		)
	}

	parsedFinalIDs := make([]int64, 0, len(memberStringsList))
	for _, memberString := range memberStringsList {
		if memberString == variables.SpeedCacheEmptyMarker {
			continue
		}

		// Équivalent zéro-allocation à len(strings.Split(memberString, "_")) == 3
		if strings.Count(memberString, "_") == 2 {
			idx := strings.LastIndexByte(memberString, '_')
			if parsedID := pkg.ParseInt64(memberString[idx+1:]); parsedID != 0 {
				parsedFinalIDs = append(parsedFinalIDs, parsedID)
			}
		}
	}

	if len(parsedFinalIDs) == 0 {
		return []lite_models.UserLiteRequest{}, nil
	}

	// ── ÉTAPE 4 : HYDRATATION FINALE (MGET O(1) zéro-map) ───────────────────
	raws, found, errFinalMGet := redis.UsersLite.MGetInt64Strings(ctx, parsedFinalIDs)
	if errFinalMGet != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de charger les détails des utilisateurs ajoutables depuis le cache.",
			errFinalMGet,
		)
	}

	hydratedUsersList := make([]lite_models.UserLiteRequest, 0, len(parsedFinalIDs))
	for i, finalID := range parsedFinalIDs {
		if !found[i] {
			continue
		}
		var userLitePayload lite_models.UserLiteRequest
		if errUnmarshal := redis.UnmarshalMsgPackString(raws[i], &userLitePayload); errUnmarshal == nil {
			hydratedUsersList = append(hydratedUsersList, userLitePayload)
		} else {
			numan_log.Warn(ctx).Err(errUnmarshal).Dep(numan_log.DepRedis).TargetUserID(finalID).Msg("speed_addable_user_unmarshal_failed")
		}
	}

	return hydratedUsersList, nil
}
