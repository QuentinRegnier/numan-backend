package worker

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"go.mongodb.org/mongo-driver/bson"
)

// ############################################################################
// # WORKER : REACTION CLEANUP (GARBAGE COLLECTOR DES RÉACTIONS)
// ############################################################################

// processReactionCleanup orchestre la purge des réactions en base de données.
func processReactionCleanup(ctx context.Context) {
	// ── ÉTAPE 1 : IDENTIFICATION ET PURGE L3 (POSTGRESQL - SOURCE DE VÉRITÉ) ──
	// La fonction SQL vérifie l'existence et la visibilité du message parent.
	// Elle supprime les réactions orphelines et nous retourne la liste des messages impactés.
	orphanMessageIDs, errPg := postgres.FuncDeleteOrphanReactions(ctx)
	if errPg != nil {
		numan_log.Error(ctx).Err(errPg).Worker("reaction_cleanup").Dep(numan_log.DepPostgres).Msg("reaction_cleanup_postgres_purge_failed")
		return
	}

	if len(orphanMessageIDs) == 0 {
		return // Rien à nettoyer ce cycle
	}

	numan_log.Info(ctx).Worker("reaction_cleanup").Dep(numan_log.DepPostgres).Count(len(orphanMessageIDs)).Msg("reaction_cleanup_postgres_purged")

	// ── ÉTAPE 2 : PURGE DU WARM STORAGE L2 (MONGODB) ──────────────────────────
	// On répercute la suppression sur Mongo pour éviter des réactions fantômes
	// en cas de Fallback L3 -> L2. (Le L1 est généralement géré dynamiquement par l'application).
	if mongo.MessageReactions != nil {
		_, errMongo := mongo.MessageReactions.DB.Collection(mongo.MessageReactions.Name).DeleteMany(ctx, bson.M{
			"message_id": bson.M{"$in": orphanMessageIDs},
		})

		if errMongo != nil {
			numan_log.Error(ctx).Err(errMongo).Worker("reaction_cleanup").Dep(numan_log.DepMongo).Collection(mongo.MessageReactions.Name).Count(len(orphanMessageIDs)).Msg("reaction_cleanup_mongo_purge_failed")
		}
	}
}
