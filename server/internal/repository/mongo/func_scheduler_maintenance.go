package mongo

import (
	"context"
	"net/http"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	infraMongo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

// MongoCollectionAuditStat résume la taille logique/stockage d'une collection MongoDB L2.
type MongoCollectionAuditStat struct {
	Collection   string
	Count        int64
	SizeBytes    int64
	StorageBytes int64
}

// buildSoftDeletePurgeFilter construit un filtre BSON adapté au schéma réel de chaque collection L2 :
// - messaging.messages utilise `visibility: false` (bool) et `updated_at` int64 ms.
// - content.comments utilise `visibility: -1` et un `updated_at` historique pouvant être DateTime, RFC3339 string ou int64 ms.
// - content.posts / content.articles utilisent `visibility: -1` et `updated_at` int64 ms.
func buildSoftDeletePurgeFilter(collName string, cutoffMs int64) bson.M {
	switch collName {
	case "messaging.messages":
		return bson.M{
			"visibility": false,
			"updated_at": bson.M{"$lte": cutoffMs},
		}
	case "content.comments":
		cutoffTime := domain.MillisToTime(cutoffMs)
		return bson.M{
			"visibility": -1,
			"$or": bson.A{
				bson.M{"updated_at": bson.M{"$lte": primitive.NewDateTimeFromTime(cutoffTime)}},
				bson.M{"updated_at": bson.M{"$lte": cutoffMs}},
				bson.M{"updated_at": bson.M{"$lte": cutoffTime.UTC().Format(time.RFC3339)}},
			},
		}
	default:
		return bson.M{
			"visibility": -1,
			"updated_at": bson.M{"$lte": cutoffMs},
		}
	}
}

// FuncPurgeOldSoftDeletes supprime dans MongoDB L2 les documents soft-deleted plus anciens ou égaux à cutoffMs.
func FuncPurgeOldSoftDeletes(ctx context.Context, cutoffMs int64, collections []string) (int64, error) {
	cutoffs := make(map[string]int64, len(collections))
	for _, collName := range collections {
		cutoffs[collName] = cutoffMs
	}
	return FuncPurgeOldSoftDeletesByCollection(ctx, collections, cutoffs, cutoffMs)
}

// FuncPurgeOldSoftDeletesByCollection supprime dans MongoDB L2 les documents soft-deleted selon un cutoff propre à chaque collection.
func FuncPurgeOldSoftDeletesByCollection(ctx context.Context, collections []string, cutoffs map[string]int64, defaultCutoffMs int64) (int64, error) {
	if infraMongo.MongoClient == nil {
		return 0, nil
	}
	db := infraMongo.MongoClient.Database(variables.MongoDatabaseName)
	var totalDeleted int64
	for _, collName := range collections {
		if ctx.Err() != nil {
			return totalDeleted, ctx.Err()
		}
		cutoff := defaultCutoffMs
		if c, ok := cutoffs[collName]; ok {
			cutoff = c
		}
		filter := buildSoftDeletePurgeFilter(collName, cutoff)
		res, err := db.Collection(collName).DeleteMany(ctx, filter)
		if err != nil {
			return totalDeleted, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Erreur purge soft-deletes MongoDB.", err)
		}
		if res != nil {
			totalDeleted += res.DeletedCount
		}
	}
	return totalDeleted, nil
}

// FuncAuditCollectionStats exécute la commande collStats sur chaque collection demandée pour l'audit d'hygiène L2.
func FuncAuditCollectionStats(ctx context.Context, collections []string) ([]MongoCollectionAuditStat, error) {
	if infraMongo.MongoClient == nil {
		return nil, nil
	}
	db := infraMongo.MongoClient.Database(variables.MongoDatabaseName)
	out := make([]MongoCollectionAuditStat, 0, len(collections))
	for _, collName := range collections {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		var stats struct {
			Size        int64 `bson:"size"`
			StorageSize int64 `bson:"storageSize"`
			Count       int64 `bson:"count"`
		}
		if err := db.RunCommand(ctx, bson.D{{Key: "collStats", Value: collName}}).Decode(&stats); err != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepMongo).Collection(collName).Operation("coll_stats").Err(err).Msg("mongo_coll_stats_failed")
			continue
		}
		out = append(out, MongoCollectionAuditStat{
			Collection:   collName,
			Count:        stats.Count,
			SizeBytes:    stats.Size,
			StorageBytes: stats.StorageSize,
		})
	}
	return out, nil
}

// FuncIsSecondaryNode vérifie si le nœud MongoDB courant est un secondaire du ReplicaSet (seul cas autorisant `compact`).
func FuncIsSecondaryNode(ctx context.Context) bool {
	if infraMongo.MongoClient == nil {
		return false
	}
	db := infraMongo.MongoClient.Database(variables.MongoDatabaseName)
	var helloRes bson.M
	if err := db.RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}).Decode(&helloRes); err != nil {
		numan_log.Warn(ctx).Dep(numan_log.DepMongo).Operation("hello").Err(err).Msg("mongo_secondary_role_check_failed")
		return false
	}
	sec, ok := helloRes["secondary"].(bool)
	return ok && sec
}

// FuncCompactCollectionIfSecondary exécute `compact` sur une collection uniquement si le nœud courant est un secondaire.
func FuncCompactCollectionIfSecondary(ctx context.Context, collectionName string) error {
	if infraMongo.MongoClient == nil || !FuncIsSecondaryNode(ctx) {
		return nil
	}
	db := infraMongo.MongoClient.Database(variables.MongoDatabaseName)
	if err := db.RunCommand(ctx, bson.D{{Key: "compact", Value: collectionName}}).Err(); err != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Erreur lors de la compaction de la collection MongoDB.", err)
	}
	return nil
}

// FuncPurgeConversationsL2 supprime de MongoDB L2 les conversations orphelines purgées en L3
// ainsi que leurs membres, messages et médias associés.
func FuncPurgeConversationsL2(ctx context.Context, conversationIDs []int64, mediaIDs []int64) (int64, error) {
	if infraMongo.MongoClient == nil || (len(conversationIDs) == 0 && len(mediaIDs) == 0) {
		return 0, nil
	}
	db := infraMongo.MongoClient.Database(variables.MongoDatabaseName)
	var total int64

	if len(conversationIDs) > 0 {
		for _, spec := range []struct {
			coll   string
			filter bson.M
		}{
			{coll: "messaging.conversations", filter: bson.M{"_id": bson.M{"$in": conversationIDs}}},
			{coll: "messaging.members", filter: bson.M{"conversation_id": bson.M{"$in": conversationIDs}}},
			{coll: "messaging.messages", filter: bson.M{"conversation_id": bson.M{"$in": conversationIDs}}},
		} {
			res, err := db.Collection(spec.coll).DeleteMany(ctx, spec.filter)
			if err != nil {
				return total, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Erreur purge L2 conversations orphelines.", err)
			}
			if res != nil {
				total += res.DeletedCount
			}
		}
	}

	if len(mediaIDs) > 0 {
		res, err := db.Collection("content.media").DeleteMany(ctx, bson.M{"_id": bson.M{"$in": mediaIDs}})
		if err != nil {
			return total, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Erreur purge L2 médias de conversations orphelines.", err)
		}
		if res != nil {
			total += res.DeletedCount
		}
	}

	return total, nil
}
