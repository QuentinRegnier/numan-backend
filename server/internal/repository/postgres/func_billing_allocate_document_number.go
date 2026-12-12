package postgres

import (
	"context"
	"database/sql"
	"net/http"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
)

// FuncAllocateDocumentNumberTx atomically allocates the next gap-free sequential document number
// (FAC-YYYY-XXXXXX or AVO-YYYY-XXXXXX) inside the caller's ACID transaction.
func FuncAllocateDocumentNumberTx(ctx context.Context, tx *sql.Tx, docKind string, fiscalYear int) (string, int64, error) {
	if tx == nil {
		return "", 0, billingNilTxErr()
	}
	kind := strings.ToUpper(strings.TrimSpace(docKind))
	if kind != "FAC" && kind != "AVO" {
		return "", 0, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Document kind must be FAC or AVO.", nil)
	}
	if fiscalYear < 2020 || fiscalYear > 2100 {
		return "", 0, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid fiscal year for document allocation.", nil)
	}

	var (
		docNumber string
		seqVal    int64
	)
	query := "SELECT * FROM billing.func_allocate_document_number($1, $2)"
	row := tx.QueryRowContext(ctx, query, kind, fiscalYear)
	if err := row.Scan(&docNumber, &seqVal); err != nil {
		return "", 0, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to allocate sequential billing document number.",
			err,
		)
	}
	return docNumber, seqVal, nil
}
