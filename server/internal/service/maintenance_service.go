package service

import (
	"context"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"go.mongodb.org/mongo-driver/bson"
)

// ############################################################################
// # MAINTENANCE ET NETTOYAGE DES CACHES (GARBAGE COLLECTION)
// ############################################################################

// cleanMongo effectue une purge temporelle glissante (Sliding TTL) sur le Warm Storage.
// Tous les documents non accédés ("last_use") depuis 30 jours sont évincés.
func cleanMongo() {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	recentDatabase := mongo.MongoClient.Database(variables.MongoDatabaseName)

	// 1. Découverte dynamique de toutes les collections
	collectionNames, err := recentDatabase.ListCollectionNames(ctx, bson.D{})
	if err != nil {
		numan_log.Error(ctx).Err(err).Dep(numan_log.DepMongo).Msg("mongo_purge_list_collections_failed")
		return
	}

	// 2. Le seuil de péremption : 30 jours dans le passé
	expirationThreshold := domain.NowTime().AddDate(0, 0, -30)
	deletionFilter := bson.M{
		"last_use": bson.M{
			"$lt": expirationThreshold,
		},
	}

	// 3. Purge itérative
	for _, collectionName := range collectionNames {
		targetCollection := recentDatabase.Collection(collectionName)

		deletionResult, errDelete := targetCollection.DeleteMany(ctx, deletionFilter)
		if errDelete != nil {
			numan_log.Error(ctx).Err(errDelete).Dep(numan_log.DepMongo).Collection(collectionName).Msg("mongo_sliding_purge_failed")
			continue
		}

		if deletionResult.DeletedCount > 0 {
			numan_log.Info(ctx).
				Dep(numan_log.DepMongo).
				Collection(collectionName).
				Int64("deleted_count", deletionResult.DeletedCount).
				Msg("mongo_sliding_purge_completed")
		}
	}
}

// cleanRedis vide l'intégralité du cache L1. Utilisé uniquement en environnement de Dev ou lors d'un Hard Reset.
func cleanRedis() {
	// Sécurité anti-crash unifiée via la couche d'accès
	if !redis.IsReady() {
		numan_log.Warn(context.Background()).Dep(numan_log.DepRedis).Msg("redis_cleanup_skipped_not_ready")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err := redis.FlushDB(ctx)
	if err != nil {
		numan_log.Error(ctx).Err(err).Dep(numan_log.DepRedis).Msg("redis_flush_failed")
		return
	}

	numan_log.Info(ctx).Dep(numan_log.DepRedis).Msg("redis_flush_completed")
}

// InitData orchestre le grand nettoyage au démarrage du serveur si le flag CLEAN_DB_ON_STARTUP est actif.
func InitData() {
	numan_log.Info(context.Background()).Msg("startup_hard_reset_started")
	cleanMongo()
	cleanRedis()
	numan_log.Info(context.Background()).Msg("startup_hard_reset_completed")
}
