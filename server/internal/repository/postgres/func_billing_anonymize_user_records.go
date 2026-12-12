package postgres

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
)

// FuncAnonymizeUserBillingRecordsTx executes the GDPR 10-year statutory carve-out inside tx:
// decouples user_id and scrubs PII snapshots while preserving immutable invoices, credit notes,
// VAT proofs, and consumer consent audit records.
func FuncAnonymizeUserBillingRecordsTx(
	ctx context.Context,
	tx *sql.Tx,
	userID int64,
	nowMs int64,
) (invoicesAnonymized int64, creditNotesAnonymized int64, consentsDecoupled int64, err error) {
	if tx == nil {
		return 0, 0, 0, billingNilTxErr()
	}
	if userID <= 0 {
		return 0, 0, 0, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid user_id is required.", nil)
	}

	query := "SELECT * FROM billing.func_anonymize_user_billing_records($1, $2)"
	row := tx.QueryRowContext(ctx, query, userID, nowMs)
	if scanErr := row.Scan(&invoicesAnonymized, &creditNotesAnonymized, &consentsDecoupled); scanErr != nil {
		return 0, 0, 0, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to anonymize user billing records.",
			scanErr,
		)
	}
	return invoicesAnonymized, creditNotesAnonymized, consentsDecoupled, nil
}
