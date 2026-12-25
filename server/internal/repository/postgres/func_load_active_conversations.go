package postgres

import (
	"context"
	"database/sql"
	json "github.com/goccy/go-json"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

func FuncLoadActiveConversations(ctx context.Context) ([]lite_models.ConvLiteRequest, error) {
	if postgres.ReadDB() == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	query := `SELECT id, type, title, description, avatar_id, last_message_id, settings, external_link, lang, is_partner, pin_slot FROM messaging.func_load_active_conversations()`
	rows, err := postgres.ReadDB().QueryContext(ctx, query)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les conversations actives.",
			err,
		)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_load_active_conversations").Err(err).Msg("postgres_rows_close_failed")
		}
	}()

	results := make([]lite_models.ConvLiteRequest, 0)
	for rows.Next() {
		var cid int64
		var cType int
		var title sql.NullString
		var lastMsgID sql.NullInt64
		var description sql.NullString
		var avatarID sql.NullInt64
		var settingsRaw sql.NullString
		var externalLinksRaw sql.NullString
		var lang sql.NullString
		var isPartner bool
		var pinSlot sql.NullInt64

		if err := rows.Scan(&cid, &cType, &title, &description, &avatarID, &lastMsgID, &settingsRaw, &externalLinksRaw, &lang, &isPartner, &pinSlot); err == nil {
			meta := lite_models.ConvLiteRequest{ID: cid, Type: cType, IsPartner: isPartner}
			if title.Valid {
				meta.Title = title.String
			}
			if description.Valid {
				meta.Description = description.String
			}
			if avatarID.Valid {
				meta.AvatarID = avatarID.Int64
			}
			if lastMsgID.Valid {
				meta.LastMessageID = lastMsgID.Int64
			}
			if lang.Valid {
				meta.Lang = lang.String
			}
			if pinSlot.Valid {
				meta.PinSlot = int(pinSlot.Int64)
			}
			if settingsRaw.Valid && settingsRaw.String != "" && settingsRaw.String != "{}" {
				if err := json.Unmarshal([]byte(settingsRaw.String), &meta.Settings); err != nil {
					return nil, numan_error.NewAppError(
						http.StatusInternalServerError,
						numan_error.CodeDatabaseError,
						"Impossible de désérialiser les paramètres de la conversation.",
						err,
					)
				}
			}
			if externalLinksRaw.Valid && externalLinksRaw.String != "" {
				if err := json.Unmarshal([]byte(externalLinksRaw.String), &meta.ExternalLink); err != nil {
					return nil, numan_error.NewAppError(
						http.StatusInternalServerError,
						numan_error.CodeDatabaseError,
						"Impossible de désérialiser les liens externes de la conversation.",
						err,
					)
				}
			}
			if meta.Type == variables.ConversationTypeCommunityPub {
				meta.Mode = string(models.ResolveCommunityModeFromWritePermission(meta.Settings.WritePermission))
			}
			results = append(results, meta)
		}
	}

	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les conversations actives.",
			err,
		)
	}

	return results, nil
}
