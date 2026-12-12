package postgres

import (
	"context"
	"database/sql"
	"net/http"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

// FuncIsIBANBlacklistedPG checks whether a salted IBAN hash is currently blacklisted in PostgreSQL.
func FuncIsIBANBlacklistedPG(ctx context.Context, ibanHash string) (bool, error) {
	trimmed := strings.TrimSpace(ibanHash)
	if trimmed == "" {
		return false, nil
	}
	db := infradb.ReadDB()
	if db == nil {
		return false, billingNilDBErr("read")
	}

	var blacklisted bool
	query := "SELECT * FROM billing.func_is_iban_blacklisted($1)"
	row := db.QueryRowContext(ctx, query, trimmed)
	if err := row.Scan(&blacklisted); err != nil {
		return false, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to check IBAN blacklist status.",
			err,
		)
	}
	return blacklisted, nil
}

// FuncBlacklistIBANTx records a salted IBAN hash on the chargeback/fraud blacklist inside an ACID tx.
func FuncBlacklistIBANTx(
	ctx context.Context,
	tx *sql.Tx,
	ibanHash string,
	reason string,
	sourcePaymentID *int64,
	sourceUserID *int64,
	retentionUntilMs int64,
) error {
	if tx == nil {
		return billingNilTxErr()
	}
	trimmed := strings.TrimSpace(ibanHash)
	if trimmed == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "IBAN hash is required for blacklisting.", nil)
	}
	const query = `
		INSERT INTO billing.iban_blacklist (
			iban_hash, reason, source_payment_id, source_user_id, created_at_ms, retention_until_ms
		) VALUES ($1, $2, $3, $4, util.now_ms(), $5)
		ON CONFLICT (iban_hash) DO UPDATE
		SET reason = EXCLUDED.reason,
		    retention_until_ms = GREATEST(billing.iban_blacklist.retention_until_ms, EXCLUDED.retention_until_ms)`
	if _, err := tx.ExecContext(ctx, query, trimmed, strings.TrimSpace(reason), toSQLNullInt64(sourcePaymentID), toSQLNullInt64(sourceUserID), retentionUntilMs); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to persist IBAN blacklist entry.",
			err,
		)
	}
	return nil
}
