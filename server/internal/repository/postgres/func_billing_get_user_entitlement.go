package postgres

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

// FuncGetUserEntitlementPG resolves the authoritative L3 PostgreSQL entitlement for a user.
// Returns canonical free tier when the user has no subscription rows.
func FuncGetUserEntitlementPG(ctx context.Context, userID int64) (billing_models.EntitlementView, error) {
	if userID <= 0 {
		return billing_models.EntitlementView{}, numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"Valid user_id is required.",
			nil,
		)
	}
	db := infradb.ReadDB()
	if db == nil {
		return billing_models.EntitlementView{}, billingNilDBErr("read")
	}

	var view billing_models.EntitlementView
	query := "SELECT * FROM billing.func_get_user_entitlement($1)"
	row := db.QueryRowContext(ctx, query, userID)
	if err := row.Scan(
		&view.UserID,
		&view.Tier,
		&view.Status,
		&view.ValidUntilMs,
		&view.UpdatedAtMs,
	); err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return billing_models.EntitlementView{
				UserID:       userID,
				Tier:         billing_models.TierFree,
				Status:       "none",
				ValidUntilMs: 0,
				UpdatedAtMs:  0,
			}, nil
		}
		return billing_models.EntitlementView{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to query authoritative billing entitlement.",
			err,
		)
	}
	return view, nil
}
