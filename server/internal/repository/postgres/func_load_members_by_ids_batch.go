package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	json "github.com/goccy/go-json"
	"github.com/lib/pq"
)

// FuncLoadMembersByIDsBatch récupère en une seule requête PostgreSQL (ANY($2)) un lot de membres
// d'une conversation avec la même sémantique d'unread_count que messaging.func_get_member.
func FuncLoadMembersByIDsBatch(ctx context.Context, convID int64, userIDs []int64) (map[int64]member_models.MemberPayload, error) {
	if len(userIDs) == 0 {
		return map[int64]member_models.MemberPayload{}, nil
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

	query := `SELECT id, conversation_id, user_id, role, settings, joined_at, unread_count, frozen_message_id, last_read_message_id, created_at, updated_at FROM messaging.func_load_members_by_ids_batch($1, $2)`
	rows, err := db.QueryContext(ctx, query, convID, pq.Array(userIDs))
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de récupérer les membres en lot.",
			err,
		)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_load_members_by_ids_batch").Err(closeErr).Msg("postgres_rows_close_failed")
		}
	}()

	out := make(map[int64]member_models.MemberPayload, len(userIDs))
	var (
		lastSettingsBuf [192]byte
		lastSettingsLen int
		lastSettings    member_models.MemberSettings
		hasLastSettings bool
	)
	for rows.Next() {
		var m member_models.MemberPayload
		var frozenID sql.NullInt64
		var lastID sql.NullInt64
		var settingsRaw sql.RawBytes

		if err := rows.Scan(
			&m.ID, &m.ConversationID, &m.UserID, &m.Role, &settingsRaw, &m.JoinedAt, &m.UnreadCount, &frozenID, &lastID, &m.CreatedAt, &m.UpdatedAt,
		); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de scanner les données du membre.",
				err,
			)
		}
		if frozenID.Valid {
			m.FrozenMessageID = frozenID.Int64
		}
		if lastID.Valid {
			m.LastReadMessageID = lastID.Int64
		}
		if len(settingsRaw) > 0 && !(len(settingsRaw) == 2 && settingsRaw[0] == '{' && settingsRaw[1] == '}') {
			if hasLastSettings && len(settingsRaw) == lastSettingsLen && bytes.Equal(settingsRaw, lastSettingsBuf[:lastSettingsLen]) {
				m.Settings = lastSettings
			} else {
				if err := json.Unmarshal(settingsRaw, &m.Settings); err != nil {
					return nil, numan_error.NewAppError(
						http.StatusInternalServerError,
						numan_error.CodeDatabaseError,
						"Impossible de désérialiser les paramètres du membre.",
						err,
					)
				}
				if len(settingsRaw) <= len(lastSettingsBuf) {
					lastSettingsLen = copy(lastSettingsBuf[:], settingsRaw)
					lastSettings = m.Settings
					hasLastSettings = true
				}
			}
		}
		out[m.UserID] = m
	}
	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les membres.",
			err,
		)
	}
	return out, nil
}

// parsePackedMemberLiteLines décode les lignes "convID,userID,role,unread,frozen,lastRead,joinedAt,isMuted,muteExpire,pinned,autoDL,restrictedUntil"
// produites par FuncLoadMembersLiteByIDsBatch en 0 allocation par membre.
func parsePackedMemberLiteLines(raw []byte, expectedCap int) []lite_models.MemberLiteRequest {
	if len(raw) == 0 {
		return nil
	}
	out := make([]lite_models.MemberLiteRequest, 0, expectedCap)
	pos := 0
	n := len(raw)
	for pos < n {
		var fields [12]int64
		fIdx := 0
		var cur int64
		neg := false
		hasDigit := false
		for pos < n {
			ch := raw[pos]
			pos++
			if ch == '\n' {
				if hasDigit && fIdx < 12 {
					if neg {
						cur = -cur
					}
					fields[fIdx] = cur
					fIdx++
				}
				break
			}
			if ch == ',' {
				if fIdx < 12 {
					if neg {
						cur = -cur
					}
					fields[fIdx] = cur
					fIdx++
				}
				cur = 0
				neg = false
				hasDigit = false
				continue
			}
			if ch == '-' && !hasDigit {
				neg = true
				continue
			}
			if ch >= '0' && ch <= '9' {
				cur = cur*10 + int64(ch-'0')
				hasDigit = true
			}
		}
		if pos == n && hasDigit && fIdx < 12 {
			if neg {
				cur = -cur
			}
			fields[fIdx] = cur
			fIdx++
		}
		if fIdx == 12 {
			out = append(out, lite_models.MemberLiteRequest{
				ConversationID:    fields[0],
				UserID:            fields[1],
				Role:              int(fields[2]),
				UnreadCount:       int(fields[3]),
				FrozenMessageID:   fields[4],
				LastReadMessageID: fields[5],
				JoinedAt:          fields[6],
				Settings: lite_models.MemberSettingsLite{
					IsMuted:           int(fields[7]),
					MuteExpireAt:      fields[8],
					Pinned:            int(fields[9]),
					MediaAutoDownload: fields[10] != 0,
					RestrictedUntil:   fields[11],
				},
			})
		}
	}
	return out
}

// FuncLoadMembersLiteByIDsBatch charge directement un lot de MemberLiteRequest en slice plate
// en 1 seule ligne agrégée côté PostgreSQL (0 allocation lib/pq par ligne, 0 json.Unmarshal),
// avec repli transparent sur le scan 11 colonnes pour les mocks de tests unitaires.
func FuncLoadMembersLiteByIDsBatch(ctx context.Context, convID int64, userIDs []int64) ([]lite_models.MemberLiteRequest, error) {
	if len(userIDs) == 0 {
		return nil, nil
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

	query := `SELECT COALESCE(string_agg(
		concat_ws(',',
			conversation_id, user_id, role, unread_count,
			COALESCE(frozen_message_id, 0), COALESCE(last_read_message_id, 0), joined_at,
			COALESCE((settings->>'is_muted')::int, 0),
			COALESCE((settings->>'mute_expire_at')::bigint, 0),
			COALESCE((settings->>'pinned')::int, 0),
			CASE WHEN COALESCE((settings->>'media_auto_download')::boolean, false) THEN 1 ELSE 0 END,
			COALESCE((settings->>'restricted_until')::bigint, 0)
		), E'\n'), '')
	FROM messaging.func_load_members_by_ids_batch($1, $2) WHERE id <> 0`
	rows, err := db.QueryContext(ctx, query, convID, pq.Array(userIDs))
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de récupérer les membres en lot.",
			err,
		)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_load_members_lite_by_ids_batch").Err(closeErr).Msg("postgres_rows_close_failed")
		}
	}()

	// Fast-path PostgreSQL réel : 1 colonne texte packée (0 alloc/ligne).
	if cols, errCols := rows.Columns(); errCols == nil && len(cols) == 1 {
		var packed sql.RawBytes
		var out []lite_models.MemberLiteRequest
		if rows.Next() {
			if err := rows.Scan(&packed); err != nil {
				return nil, numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeDatabaseError,
					"Impossible de scanner les données du membre.",
					err,
				)
			}
			out = parsePackedMemberLiteLines(packed, len(userIDs))
		}
		if err := rows.Err(); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible d'itérer sur les membres.",
				err,
			)
		}
		return out, nil
	}

	// Repli 11 colonnes (mocks SQL unitaires renvoyant le schéma complet de la fonction).
	out := make([]lite_models.MemberLiteRequest, 0, len(userIDs))
	var (
		lastSettingsBuf [192]byte
		lastSettingsLen int
		lastSettings    lite_models.MemberSettingsLite
		hasLastSettings bool
	)
	for rows.Next() {
		var (
			id          int64
			m           lite_models.MemberLiteRequest
			frozenID    sql.NullInt64
			lastID      sql.NullInt64
			settingsRaw sql.RawBytes
			createdAt   int64
			updatedAt   int64
		)

		if err := rows.Scan(
			&id, &m.ConversationID, &m.UserID, &m.Role, &settingsRaw, &m.JoinedAt, &m.UnreadCount, &frozenID, &lastID, &createdAt, &updatedAt,
		); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de scanner les données du membre.",
				err,
			)
		}
		if id == 0 {
			continue
		}
		if frozenID.Valid {
			m.FrozenMessageID = frozenID.Int64
		}
		if lastID.Valid {
			m.LastReadMessageID = lastID.Int64
		}
		if len(settingsRaw) > 0 && !(len(settingsRaw) == 2 && settingsRaw[0] == '{' && settingsRaw[1] == '}') {
			if hasLastSettings && len(settingsRaw) == lastSettingsLen && bytes.Equal(settingsRaw, lastSettingsBuf[:lastSettingsLen]) {
				m.Settings = lastSettings
			} else {
				if err := json.Unmarshal(settingsRaw, &m.Settings); err != nil {
					return nil, numan_error.NewAppError(
						http.StatusInternalServerError,
						numan_error.CodeDatabaseError,
						"Impossible de désérialiser les paramètres du membre.",
						err,
					)
				}
				if len(settingsRaw) <= len(lastSettingsBuf) {
					lastSettingsLen = copy(lastSettingsBuf[:], settingsRaw)
					lastSettings = m.Settings
					hasLastSettings = true
				}
			}
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les membres.",
			err,
		)
	}
	return out, nil
}
