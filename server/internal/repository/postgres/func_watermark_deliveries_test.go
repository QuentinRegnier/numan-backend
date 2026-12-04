package postgres

import (
	"context"
	"database/sql/driver"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/watermark_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWatermarkDeliveriesRepositories(t *testing.T) {
	ctx := context.Background()

	t.Run("FuncAllocateWatermarkIDLease scans 6 columns", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(
				[]string{"lease_id", "datacenter_id", "start_id", "end_id", "issued_at", "expires_at"},
				[][]driver.Value{{"550e8400-e29b-41d4-a716-446655440000", "fr-par", int64(1), int64(1000), int64(1760000000000), int64(1760003600000)}},
			), nil
		}, nil)

		lease, err := FuncAllocateWatermarkIDLease(ctx, "550e8400-e29b-41d4-a716-446655440000", "fr-par", 1000, 3600000, "worker-0")
		require.NoError(t, err)
		assert.Equal(t, "fr-par", lease.DatacenterID)
		assert.Equal(t, int64(1), lease.StartID)
		assert.Equal(t, int64(1000), lease.EndID)
	})

	t.Run("FuncResolveWatermarkDelivery scans 10 columns", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(
				[]string{"watermark_id", "media_id", "media_version_or_etag", "author_id", "recipient_id", "context_type", "context_id", "status", "datacenter_id", "created_new"},
				[][]driver.Value{{int64(42), int64(100), "v1:1", int64(10), int64(20), int64(1), int64(30), int64(1), "fr-par", true}},
			), nil
		}, nil)

		out, err := FuncResolveWatermarkDelivery(ctx, watermark_models.ResolveDeliveryInput{
			CandidateWatermarkID: 42,
			MediaID:              100,
			MediaVersionOrETag:   "v1:1",
			AuthorID:             10,
			RecipientID:          20,
			ContextType:          1,
			ContextID:            30,
			IdempotencyKey:       "jti-1",
			IssuedAtMs:           1760000000000,
			DatacenterID:         "fr-par",
		})
		require.NoError(t, err)
		assert.Equal(t, int64(42), out.WatermarkID)
		assert.True(t, out.CreatedNew)
	})

	t.Run("FuncGetWatermarkDeliveryByID scans 14 columns", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(
				[]string{"watermark_id", "media_id", "media_version_or_etag", "author_id", "recipient_id", "context_type", "context_id", "idempotency_key", "issued_at", "rendered_at", "status", "datacenter_id", "render_count", "updated_at"},
				[][]driver.Value{{int64(42), int64(100), "v1:1", int64(10), int64(20), int64(1), int64(30), "jti-1", int64(1760000000000), int64(1760000001000), int64(2), "fr-par", int64(1), int64(1760000001000)}},
			), nil
		}, nil)

		rec, err := FuncGetWatermarkDeliveryByID(ctx, 42)
		require.NoError(t, err)
		assert.Equal(t, int64(42), rec.WatermarkID)
		assert.Equal(t, int64(20), rec.RecipientID)
		assert.Equal(t, "fr-par", rec.DatacenterID)
	})

	t.Run("FuncRecordWatermarkRenderEvent executes cleanly", func(t *testing.T) {
		test.SetupMockDB(t, nil, func(query string, args []driver.NamedValue) (driver.Result, error) {
			return driver.RowsAffected(1), nil
		})
		require.NoError(t, FuncRecordWatermarkRenderEvent(ctx, 42, 1760000001000, watermark_models.DeliveryStatusRendered, 15, ""))
	})
}
