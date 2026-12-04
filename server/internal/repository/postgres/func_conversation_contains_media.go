package postgres

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

// FuncConversationContainsMedia vérifie en L3 (PostgreSQL) qu'un média appartient bien
// à la conversation demandée (avatar de conversation ou pièce jointe d'un message visible
// dans la limite éventuelle de frozenMessageID).
func FuncConversationContainsMedia(ctx context.Context, conversationID, mediaID, frozenMessageID int64) (bool, error) {
	if infradb.ReadDB() == nil {
		return false, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	const query = `SELECT messaging.func_conversation_contains_media($1, $2, $3)`
	var exists bool
	if err := infradb.ReadDB().QueryRowContext(ctx, query, conversationID, mediaID, frozenMessageID).Scan(&exists); err != nil {
		return false, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de vérifier l'appartenance du média à la conversation.",
			err,
		)
	}
	return exists, nil
}
