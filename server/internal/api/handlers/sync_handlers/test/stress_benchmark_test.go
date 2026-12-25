package sync_handlers_benchmark_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/sync_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func stressSyncBenchmarks() []test.StressBenchEntry {
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressGetDeltas_Redis", Route: "POST /sync/deltas", Mode: test.StressModeRedis, Volume: "250 deltas", Fn: BenchmarkStressGetDeltas_Redis},
		{Name: "BenchmarkStressGetDeltas_Mongo", Route: "POST /sync/deltas", Mode: test.StressModeMongo, Volume: "250 deltas", Fn: BenchmarkStressGetDeltas_Mongo},
		{Name: "BenchmarkStressGetDeltas_Postgres", Route: "POST /sync/deltas", Mode: test.StressModePostgres, Volume: "250 deltas", Fn: BenchmarkStressGetDeltas_Postgres},

		{Name: "BenchmarkStressSyncActivity_Redis", Route: "POST /sync/activity", Mode: test.StressModeRedis, Volume: "200 notifs", Fn: BenchmarkStressSyncActivity_Redis},
		{Name: "BenchmarkStressSyncActivity_Mongo", Route: "POST /sync/activity", Mode: test.StressModeMongo, Volume: "200 notifs", Fn: BenchmarkStressSyncActivity_Mongo},
		{Name: "BenchmarkStressSyncActivity_Postgres", Route: "POST /sync/activity", Mode: test.StressModePostgres, Volume: "200 notifs", Fn: BenchmarkStressSyncActivity_Postgres},

		{Name: "BenchmarkStressSyncIdentity_Redis", Route: "POST /sync/identity", Mode: test.StressModeRedis, Volume: "500 users", Fn: BenchmarkStressSyncIdentity_Redis},
		{Name: "BenchmarkStressSyncIdentity_Mongo", Route: "POST /sync/identity", Mode: test.StressModeMongo, Volume: "500 users", Fn: BenchmarkStressSyncIdentity_Mongo},
		{Name: "BenchmarkStressSyncIdentity_Postgres", Route: "POST /sync/identity", Mode: test.StressModePostgres, Volume: "500 users", Fn: BenchmarkStressSyncIdentity_Postgres},

		{Name: "BenchmarkStressSyncInbox_Redis", Route: "POST /sync/inbox", Mode: test.StressModeRedis, Volume: "120 convs", Fn: BenchmarkStressSyncInbox_Redis},
		{Name: "BenchmarkStressSyncInbox_Mongo", Route: "POST /sync/inbox", Mode: test.StressModeMongo, Volume: "120 convs", Fn: BenchmarkStressSyncInbox_Mongo},
		{Name: "BenchmarkStressSyncInbox_Postgres", Route: "POST /sync/inbox", Mode: test.StressModePostgres, Volume: "120 convs", Fn: BenchmarkStressSyncInbox_Postgres},

		{Name: "BenchmarkStressSyncMessages_Redis", Route: "POST /sync/messages", Mode: test.StressModeRedis, Volume: "300 msgs", Fn: BenchmarkStressSyncMessages_Redis},
		{Name: "BenchmarkStressSyncMessages_Mongo", Route: "POST /sync/messages", Mode: test.StressModeMongo, Volume: "300 msgs", Fn: BenchmarkStressSyncMessages_Mongo},
		{Name: "BenchmarkStressSyncMessages_Postgres", Route: "POST /sync/messages", Mode: test.StressModePostgres, Volume: "300 msgs", Fn: BenchmarkStressSyncMessages_Postgres},
	}
}

func BenchmarkStressGetDeltas_Redis(b *testing.B)    { runStressGetDeltas(b, test.StressModeRedis) }
func BenchmarkStressGetDeltas_Mongo(b *testing.B)    { runStressGetDeltas(b, test.StressModeMongo) }
func BenchmarkStressGetDeltas_Postgres(b *testing.B) { runStressGetDeltas(b, test.StressModePostgres) }
func BenchmarkStressSyncActivity_Redis(b *testing.B) { runStressSyncActivity(b, test.StressModeRedis) }
func BenchmarkStressSyncActivity_Mongo(b *testing.B) { runStressSyncActivity(b, test.StressModeMongo) }
func BenchmarkStressSyncActivity_Postgres(b *testing.B) {
	runStressSyncActivity(b, test.StressModePostgres)
}
func BenchmarkStressSyncIdentity_Redis(b *testing.B) { runStressSyncIdentity(b, test.StressModeRedis) }
func BenchmarkStressSyncIdentity_Mongo(b *testing.B) { runStressSyncIdentity(b, test.StressModeMongo) }
func BenchmarkStressSyncIdentity_Postgres(b *testing.B) {
	runStressSyncIdentity(b, test.StressModePostgres)
}
func BenchmarkStressSyncInbox_Redis(b *testing.B)    { runStressSyncInbox(b, test.StressModeRedis) }
func BenchmarkStressSyncInbox_Mongo(b *testing.B)    { runStressSyncInbox(b, test.StressModeMongo) }
func BenchmarkStressSyncInbox_Postgres(b *testing.B) { runStressSyncInbox(b, test.StressModePostgres) }
func BenchmarkStressSyncMessages_Redis(b *testing.B) { runStressSyncMessages(b, test.StressModeRedis) }
func BenchmarkStressSyncMessages_Mongo(b *testing.B) { runStressSyncMessages(b, test.StressModeMongo) }
func BenchmarkStressSyncMessages_Postgres(b *testing.B) {
	runStressSyncMessages(b, test.StressModePostgres)
}

func runStressGetDeltas(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	switch mode {
	case test.StressModeRedis:
		for i, id := range ds.SyncDeltaIDs {
			require.NoError(b, redis.UserSyncLedger.ZAdd(ctx, ds.PrimaryUserID, float64(ds.NowMs+int64(i)), strconv.FormatInt(id, 10)))
		}
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-stress-deltas")
		c.Set("userID", ds.PrimaryUserID)
		c.Next()
	})
	r.POST("/sync/deltas", sync_handlers.GetDeltasHandler)

	body := []byte(`{"since_ms":0}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPost, "/sync/deltas", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func runStressSyncActivity(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	switch mode {
	case test.StressModeRedis:
		for _, nf := range ds.Notifications {
			require.NoError(b, object_cache_service.SetNotificationInObjectCache(ctx, nf))
			require.NoError(b, redis.NotificationsZSet.ZAdd(ctx, ds.PrimaryUserID, float64(nf.CreatedAt), strconv.FormatInt(nf.ID, 10)))
		}
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-stress-activity")
		c.Set("userID", ds.PrimaryUserID)
		c.Next()
	})
	r.POST("/sync/activity", sync_handlers.SyncActivityHandler)

	body := []byte(`{"client_updated_at":0,"read_up_to_id":0}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPost, "/sync/activity", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func runStressSyncIdentity(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	switch mode {
	case test.StressModeRedis:
		require.NoError(b, object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{
			ID:        1,
			UserID:    ds.PrimaryUserID,
			UpdatedAt: ds.NowMs,
		}))
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-stress-identity")
		c.Set("userID", ds.PrimaryUserID)
		c.Next()
	})
	r.POST("/sync/identity", sync_handlers.SyncIdentityHandler)

	body := []byte(`{"profile_updated_at":0,"settings_updated_at":0}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPost, "/sync/identity", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func runStressSyncInbox(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	switch mode {
	case test.StressModeRedis:
		for _, c := range ds.Conversations {
			mem := member_models.MemberPayload{
				ID: c.ID*10 + 1, ConversationID: c.ID, UserID: ds.PrimaryUserID, Role: variables.MemberRoleOwner,
				Settings: member_models.DefaultMemberSettings(c.Type), JoinedAt: c.CreatedAt, CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt,
			}
			require.NoError(b, object_cache_service.SetMemberInObjectCache(ctx, mem))
		}
		require.NoError(b, redis.InboxActivity.SetPrimitive(ctx, ds.PrimaryUserID, ds.NowMs))
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-stress-inbox")
		c.Set("userID", ds.PrimaryUserID)
		c.Next()
	})
	r.POST("/sync/inbox", sync_handlers.SyncInboxHandler)

	body := []byte(`{"client_updated_at":0}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPost, "/sync/inbox", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func runStressSyncMessages(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	pageSize := min(50, len(ds.MegaMessages))

	switch mode {
	case test.StressModeRedis:
		for _, m := range ds.MegaMessages {
			require.NoError(b, redis.ConvMessageLedger.ZAdd(ctx, ds.MegaConvID, float64(m.UpdatedAt), strconv.FormatInt(m.ID, 10)))
		}
		for i := 0; i < pageSize; i++ {
			mid := ds.MegaMessages[i].ID
			require.NoError(b, cache_service.IncrementReactionCount(ctx, mid, "❤️", 2))
			require.NoError(b, cache_service.SetUserReaction(ctx, mid, ds.PrimaryUserID, "❤️"))
		}
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-stress-messages")
		c.Set("userID", ds.PrimaryUserID)
		c.Next()
	})
	r.POST("/sync/messages", sync_handlers.SyncMessagesHandler)

	body := []byte(fmt.Sprintf(`{"conversation_id":%d,"since_ms":0}`, ds.MegaConvID))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPost, "/sync/messages", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}
