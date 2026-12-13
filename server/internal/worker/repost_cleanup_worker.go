package worker

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"go.mongodb.org/mongo-driver/bson"
)

// ############################################################################
// # WORKER : REPOST CLEANUP (GARBAGE COLLECTOR ASYNCHRONE DES REPOSTS ORPHELINS)
// ############################################################################

// processRepostCleanup purge progressivement les pointeurs de republications orphelins
// (dont le post parent a été supprimé, modéré ou passé en privé) sur L3 -> L2 -> L1,
// y compris user_reposts_index et les tags techniques VIP `user:<B_id>`.
func processRepostCleanup(ctx context.Context) {
	// ── ÉTAPE 1 : IDENTIFICATION ET SOFT-DELETE L3 (POSTGRESQL) ─────────────
	orphans, errPg := postgres.FuncDeleteOrphanReposts(ctx)
	if errPg != nil {
		numan_log.Error(ctx).Err(errPg).Worker("repost_cleanup").Dep(numan_log.DepPostgres).Msg("repost_cleanup_postgres_purge_failed")
		return
	}
	if len(orphans) == 0 {
		return
	}

	numan_log.Info(ctx).Worker("repost_cleanup").Dep(numan_log.DepPostgres).Count(len(orphans)).Msg("repost_cleanup_postgres_purged")

	orphanPostIDSet := make(map[int64]struct{})
	orphanPostIDs := make([]int64, 0, len(orphans))
	for _, rec := range orphans {
		if _, exists := orphanPostIDSet[rec.OriginalPostID]; !exists {
			orphanPostIDSet[rec.OriginalPostID] = struct{}{}
			orphanPostIDs = append(orphanPostIDs, rec.OriginalPostID)
		}
	}

	// ── ÉTAPE 2 : PURGE DU WARM STORAGE L2 (MONGODB) ────────────────────────
	if mongo.Reposts != nil && mongo.Reposts.DB != nil {
		if _, errMongo := mongo.Reposts.DB.Collection(mongo.Reposts.Name).DeleteMany(ctx, bson.M{
			"original_post_id": bson.M{"$in": orphanPostIDs},
		}); errMongo != nil {
			numan_log.Error(ctx).Err(errMongo).Worker("repost_cleanup").Dep(numan_log.DepMongo).Collection(mongo.Reposts.Name).Count(len(orphanPostIDs)).Msg("repost_cleanup_mongo_purge_failed")
		}
	}

	// ── ÉTAPE 3 : PURGE L1 (user_reposts_index, RepostObjects, PostRepostsSet, tags user:<B_id>)
	for _, rec := range orphans {
		_ = cache_service.DeleteRepostFromObjectCache(ctx, rec.RepostID)
		_ = cache_service.RemoveRepostFromUserIndex(ctx, rec.UserID, rec.RepostID, rec.OriginalPostID)
		_ = cache_service.RemoveVIPRepostTag(ctx, post_models.PostPayload{ID: rec.OriginalPostID}, rec.UserID)
	}
	for _, postID := range orphanPostIDs {
		cache_service.PurgeVIPRepostTagsForPost(ctx, post_models.PostPayload{ID: postID})
		if redis.PostRepostsSet != nil && redis.PostRepostsSet.IsReady() {
			_ = redis.PostRepostsSet.DeleteObject(ctx, postID)
		}
	}
}
