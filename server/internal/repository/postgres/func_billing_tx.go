package postgres

import (
	"context"
	"database/sql"
	"net/http"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

// WithBillingTx executes fn inside an ACID PostgreSQL transaction on the Primary writer pool.
// All financial transitions (webhook claims, payment state transitions, subscription mutations,
// invoice/credit-note numbering, IBAN blacklisting) MUST run inside WithBillingTx.
func WithBillingTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	if fn == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Transaction callback is required.", nil)
	}
	db := infradb.WriteDB()
	if db == nil {
		return numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeDatabaseError,
			"PostgreSQL primary database is unavailable for billing transaction.",
			numan_error.New("postgres write db is nil"),
		)
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to begin billing PostgreSQL transaction.",
			err,
		)
	}

	committed := false
	defer func() {
		if !committed {
			if rbErr := tx.Rollback(); rbErr != nil && !numan_error.Is(rbErr, sql.ErrTxDone) {
				numan_log.Warn(ctx).Err(rbErr).Dep(numan_log.DepPostgres).Msg("billing_tx_rollback_failed")
			}
		}
	}()

	if err := fn(tx); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to commit billing PostgreSQL transaction.",
			err,
		)
	}
	committed = true
	return nil
}

func billingNilTxErr() error {
	return numan_error.NewAppError(
		http.StatusInternalServerError,
		numan_error.CodeDatabaseError,
		"Active PostgreSQL transaction is required for billing write operation.",
		numan_error.New("billing sql.Tx is nil"),
	)
}

func billingNilDBErr(role string) error {
	return numan_error.NewAppError(
		http.StatusServiceUnavailable,
		numan_error.CodeDatabaseError,
		"PostgreSQL database is unavailable.",
		numan_error.Errorf("postgres %s db is nil", role),
	)
}

func nullableInt64Ptr(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	out := v.Int64
	return &out
}

func toSQLNullInt64(v *int64) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *v, Valid: true}
}

func nullableStringPtr(v sql.NullString) *string {
	if !v.Valid || v.String == "" {
		return nil
	}
	out := v.String
	return &out
}

func toSQLNullStringPtr(v *string) sql.NullString {
	if v == nil {
		return sql.NullString{}
	}
	trimmed := strings.TrimSpace(*v)
	if trimmed == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: trimmed, Valid: true}
}

func normalizeJSONBObject(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "{}"
	}
	return trimmed
}
