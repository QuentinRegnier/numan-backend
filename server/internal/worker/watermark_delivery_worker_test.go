package worker

import (
	"context"
	"database/sql/driver"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/watermark_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWatermarkDeliveryWorker_BatchPersistenceAndDLQ(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	var execCount int
	test.SetupMockDB(t, nil, func(query string, args []driver.NamedValue) (driver.Result, error) {
		execCount++
		return driver.RowsAffected(1), nil
	})

	// 1. Valid EntityWatermarkDelivery render-event update executes cleanly
	validEvt := redis.AsyncEvent{
		ID:      42,
		Type:    redis.EntityWatermarkDelivery,
		Action:  redis.ActionUpdate,
		Targets: redis.TargetPostgres,
		Payload: watermark_models.WatermarkDeliveryRenderEventPayload{
			SchemaVersion: watermark_models.SchemaVersionV1,
			WatermarkID:   42,
			MediaID:       100,
			RecipientID:   200,
			DatacenterID:  "fr-par",
			RenderedAtMs:  1760000001000,
			DurationMs:    14,
			Status:        watermark_models.DeliveryStatusRendered,
		},
	}
	flushPostgres(ctx, []redis.AsyncEvent{validEvt})
	assert.GreaterOrEqual(t, execCount, 1)

	// 2. Poison event (unknown schema version) is isolated into postgres DLQ via slow-path dichotomy
	poisonEvt := redis.AsyncEvent{
		ID:      99,
		Type:    redis.EntityWatermarkDelivery,
		Action:  redis.ActionUpdate,
		Targets: redis.TargetPostgres,
		Payload: watermark_models.WatermarkDeliveryRenderEventPayload{
			SchemaVersion: 99,
			WatermarkID:   99,
			Status:        watermark_models.DeliveryStatusRendered,
		},
	}
	flushPostgres(ctx, []redis.AsyncEvent{poisonEvt})
	dlqLen, err := redis.DLQ.LLen(ctx, postgresDLQQueue)
	require.NoError(t, err)
	assert.Equal(t, int64(1), dlqLen)
}
