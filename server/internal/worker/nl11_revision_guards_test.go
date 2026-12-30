package worker

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

func TestNL11_WriteBehind_StaleOverwriteRejected(t *testing.T) {
	t.Run("postgres_dedup_keeps_highest_revision_and_updated_at", func(t *testing.T) {
		events := []redis.AsyncEvent{
			{ID: 100, Timestamp: 2000, Payload: map[string]any{"revision": int64(5), "updated_at": int64(2000), "bio": "v5"}},
			// Stale older event arriving LATER in the batch MUST NOT overwrite v5!
			{ID: 100, Timestamp: 1000, Payload: map[string]any{"revision": int64(3), "updated_at": int64(1000), "bio": "v3-stale"}},
			// Newer event v6 MUST win
			{ID: 100, Timestamp: 2500, Payload: map[string]any{"revision": int64(6), "updated_at": int64(2500), "bio": "v6"}},
			// Another stale event v4 after v6 MUST be rejected
			{ID: 100, Timestamp: 2600, Payload: map[string]any{"revision": int64(4), "updated_at": int64(1500), "bio": "v4-stale"}},
		}

		dedup := deduplicateEventsKeepNewest(events)
		require.Len(t, dedup, 1)
		payload := dedup[0].Payload.(map[string]any)
		assert.Equal(t, int64(6), payload["revision"])
		assert.Equal(t, "v6", payload["bio"])
	})

	t.Run("mongo_filter_adds_monotonic_revision_and_updated_at_guards", func(t *testing.T) {
		filter := buildMonotonicMongoUpdateFilter(
			bson.M{"id": int64(42)},
			bson.M{"revision": int64(9), "updated_at": int64(1750000009000)},
		)
		andClauses, ok := filter["$and"].([]bson.M)
		require.True(t, ok, "monotonic filter must wrap base filter + guards in $and")
		assert.Len(t, andClauses, 3, "expected base id filter + revision guard + updated_at guard")
	})
}
