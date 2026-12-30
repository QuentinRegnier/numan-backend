package postgres

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

// FuncLoadMembersByRolePaginated charge les membres d'une conversation par rôle (ex: -3 pour les requêtes)
func FuncLoadMembersByRolePaginated(ctx context.Context, convID int64, role int, limit int64, offset int64) ([]member_models.MemberPayload, error) {
	if postgres.ReadDB() == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	query := `SELECT * FROM messaging.func_load_members_by_role_paginated($1, $2, $3, $4)`
	rows, err := postgres.ReadDB().QueryContext(ctx, query, convID, role, limit, offset)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les membres par rôle.",
			err,
		)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_load_members_by_role_paginated").Err(err).Msg("postgres_rows_close_failed")
		}
	}()

	initCap := int(limit)
	if initCap < 0 {
		initCap = 0
	} else if initCap > 128 {
		initCap = 128
	}
	members := make([]member_models.MemberPayload, 0, initCap)
	for rows.Next() {
		var mem member_models.MemberPayload
		var frozenDB sql.NullInt64 // Gestion du potentiel NULL
		var lastDB sql.NullInt64

		err := rows.Scan(
			&mem.ID, &mem.ConversationID, &mem.UserID, &mem.Role,
			&mem.JoinedAt, &mem.UnreadCount, &frozenDB, &lastDB, &mem.CreatedAt, &mem.UpdatedAt,
		)
		if err == nil {
			if frozenDB.Valid {
				mem.FrozenMessageID = frozenDB.Int64
			}
			if lastDB.Valid {
				mem.LastReadMessageID = lastDB.Int64
			}
			members = append(members, mem)
		}
	}

	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les membres par rôle.",
			err,
		)
	}

	return members, nil
}

// MemberRoleSummary contient la projection minimale (user_id, updated_at) d'un membre filtré par rôle.
type MemberRoleSummary struct {
	UserID    int64
	UpdatedAt int64
}

// FuncLoadMemberRoleSummaryPaginated charge uniquement (user_id, updated_at) pour un rôle donné,
// avec exactement le même filtre, tri (joined_at DESC, id DESC) et bornage de pagination que
// messaging.func_load_members_by_role_paginated (Index-Only Scan + 5x moins de colonnes scannées).
func FuncLoadMemberRoleSummaryPaginated(ctx context.Context, convID int64, role int, limit int64, offset int64) ([]MemberRoleSummary, error) {
	db := postgres.ReadDB()
	if db == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	const query = `
		SELECT m.user_id, m.updated_at
		FROM messaging.members m
		WHERE m.conversation_id = $1 AND m.role = $2
		ORDER BY m.joined_at DESC, m.id DESC
		LIMIT LEAST(GREATEST($3::int, 1), 100) OFFSET GREATEST($4::int, 0)`

	rows, err := db.QueryContext(ctx, query, convID, role, limit, offset)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les membres par rôle.",
			err,
		)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_load_member_role_summary_paginated").Err(err).Msg("postgres_rows_close_failed")
		}
	}()

	initCap := int(limit)
	if initCap < 0 {
		initCap = 0
	} else if initCap > 128 {
		initCap = 128
	}
	members := make([]MemberRoleSummary, 0, initCap)
	for rows.Next() {
		var mem MemberRoleSummary
		if err := rows.Scan(&mem.UserID, &mem.UpdatedAt); err == nil {
			members = append(members, mem)
		}
	}

	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les membres par rôle.",
			err,
		)
	}

	return members, nil
}
