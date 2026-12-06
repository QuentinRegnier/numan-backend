package worker

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"go.mongodb.org/mongo-driver/bson"
)

// ############################################################################
// # WORKER : LIKE CLEANUP (GARBAGE COLLECTOR DES LIKES ORPHELINS)
// ############################################################################

// processLikeCleanup centralise la logique de purge en cascade (L3 -> L2).
func processLikeCleanup(ctx context.Context) {
	// ── ÉTAPE 1 : IDENTIFICATION ET PURGE L3 (POSTGRESQL - SOURCE DE VÉRITÉ) ──
	// PostgreSQL exécute la jointure pour trouver les likes sans cible existante
	// et les supprime. Il nous retourne la liste de ce qu'il a supprimé.
	orphanTargets, errPg := postgres.FuncDeleteOrphanLikes(ctx)
	if errPg != nil {
		numan_log.Error(ctx).Err(errPg).Worker("like_cleanup").Dep(numan_log.DepPostgres).Msg("like_cleanup_postgres_purge_failed")
		return
	}

	if len(orphanTargets) == 0 {
		return // Rien à nettoyer ce cycle, on s'arrête ici.
	}

	numan_log.Info(ctx).Worker("like_cleanup").Dep(numan_log.DepPostgres).Count(len(orphanTargets)).Msg("like_cleanup_postgres_purged")

	// ── ÉTAPE 2 : TRI PAR TYPE DE CIBLE POUR LA PURGE NOSQL ───────────────────
	var postIDs []int64
	var commentIDs []int64

	for _, target := range orphanTargets {
		// TargetType = 0 (Post), TargetType = 1 (Commentaire)
		if target.TargetType == 0 {
			postIDs = append(postIDs, target.TargetID)
		} else if target.TargetType == 1 {
			commentIDs = append(commentIDs, target.TargetID)
		}
	}

	// ── ÉTAPE 3 : PURGE DU WARM STORAGE L2 (MONGODB) ──────────────────────────
	// On doit répercuter cette suppression physique sur Mongo pour éviter
	// que le Cache L2 ne renvoie des likes fantômes lors d'un Fallback.
	if mongo.Likes != nil {
		// Purge des likes de posts
		if len(postIDs) > 0 {
			_, errMongoPost := mongo.Likes.DB.Collection(mongo.Likes.Name).DeleteMany(ctx, bson.M{
				"target_type": 0,
				"target_id":   bson.M{"$in": postIDs},
			})
			if errMongoPost != nil {
				numan_log.Error(ctx).Err(errMongoPost).Worker("like_cleanup").Dep(numan_log.DepMongo).Collection(mongo.Likes.Name).Count(len(postIDs)).Msg("like_cleanup_mongo_posts_purge_failed")
			}
		}

		// Purge des likes de commentaires
		if len(commentIDs) > 0 {
			_, errMongoComment := mongo.Likes.DB.Collection(mongo.Likes.Name).DeleteMany(ctx, bson.M{
				"target_type": 1,
				"target_id":   bson.M{"$in": commentIDs},
			})
			if errMongoComment != nil {
				numan_log.Error(ctx).Err(errMongoComment).Worker("like_cleanup").Dep(numan_log.DepMongo).Collection(mongo.Likes.Name).Count(len(commentIDs)).Msg("like_cleanup_mongo_comments_purge_failed")
			}
		}
	}
}
