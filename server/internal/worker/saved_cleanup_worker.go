package worker

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"go.mongodb.org/mongo-driver/bson"
)

// ############################################################################
// # WORKER : SAVED CLEANUP (GARBAGE COLLECTOR DES SAUVEGARDES ORPHELINES)
// ############################################################################

// processSavedCleanup orchestre la purge des favoris obsolètes en base de données.
func processSavedCleanup(ctx context.Context) {
	// ── ÉTAPE 1 : IDENTIFICATION ET PURGE L3 (POSTGRESQL - SOURCE DE VÉRITÉ) ──
	// PostgreSQL exécute la jointure pour trouver les enregistrements de "save"
	// dont le post parent n'existe plus ou est masqué (visibility < 0 ou = 2).
	orphanPostIDs, errPg := postgres.FuncDeleteOrphanSaved(ctx)
	if errPg != nil {
		numan_log.Error(ctx).Err(errPg).Worker("saved_cleanup").Dep(numan_log.DepPostgres).Msg("saved_cleanup_postgres_purge_failed")
		return
	}

	if len(orphanPostIDs) == 0 {
		return // Rien à nettoyer ce cycle
	}

	numan_log.Info(ctx).Worker("saved_cleanup").Dep(numan_log.DepPostgres).Count(len(orphanPostIDs)).Msg("saved_cleanup_postgres_purged")

	// ── ÉTAPE 2 : PURGE DU WARM STORAGE L2 (MONGODB) ──────────────────────────
	// Afin de maintenir la cohérence des données et éviter les "PostNotFound" côté client,
	// on supprime physiquement les références orphelines du cache secondaire.
	if mongo.Saved != nil {
		_, errMongo := mongo.Saved.DB.Collection(mongo.Saved.Name).DeleteMany(ctx, bson.M{
			"post_id": bson.M{"$in": orphanPostIDs},
		})

		if errMongo != nil {
			numan_log.Error(ctx).Err(errMongo).Worker("saved_cleanup").Dep(numan_log.DepMongo).Collection(mongo.Saved.Name).Count(len(orphanPostIDs)).Msg("saved_cleanup_mongo_purge_failed")
		}
	}
}
