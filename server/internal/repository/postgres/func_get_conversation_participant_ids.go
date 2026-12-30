package postgres

import (
	"context"
	"net/http"
	"strconv"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

func appendPackedInt64CSV(dst []int64, raw []byte) []int64 {
	if len(raw) == 0 {
		return dst
	}
	var cur int64
	hasDigit := false
	neg := false
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if ch == ',' {
			if hasDigit {
				if neg {
					cur = -cur
				}
				dst = append(dst, cur)
			}
			cur = 0
			hasDigit = false
			neg = false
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
	if hasDigit {
		if neg {
			cur = -cur
		}
		dst = append(dst, cur)
	}
	return dst
}

// FuncGetConversationParticipantIDs récupère la liste brute des IDs pour réhydrater le Speed Cache (L1)
// en 1 seule ligne agrégée côté PostgreSQL (zéro allocation par ligne).
func FuncGetConversationParticipantIDs(ctx context.Context, convID int64) ([]int64, error) {
	if postgres.ReadDB() == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	query := `SELECT COALESCE(string_agg(user_id::text, ','), '') FROM messaging.func_get_conversation_participant_ids($1)`
	rows, err := postgres.ReadDB().QueryContext(ctx, query, convID)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de récupérer les participants de la conversation.",
			err,
		)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_get_conversation_participant_ids").Err(err).Msg("postgres_rows_close_failed")
		}
	}()

	ids := make([]int64, 0, 64)
	for rows.Next() {
		var val any
		if err := rows.Scan(&val); err != nil {
			continue
		}
		switch v := val.(type) {
		case int64:
			ids = append(ids, v)
		case []byte:
			if len(v) == 0 {
				continue
			}
			commas := 0
			for i := 0; i < len(v); i++ {
				if v[i] == ',' {
					commas++
				}
			}
			if cap(ids)-len(ids) < commas+1 {
				grown := make([]int64, len(ids), len(ids)+commas+1)
				copy(grown, ids)
				ids = grown
			}
			ids = appendPackedInt64CSV(ids, v)
		case string:
			if len(v) == 0 {
				continue
			}
			commas := 0
			for i := 0; i < len(v); i++ {
				if v[i] == ',' {
					commas++
				}
			}
			if commas == 0 {
				if id, errParse := strconv.ParseInt(v, 10, 64); errParse == nil {
					ids = append(ids, id)
				}
			} else {
				if cap(ids)-len(ids) < commas+1 {
					grown := make([]int64, len(ids), len(ids)+commas+1)
					copy(grown, ids)
					ids = grown
				}
				ids = appendPackedInt64CSV(ids, []byte(v))
			}
		}
	}

	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les participants de la conversation.",
			err,
		)
	}

	return ids, nil
}
