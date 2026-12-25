package postgres

import (
	"context"
	"database/sql"
	json "github.com/goccy/go-json"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/lib/pq"
)

// FuncLoadUserSettings charge les paramètres complets d'un utilisateur (incluant son ADN algorithmique)
func FuncLoadUserSettings(ctx context.Context, userID int64) (user_settings_models.UserSettingsPayload, error) {
	if postgres.ReadDB() == nil {
		return user_settings_models.UserSettingsPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	query := `SELECT id, user_id, privacy, notifications, display_and_content, telemetry_vector, telemetry_tags, telemetry_timestamp, telemetry_lang_weights
	          FROM auth.func_load_user_settings(NULL, $1)`

	var s user_settings_models.UserSettingsPayload
	var privacyBytes, notifBytes, displayBytes, langWeightsBytes []byte

	err := postgres.ReadDB().QueryRowContext(ctx, query, userID).Scan(
		&s.ID,
		&s.UserID,
		&privacyBytes,
		&notifBytes,
		&displayBytes,
		pq.Array(&s.TelemetryVector),
		pq.Array(&s.TelemetryTags),
		&s.TelemetryTimestamp,
		&langWeightsBytes,
	)

	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			// Ce n'est pas une erreur, l'utilisateur n'a simplement pas encore de settings
			return s, nil
		}
		return user_settings_models.UserSettingsPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les paramètres de l'utilisateur.",
			err,
		)
	}

	// Conversion des JSONB en Map
	if len(privacyBytes) > 0 {
		if err := json.Unmarshal(privacyBytes, &s.Privacy); err != nil {
			return user_settings_models.UserSettingsPayload{}, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de désérialiser les paramètres de confidentialité.",
				err,
			)
		}
	}
	if len(notifBytes) > 0 {
		if err := json.Unmarshal(notifBytes, &s.Notifications); err != nil {
			return user_settings_models.UserSettingsPayload{}, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de désérialiser les paramètres de notification.",
				err,
			)
		}
	}
	if len(displayBytes) > 0 {
		if err := json.Unmarshal(displayBytes, &s.DisplayAndContent); err != nil {
			return user_settings_models.UserSettingsPayload{}, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de désérialiser les paramètres d'affichage et de contenu.",
				err,
			)
		}
	}
	if len(langWeightsBytes) > 0 {
		if err := json.Unmarshal(langWeightsBytes, &s.TelemetryLangWeights); err != nil {
			return user_settings_models.UserSettingsPayload{}, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de désérialiser la jauge linguistique télémétrique.",
				err,
			)
		}
	}

	return s, nil
}

// FuncLoadUserSettingsByUserIDs charge en 1 seule requête SQL les paramètres complets
// d'un lot d'utilisateurs (sémantique identique à auth.func_get_user_settings).
func FuncLoadUserSettingsByUserIDs(ctx context.Context, userIDs []int64) ([]user_settings_models.UserSettingsPayload, error) {
	if len(userIDs) == 0 {
		return []user_settings_models.UserSettingsPayload{}, nil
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

	const query = `SELECT s.id, s.user_id, s.privacy, s.notifications, s.display_and_content,
	                      s.telemetry_vector, s.telemetry_tags, COALESCE(s.telemetry_timestamp, 0),
	                      COALESCE(s.telemetry_lang_weights, '{}'::jsonb)
	               FROM auth.user_settings s WHERE s.user_id = ANY($1)`

	rows, err := db.QueryContext(ctx, query, pq.Array(userIDs))
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les paramètres utilisateurs en lot.",
			err,
		)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_load_user_settings_by_user_ids").Err(errClose).Msg("postgres_rows_close_failed")
		}
	}()

	results := make([]user_settings_models.UserSettingsPayload, 0, len(userIDs))
	for rows.Next() {
		var s user_settings_models.UserSettingsPayload
		var privacyBytes, notifBytes, displayBytes, langWeightsBytes []byte

		if errScan := rows.Scan(
			&s.ID,
			&s.UserID,
			&privacyBytes,
			&notifBytes,
			&displayBytes,
			pq.Array(&s.TelemetryVector),
			pq.Array(&s.TelemetryTags),
			&s.TelemetryTimestamp,
			&langWeightsBytes,
		); errScan != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de lire les paramètres utilisateurs en lot.",
				errScan,
			)
		}

		if len(privacyBytes) > 0 && string(privacyBytes) != "{}" {
			if err := json.Unmarshal(privacyBytes, &s.Privacy); err != nil {
				return nil, numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeDatabaseError,
					"Impossible de désérialiser les paramètres de confidentialité.",
					err,
				)
			}
		}
		if len(notifBytes) > 0 && string(notifBytes) != "{}" {
			if err := json.Unmarshal(notifBytes, &s.Notifications); err != nil {
				return nil, numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeDatabaseError,
					"Impossible de désérialiser les paramètres de notification.",
					err,
				)
			}
		}
		if len(displayBytes) > 0 && string(displayBytes) != "{}" {
			if err := json.Unmarshal(displayBytes, &s.DisplayAndContent); err != nil {
				return nil, numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeDatabaseError,
					"Impossible de désérialiser les paramètres d'affichage et de contenu.",
					err,
				)
			}
		}
		if len(langWeightsBytes) > 0 && string(langWeightsBytes) != "{}" {
			if err := json.Unmarshal(langWeightsBytes, &s.TelemetryLangWeights); err != nil {
				return nil, numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeDatabaseError,
					"Impossible de désérialiser la jauge linguistique télémétrique.",
					err,
				)
			}
		}
		results = append(results, s)
	}
	if errErr := rows.Err(); errErr != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les paramètres utilisateurs en lot.",
			errErr,
		)
	}

	return results, nil
}
