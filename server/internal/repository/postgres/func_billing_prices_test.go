package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBillingPricesPostgresRepository(t *testing.T) {
	ctx := context.Background()
	priceID := uuid.NewString()
	priceCols := []string{
		"id", "name", "description", "price_type", "active",
		"billing_interval", "billing_interval_count",
		"amount_eur_minor", "amount_gbp_minor", "amount_chf_minor",
		"auto_convert", "rounding_policy", "version",
		"deactivated_at_ms", "deactivation_reason",
		"created_by_user_id", "updated_by_user_id",
		"created_at_ms", "updated_at_ms",
	}

	t.Run("Insert_Get_Update_Deactivate_List_Audit", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(priceCols, [][]driver.Value{{
				priceID, "Monthly Pro", "Desc", "subscription", true,
				"month", int64(1),
				int64(999), int64(899), nil,
				false, "half_up", int64(1),
				int64(0), "",
				int64(9001), int64(9001),
				int64(1765000000000), int64(1765000000000),
			}}), nil
		}, func(query string, args []driver.NamedValue) (driver.Result, error) {
			return driver.RowsAffected(1), nil
		})

		err := WithBillingTx(ctx, func(tx *sql.Tx) error {
			gbp := int64(899)
			ins, err := FuncInsertPriceTx(ctx, tx, billing_models.PriceRecord{
				ID:                   priceID,
				Name:                 "Monthly Pro",
				Description:          "Desc",
				PriceType:            billing_models.PriceTypeSubscription,
				Active:               true,
				BillingInterval:      billing_models.BillingIntervalMonth,
				BillingIntervalCount: 1,
				AmountEURMinor:       999,
				AmountGBPMinor:       &gbp,
				AutoConvert:          false,
				RoundingPolicy:       billing_models.RoundingPolicyHalfUp,
				CreatedByUserID:      9001,
				UpdatedByUserID:      9001,
			})
			require.NoError(t, err)
			assert.Equal(t, priceID, ins.ID)
			require.NotNil(t, ins.AmountGBPMinor)
			assert.Equal(t, int64(899), *ins.AmountGBPMinor)
			assert.Nil(t, ins.AmountCHFMinor)

			errAud := FuncInsertPriceAuditTx(ctx, tx, billing_models.PriceAuditEvent{
				PriceID:     priceID,
				ActorUserID: 9001,
				Action:      billing_models.PriceAuditActionCreate,
				NewState:    "{}",
				CreatedAtMs: 1765000000000,
			})
			require.NoError(t, errAud)
			return nil
		})
		require.NoError(t, err)

		got, err := FuncGetPriceByIDPG(ctx, priceID)
		require.NoError(t, err)
		assert.Equal(t, "month", got.BillingInterval)
		assert.Equal(t, 1, got.BillingIntervalCount)

		active := true
		list, err := FuncListPricesPG(ctx, &active, billing_models.PriceTypeSubscription, 20, 0)
		require.NoError(t, err)
		require.Len(t, list, 1)
		assert.Equal(t, priceID, list[0].ID)
	})

	t.Run("UpdatePriceTx_VersionMismatchReturns409Conflict", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(priceCols, nil), nil
		}, nil)

		err := WithBillingTx(ctx, func(tx *sql.Tx) error {
			_, errUpd := FuncUpdatePriceTx(ctx, tx, billing_models.PriceRecord{
				ID:             priceID,
				Name:           "Conflict",
				PriceType:      billing_models.PriceTypeOneTime,
				AmountEURMinor: 500,
			}, 1)
			return errUpd
		})
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusConflict, appErr.HTTPStatus)
	})

	t.Run("PriceCacheOutbox_Insert_List_MarkProcessed_RecordFailure", func(t *testing.T) {
		outboxCols := []string{"id", "price_id", "price_version", "action", "created_at_ms", "processed_at_ms", "attempts", "last_error"}
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(outboxCols, [][]driver.Value{{
				int64(42), priceID, int64(2), billing_models.PriceAuditActionUpdate, int64(1765000000000), int64(0), int64(0), "",
			}}), nil
		}, func(query string, args []driver.NamedValue) (driver.Result, error) {
			return driver.RowsAffected(1), nil
		})

		err := WithBillingTx(ctx, func(tx *sql.Tx) error {
			ob, errIns := FuncInsertPriceCacheOutboxTx(ctx, tx, billing_models.PriceCacheOutboxEvent{
				PriceID:      priceID,
				PriceVersion: 2,
				Action:       billing_models.PriceAuditActionUpdate,
				CreatedAtMs:  1765000000000,
			})
			require.NoError(t, errIns)
			assert.Equal(t, int64(42), ob.ID)
			assert.Equal(t, int64(0), ob.ProcessedAtMs)
			return nil
		})
		require.NoError(t, err)

		pending, err := FuncListPendingPriceCacheOutboxPG(ctx, 50)
		require.NoError(t, err)
		require.Len(t, pending, 1)
		assert.Equal(t, int64(42), pending[0].ID)

		require.NoError(t, FuncRecordPriceCacheOutboxFailurePG(ctx, 42, "redis timeout"))
		require.NoError(t, FuncMarkPriceCacheOutboxProcessedPG(ctx, 42, 1765000005000))
	})
}
