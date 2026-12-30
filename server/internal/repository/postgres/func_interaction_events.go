package postgres

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	pgInfra "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// FuncLoadInteractionEventsRange lit l'historique durable des événements d'interactions depuis PostgreSQL L3 (NL-7).
func FuncLoadInteractionEventsRange(ctx context.Context, userID, afterRev, toRev int64, limit int) ([]sync_models.InteractionEvent, error) {
	if pgInfra.ReadDB() == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = variables.InteractionDeltaDefaultPageSize
	}
	const query = `SELECT rev, op, post_id, occurred_at_ms, client_mutation_id FROM auth.func_load_interaction_events_range($1, $2, $3, $4)`
	rows, err := pgInfra.ReadDB().QueryContext(ctx, query, userID, afterRev, toRev, limit)
	if err != nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de lire le journal d'interactions PostgreSQL.", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]sync_models.InteractionEvent, 0)
	for rows.Next() {
		var ev sync_models.InteractionEvent
		ev.UserID = userID
		if errScan := rows.Scan(&ev.Rev, &ev.OpCode, &ev.PostID, &ev.OccurredAtMs, &ev.ClientMutationID); errScan != nil {
			return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Erreur décodage journal d'interactions.", errScan)
		}
		ev.Op = variables.InteractionOpName(ev.OpCode)
		out = append(out, ev)
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Erreur itération journal d'interactions.", errRows)
	}
	return out, nil
}

// FuncInsertInteractionEventPG persiste un événement d'interaction de façon idempotente dans PostgreSQL L3 (NL-7).
func FuncInsertInteractionEventPG(ctx context.Context, ev sync_models.InteractionEvent) error {
	if pgInfra.WriteDB() == nil {
		return nil
	}
	const q = `INSERT INTO auth.interaction_change_log (user_id, rev, op, post_id, occurred_at_ms, client_mutation_id)
		VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''))
		ON CONFLICT (user_id, rev) DO NOTHING`
	if _, err := pgInfra.WriteDB().ExecContext(ctx, q, ev.UserID, ev.Rev, ev.OpCode, ev.PostID, ev.OccurredAtMs, ev.ClientMutationID); err != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de persister l'événement d'interaction.", err)
	}
	if ev.ClientMutationID != "" {
		const qIdem = `INSERT INTO auth.interaction_mutation_idempotency (user_id, client_mutation_id, op, post_id, rev, created_at_ms)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (user_id, client_mutation_id) DO NOTHING`
		if _, err := pgInfra.WriteDB().ExecContext(ctx, qIdem, ev.UserID, ev.ClientMutationID, ev.OpCode, ev.PostID, ev.Rev, ev.OccurredAtMs); err != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de persister l'idempotence de mutation.", err)
		}
	}
	return nil
}

// FuncUpsertDeviceSyncCursor met à jour le curseur confirmé d'un appareil unique (jamais celui des autres).
func FuncUpsertDeviceSyncCursor(ctx context.Context, userID int64, deviceID string, lastAckedRev, nowMs int64) (int64, bool, error) {
	if pgInfra.WriteDB() == nil {
		return lastAckedRev, false, nil
	}
	const query = `SELECT last_acked_rev, invalidated FROM auth.func_upsert_device_sync_cursor($1, $2, $3, $4)`
	var acked int64
	var invalidated bool
	if err := pgInfra.WriteDB().QueryRowContext(ctx, query, userID, deviceID, lastAckedRev, nowMs).Scan(&acked, &invalidated); err != nil {
		return 0, false, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de mettre à jour le curseur de synchronisation de l'appareil.", err)
	}
	return acked, invalidated, nil
}

// FuncGetDeviceSyncCursor lit le curseur d'un appareil.
func FuncGetDeviceSyncCursor(ctx context.Context, userID int64, deviceID string) (int64, int64, bool, bool, error) {
	if pgInfra.ReadDB() == nil {
		return 0, 0, false, false, nil
	}
	const query = `SELECT last_acked_rev, last_seen_at_ms, invalidated FROM auth.func_get_device_sync_cursor($1, $2)`
	var acked, lastSeen int64
	var invalidated bool
	err := pgInfra.ReadDB().QueryRowContext(ctx, query, userID, deviceID).Scan(&acked, &lastSeen, &invalidated)
	if err != nil {
		if err == sql.ErrNoRows {
			return 0, 0, false, false, nil
		}
		return 0, 0, false, false, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de lire le curseur de synchronisation de l'appareil.", err)
	}
	return acked, lastSeen, invalidated, true, nil
}

// FuncInvalidateDeviceSyncCursor invalide le curseur d'un appareil (force un snapshot complet au prochain retour).
func FuncInvalidateDeviceSyncCursor(ctx context.Context, userID int64, deviceID string, nowMs int64) error {
	if pgInfra.WriteDB() == nil {
		return nil
	}
	const query = `SELECT auth.func_invalidate_device_sync_cursor($1, $2, $3)`
	if _, err := pgInfra.WriteDB().ExecContext(ctx, query, userID, deviceID, nowMs); err != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible d'invalider le curseur de l'appareil.", err)
	}
	return nil
}

// FuncLoadUserInteractionSnapshotData charge de façon cohérente (transaction courte REPEATABLE READ)
// la liste complète des post_id likés et des favoris d'un utilisateur pour construire un snapshot NL-7.
func FuncLoadUserInteractionSnapshotData(ctx context.Context, userID int64) (likedIDs []int64, savedItems []sync_models.InteractionSavedSnapshotItem, err error) {
	if pgInfra.ReadDB() == nil {
		return nil, nil, nil
	}
	tx, errTx := pgInfra.ReadDB().BeginTx(ctx, &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	})
	if errTx != nil {
		return nil, nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible d'ouvrir le snapshot REPEATABLE READ.", errTx)
	}
	defer func() { _ = tx.Rollback() }()

	rowsLikes, errLikes := tx.QueryContext(ctx, `SELECT target_id FROM content.likes WHERE user_id = $1 AND target_type = 0 ORDER BY target_id ASC`, userID)
	if errLikes != nil {
		return nil, nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de charger les likes pour le snapshot.", errLikes)
	}
	for rowsLikes.Next() {
		var pid int64
		if errScan := rowsLikes.Scan(&pid); errScan != nil {
			_ = rowsLikes.Close()
			return nil, nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Erreur scan likes snapshot.", errScan)
		}
		likedIDs = append(likedIDs, pid)
	}
	_ = rowsLikes.Close()

	rowsSaved, errSaved := tx.QueryContext(ctx, `SELECT post_id, created_at FROM content.saved WHERE user_id = $1 ORDER BY created_at DESC, post_id DESC`, userID)
	if errSaved != nil {
		return nil, nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de charger les favoris pour le snapshot.", errSaved)
	}
	for rowsSaved.Next() {
		var item sync_models.InteractionSavedSnapshotItem
		if errScan := rowsSaved.Scan(&item.PostID, &item.SavedAtMs); errScan != nil {
			_ = rowsSaved.Close()
			return nil, nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Erreur scan favoris snapshot.", errScan)
		}
		savedItems = append(savedItems, item)
	}
	_ = rowsSaved.Close()

	return likedIDs, savedItems, nil
}
