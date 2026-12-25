package health_service_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/health_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckReadiness(t *testing.T) {
	t.Cleanup(func() {
		health_service.SetNodeIdentity("", "", 0)
		health_service.SetShuttingDown(false)
	})

	okFn := func(context.Context) error { return nil }
	errFn := func(context.Context) error { return numan_error.New("boom") }

	t.Run("returns ready when all critical dependencies succeed and object pool degrades gracefully", func(t *testing.T) {
		health_service.SetNodeIdentity("dc-eu-1", "api_node", 1)
		out, ready := health_service.CheckReadiness(context.Background(), health_service.ReadinessChecker{
			CheckRedis:        okFn,
			CheckRedisObjects: errFn,
			CheckRedisPubSub:  errFn, // non-critical for api_node
			CheckPostgres:     okFn,
			CheckPostgresRead: errFn,
			CheckMongo:        okFn,
		})
		assert.True(t, ready)
		assert.Equal(t, "ready", out.Status)
		assert.Equal(t, "degraded", out.Checks["redis_objects"])
		assert.Equal(t, "degraded", out.Checks["redis_pubsub"])
		assert.Equal(t, "degraded", out.Checks["postgres_read"])
	})

	t.Run("fails when redis core or pubsub on ws_node fails", func(t *testing.T) {
		health_service.SetNodeIdentity("dc-eu-1", "ws_node", 2)
		out, ready := health_service.CheckReadiness(context.Background(), health_service.ReadinessChecker{
			CheckRedis:       okFn,
			CheckRedisPubSub: errFn,
			CheckPostgres:    okFn,
			CheckMongo:       okFn,
		})
		assert.False(t, ready)
		assert.Equal(t, "not_ready", out.Status)
		assert.Equal(t, "error", out.Checks["redis_pubsub"])
	})

	t.Run("returns shutting_down during graceful drain", func(t *testing.T) {
		health_service.SetShuttingDown(true)
		out, ready := health_service.CheckReadiness(context.Background(), health_service.ReadinessChecker{CheckRedis: okFn})
		assert.False(t, ready)
		assert.Equal(t, "shutting_down", out.Status)
	})

	t.Run("AppendReadinessJSON matches json.Marshal byte-for-byte", func(t *testing.T) {
		cases := []struct {
			name     string
			dc       string
			role     string
			nodeID   int64
			shutdown bool
			checker  health_service.ReadinessChecker
		}{
			{
				name:   "all optional pools ready",
				dc:     "dc-eu-1",
				role:   "api_node",
				nodeID: 42,
				checker: health_service.ReadinessChecker{
					CheckRedis:        okFn,
					CheckRedisObjects: okFn,
					CheckRedisPubSub:  okFn,
					CheckPostgres:     okFn,
					CheckPostgresRead: okFn,
					CheckMongo:        okFn,
				},
			},
			{
				name:   "degraded and html-escaped identity",
				dc:     "dc<eu>&1",
				role:   "ws_node",
				nodeID: 0,
				checker: health_service.ReadinessChecker{
					CheckRedis:        okFn,
					CheckRedisObjects: errFn,
					CheckRedisPubSub:  errFn,
					CheckPostgres:     okFn,
					CheckMongo:        okFn,
				},
			},
			{
				name:     "shutting down",
				dc:       "dc-us-1",
				role:     "monolith",
				nodeID:   7,
				shutdown: true,
				checker:  health_service.ReadinessChecker{CheckRedis: okFn},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				health_service.SetNodeIdentity(tc.dc, tc.role, tc.nodeID)
				health_service.SetShuttingDown(tc.shutdown)

				out, expectedReady := health_service.CheckReadiness(context.Background(), tc.checker)
				expectedJSON, err := json.Marshal(out)
				require.NoError(t, err)

				actualJSON, actualReady := health_service.AppendReadinessJSON(nil, context.Background(), tc.checker)
				assert.Equal(t, expectedReady, actualReady)
				assert.Equal(t, string(expectedJSON), string(actualJSON))
			})
		}
	})
}
