package postgres

import (
	"context"
	"database/sql"
	"net/http"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
)

// FuncClaimWebhookEventTx atomically claims a canonical (provider, event_id) webhook inside a transaction.
// Returns true if claimed (first time seen), false if duplicate.
func FuncClaimWebhookEventTx(
	ctx context.Context,
	tx *sql.Tx,
	provider string,
	eventID string,
	externalRefID string,
	eventType string,
	payloadSHA256 string,
	occurredAtMs int64,
) (bool, error) {
	if tx == nil {
		return false, billingNilTxErr()
	}
	if strings.TrimSpace(provider) == "" || strings.TrimSpace(eventID) == "" || strings.TrimSpace(eventType) == "" {
		return false, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Provider, event_id, and event_type are required.", nil)
	}

	var claimed bool
	query := "SELECT * FROM billing.func_claim_webhook_event($1, $2, $3, $4, $5, $6)"
	row := tx.QueryRowContext(ctx, query, provider, eventID, externalRefID, eventType, payloadSHA256, occurredAtMs)
	if err := row.Scan(&claimed); err != nil {
		return false, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to claim billing webhook event.",
			err,
		)
	}
	return claimed, nil
}

// FuncMarkWebhookProcessedTx updates the terminal processing status of a claimed webhook event inside tx.
func FuncMarkWebhookProcessedTx(
	ctx context.Context,
	tx *sql.Tx,
	provider string,
	eventID string,
	status string,
	processedAtMs int64,
) error {
	if tx == nil {
		return billingNilTxErr()
	}
	const query = `
		UPDATE billing.webhook_events
		SET status = $3,
		    processed_at_ms = $4
		WHERE provider = lower(trim($1))
		  AND event_id = trim($2)`
	if _, err := tx.ExecContext(ctx, query, provider, eventID, status, processedAtMs); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to update billing webhook event status.",
			err,
		)
	}
	return nil
}
