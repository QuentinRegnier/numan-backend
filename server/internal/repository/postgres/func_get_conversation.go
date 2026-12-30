package postgres

import (
	"context"
	"database/sql"
	json "github.com/goccy/go-json"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/lib/pq"
)

func FuncGetConversation(ctx context.Context, convID int64) (conversation_models.ConversationPayload, error) {
	if postgres.ReadDB() == nil {
		return conversation_models.ConversationPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	query := `SELECT messaging.func_get_conversation_json($1)`
	var c conversation_models.ConversationPayload
	var b []byte

	err := postgres.ReadDB().QueryRowContext(ctx, query, convID).Scan(&b)
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return conversation_models.ConversationPayload{}, numan_error.NewNotFound(
				numan_error.CodeNotFound,
				"Conversation introuvable.",
				numan_error.Errorf("conversation %d was not found in PostgreSQL (L3)", convID),
			)
		}
		return conversation_models.ConversationPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de récupérer la conversation.",
			err,
		)
	}

	if b == nil {
		return conversation_models.ConversationPayload{}, numan_error.NewNotFound(
			numan_error.CodeNotFound,
			"Conversation introuvable.",
			numan_error.Errorf("conversation %d was not found in PostgreSQL (L3)", convID),
		)
	}

	if err := json.Unmarshal(b, &c); err != nil {
		return conversation_models.ConversationPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de désérialiser les données de la conversation.",
			err,
		)
	}

	return c, nil
}

// FuncGetConversationsBatch récupère un lot de conversations en 1 requête PostgreSQL (ANY($1))
// en réutilisant la fonction messaging.conv_json(c) existante pour garantir un contrat JSON strictement identique.
func FuncGetConversationsBatch(ctx context.Context, convIDs []int64) (map[int64]conversation_models.ConversationPayload, error) {
	if len(convIDs) == 0 {
		return map[int64]conversation_models.ConversationPayload{}, nil
	}
	if len(convIDs) == 1 {
		c, err := FuncGetConversation(ctx, convIDs[0])
		if err != nil {
			if appErr, ok := numan_error.AsAppError(err); ok && appErr.HTTPStatus == http.StatusNotFound {
				return map[int64]conversation_models.ConversationPayload{}, nil
			}
			return nil, err
		}
		return map[int64]conversation_models.ConversationPayload{c.ID: c}, nil
	}

	db := postgres.ReadDB()
	if db == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	const query = `SELECT messaging.conv_json(c) FROM messaging.conversations c WHERE c.id = ANY($1)`
	rows, err := db.QueryContext(ctx, query, pq.Array(convIDs))
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de récupérer les conversations en lot.",
			err,
		)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_get_conversations_batch").Err(closeErr).Msg("postgres_rows_close_failed")
		}
	}()

	out := make(map[int64]conversation_models.ConversationPayload, len(convIDs))
	for rows.Next() {
		var b []byte
		if errScan := rows.Scan(&b); errScan != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de scanner les données de la conversation.",
				errScan,
			)
		}
		if b == nil {
			continue
		}
		var c conversation_models.ConversationPayload
		if errUn := json.Unmarshal(b, &c); errUn != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de désérialiser les données de la conversation.",
				errUn,
			)
		}
		out[c.ID] = c
	}
	if errIter := rows.Err(); errIter != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les conversations en lot.",
			errIter,
		)
	}
	return out, nil
}
