package postgres

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

// FuncGetUserSubscriptionPG returns the user's current active/latest subscription from PostgreSQL.
func FuncGetUserSubscriptionPG(ctx context.Context, userID int64) (*billing_models.SubscriptionRecord, error) {
	if userID <= 0 {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid user_id is required.", nil)
	}
	db := infradb.ReadDB()
	if db == nil {
		return nil, billingNilDBErr("read")
	}

	var (
		rec       billing_models.SubscriptionRecord
		uid       sql.NullInt64
		priceID   sql.NullString
		mandateID sql.NullInt64
	)
	query := "SELECT * FROM billing.func_get_user_active_subscription($1)"
	row := db.QueryRowContext(ctx, query, userID)
	if err := row.Scan(
		&rec.ID,
		&uid,
		&rec.Provider,
		&rec.PlanCode,
		&priceID,
		&rec.PriceSnapshotJSON,
		&rec.Tier,
		&rec.Mode,
		&rec.Status,
		&mandateID,
		&rec.Currency,
		&rec.NetAmountMinor,
		&rec.VATAmountMinor,
		&rec.GrossAmountMinor,
		&rec.VATRateBps,
		&rec.TaxCountryCode,
		&rec.OSSApplied,
		&rec.CurrentPeriodStartMs,
		&rec.CurrentPeriodEndMs,
		&rec.GraceUntilMs,
		&rec.CancelAtPeriodEnd,
		&rec.CancelledAtMs,
		&rec.NextRetryAtMs,
		&rec.RetryCount,
		&rec.AnnualRenewalNotifiedMs,
		&rec.SEPAPrenotifiedAtMs,
		&rec.Version,
		&rec.CreatedAtMs,
		&rec.UpdatedAtMs,
	); err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return nil, numan_error.NewNotFound(
				numan_error.CodeBillingSubscriptionNotFound,
				"No subscription found for user.",
				err,
			)
		}
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to load user subscription.",
			err,
		)
	}
	rec.UserID = nullableInt64Ptr(uid)
	rec.PriceID = nullableStringPtr(priceID)
	rec.MandateID = nullableInt64Ptr(mandateID)
	return &rec, nil
}
