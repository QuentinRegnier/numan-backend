package service

import (
	"context"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/cuckoo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
)

// ############################################################################
// # MÉMOIRE DU FEED (Cuckoo Filter Distribué via RedisBloom)
// ############################################################################

// HasSeen vérifie dans le Cuckoo Filter Redis (L1) si l'utilisateur a déjà vu ce post.
func HasSeen(ctx context.Context, userID int64, postID int64) bool {
	hasBeenSeen, err := redis.CuckooSeen.CFExists(ctx, userID, postID)

	if err != nil {
		// FALLBACK TRANSPARENT : Si RedisBloom est indisponible ou la clé a disparu,
		// on retourne 'false' pour accepter le post et éviter un crash de l'application.
		// L'utilisateur risque de voir un doublon, mais l'expérience continue.
		return false
	}

	return hasBeenSeen
}

// HasSeenBatch vérifie en 1 seul pipeline Redis (CF.MEXISTS / CFExistsMany) quels posts ont déjà été vus.
// Fail-open : en cas d'erreur RedisBloom, retourne une map vide (tous considérés non vus).
func HasSeenBatch(ctx context.Context, userID int64, postIDs []int64) map[int64]bool {
	if len(postIDs) == 0 {
		return nil
	}
	seenMap, err := redis.CuckooSeen.CFExistsMany(ctx, userID, postIDs)
	if err != nil {
		return nil
	}
	return seenMap
}

// MarkAsSeen insère le post dans le Cuckoo Filter Redis de l'utilisateur.
func MarkAsSeen(ctx context.Context, userID int64, postID int64) {
	err := redis.CuckooSeen.CFAdd(ctx, userID, postID)
	if err != nil {
		numan_log.Warn(ctx).
			Err(err).
			Dep(numan_log.DepRedis).
			PostID(postID).
			Msg("cuckoo_seen_add_failed")
		return
	}

	// Extension du TTL (Le filtre reste en vie tant que l'utilisateur scrolle activement)
	err = redis.CuckooSeen.RefreshTTL(ctx, userID)
	if err != nil {
		numan_log.Warn(ctx).
			Err(err).
			Dep(numan_log.DepRedis).
			Msg("cuckoo_seen_ttl_refresh_failed")
		return
	}
}

// ResetCuckooFilter détruit le filtre RedisBloom de l'utilisateur de la RAM (L1).
// Utilisé pour l'amnésie algorithmique lors d'un Pull-To-Refresh destructif (/force).
func ResetCuckooFilter(ctx context.Context, userID int64) {
	err := redis.CuckooSeen.DeleteObject(ctx, userID)
	if err != nil {
		numan_log.Warn(ctx).
			Err(err).
			Dep(numan_log.DepRedis).
			Msg("cuckoo_seen_reset_failed")
		return
	}
}

// ############################################################################
// # VÉRIFICATION GLOBALE D'UNICITÉ (Cascade L1 -> L2 -> L3)
// ############################################################################

// IsUnique vérifie l'unicité d'une valeur (ex: Email, Pseudo).
// Retourne 1 si la donnée est absolument unique, 0 si elle existe déjà.
func IsUnique(ctx context.Context, entityType redis.EntityType, fieldName string, valueToCheck string) int {

	// ── ÉTAPE 1 : Cuckoo Filter RAM Universel (Très Rapide) ───────────────
	mightExist, isFilterActive := cuckoo.MightExist(entityType, fieldName, valueToCheck)
	if isFilterActive && !mightExist {
		return 1 // Sûr à 100% que c'est unique. Zéro appel BDD requis !
	}

	// ── ÉTAPE 2 : Speed Cache L1 (Index Lexicographique ZSET) ──────────────
	// Sécurité absolue en mémoire vive pour les Pseudos avant inscription.
	if entityType == redis.EntityUser && fieldName == "username" {
		lowercaseValue := strings.ToLower(valueToCheck)

		lexResults, err := redis.UsersLex.ZRangeByLex(ctx, "lex", lowercaseValue, 0, 1)
		if err == nil && len(lexResults) > 0 {
			// Le format stocké est "username:id"
			if prefix, _, _ := strings.Cut(lexResults[0], ":"); prefix == lowercaseValue {
				return 0 // Refusé : Le pseudo existe déjà en RAM
			}
		}
	}

	// ── ÉTAPE 3 : Warm Storage L2 (MongoDB) ────────────────────────────────
	existsInMongo, errMongo := mongo.MongoCheckUnique(ctx, entityType, fieldName, valueToCheck)
	if errMongo == nil && existsInMongo {
		// AUTO-GUÉRISON L1 : Le Cuckoo Filter RAM l'avait oublié (éviction LFU), on le répare.
		cuckoo.BroadcastCuckooUpdate(cuckoo.ActionAdd, fieldName, valueToCheck)
		return 0
	}

	// ── ÉTAPE 4 : Cold Storage L3 (PostgreSQL - Source de Vérité) ──────────
	existsInPostgres, errPg := postgres.FuncCheckUnique(ctx, entityType, fieldName, valueToCheck)
	if errPg != nil {
		numan_log.Error(ctx).Err(errPg).Dep(numan_log.DepPostgres).Str(numan_log.LogKeyEntityType, string(entityType)).Str("field", fieldName).Msg("uniqueness_check_l3_failed")
		return 0 // SÉCURITÉ (Fail Closed) : Dans le doute (ex: Timeout SQL), on refuse l'inscription.
	} else if existsInPostgres {
		// AUTO-GUÉRISON L1 : On répare le Cuckoo Filter
		cuckoo.BroadcastCuckooUpdate(cuckoo.ActionAdd, fieldName, valueToCheck)
		return 0
	}

	// La donnée a survécu à tous les barrages, elle est unique.
	return 1
}

// ############################################################################
// # AMORÇAGE ET WARM-UP (COLD START)
// ############################################################################

// WarmUpCuckooFilter initialise le filtre en mémoire RAM et le charge avec les données critiques de Postgres.
func WarmUpCuckooFilter(ctx context.Context) error {
	cuckoo.InitCuckooFilter()
	numan_log.Info(ctx).Dep(numan_log.DepCuckoo).Msg("cuckoo_filter_warmup_started")

	// Requête L3 : Récupère uniquement les Pseudos, Emails et Téléphones
	identifiersList, err := postgres.FuncLoadAllUserIdentifiers(ctx)
	if err != nil {
		return err
	}

	injectionCount := 0
	for _, identifiers := range identifiersList {
		if identifiers.Username != nil && *identifiers.Username != "" {
			cuckoo.GlobalCuckoo.Insert([]byte("username:" + *identifiers.Username))
		}
		if identifiers.Email != nil && *identifiers.Email != "" {
			cuckoo.GlobalCuckoo.Insert([]byte("email:" + *identifiers.Email))
		}
		if identifiers.Phone != nil && *identifiers.Phone != "" {
			cuckoo.GlobalCuckoo.Insert([]byte("phone:" + *identifiers.Phone))
		}
		injectionCount++
	}

	numan_log.Info(ctx).Dep(numan_log.DepCuckoo).Count(injectionCount).Msg("cuckoo_filter_warmup_completed")
	return nil
}

// GetGlobalCuckooFillRatio retourne le taux de remplissage courant du Cuckoo Filter RAM global.
func GetGlobalCuckooFillRatio() (float64, bool) {
	return cuckoo.FillRatio()
}

// RebuildCuckooFilterSafe reconstruit le Cuckoo Filter RAM global depuis PostgreSQL sans jamais appeler Fatal.
func RebuildCuckooFilterSafe(ctx context.Context) error {
	identifiersList, err := postgres.FuncLoadAllUserIdentifiers(ctx)
	if err != nil {
		// Error already wrapped by postgres.FuncLoadAllUserIdentifiers; propagate it without wrapping again.
		return err
	}
	cuckoo.InitCuckooFilter()
	for _, identifiers := range identifiersList {
		if identifiers.Username != nil && *identifiers.Username != "" {
			cuckoo.GlobalCuckoo.Insert([]byte("username:" + *identifiers.Username))
		}
		if identifiers.Email != nil && *identifiers.Email != "" {
			cuckoo.GlobalCuckoo.Insert([]byte("email:" + *identifiers.Email))
		}
		if identifiers.Phone != nil && *identifiers.Phone != "" {
			cuckoo.GlobalCuckoo.Insert([]byte("phone:" + *identifiers.Phone))
		}
	}
	return nil
}
