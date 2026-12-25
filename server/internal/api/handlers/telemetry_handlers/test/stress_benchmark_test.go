package telemetry_handlers_benchmark_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/telemetry_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const stressTelemetryEventCount = 50

func stressTelemetryBenchmarks() []test.StressBenchEntry {
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressSyncTelemetry_Redis", Route: "PATCH /sync/telemetry", Mode: test.StressModeRedis, Volume: "50 ev/224d", Fn: BenchmarkStressSyncTelemetry_Redis},
		{Name: "BenchmarkStressSyncTelemetry_Mongo", Route: "PATCH /sync/telemetry", Mode: test.StressModeMongo, Volume: "50 ev/224d", Fn: BenchmarkStressSyncTelemetry_Mongo},
		{Name: "BenchmarkStressSyncTelemetry_Postgres", Route: "PATCH /sync/telemetry", Mode: test.StressModePostgres, Volume: "50 ev/224d", Fn: BenchmarkStressSyncTelemetry_Postgres},
	}
}

func BenchmarkStressSyncTelemetry_Redis(b *testing.B) {
	runStressSyncTelemetry(b, test.StressModeRedis)
}

func BenchmarkStressSyncTelemetry_Mongo(b *testing.B) {
	runStressSyncTelemetry(b, test.StressModeMongo)
}

func BenchmarkStressSyncTelemetry_Postgres(b *testing.B) {
	runStressSyncTelemetry(b, test.StressModePostgres)
}

func runStressSyncTelemetry(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	_ = pkg.InitSnowflake(1)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	u := ds.Users[0]
	userID := u.Lite.ID
	numPosts := min(stressTelemetryEventCount, len(ds.Posts))
	postIDs := make([]int64, 0, numPosts)
	for i := 0; i < numPosts; i++ {
		postIDs = append(postIDs, ds.Posts[i].ID)
	}

	switch mode {
	case test.StressModeRedis:
		seedTelemetryUserL1(b, userID, u.Lite.TrustScore, ds.NowMs-1000)
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	events := make([]map[string]any, 0, len(postIDs))
	for i, pid := range postIDs {
		if i%4 == 0 {
			events = append(events, map[string]any{"post_id": pid, "dwell_time_ms": 180})
		} else {
			events = append(events, map[string]any{
				"post_id":       pid,
				"dwell_time_ms": 3200,
				"is_clicked":    i%2 == 0,
				"deep_scroll":   i%3 == 0,
			})
		}
	}
	body := marshalTelemetryBody(b, ds.NowMs, u.Lite.TrustScore, events)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "stress-sync-telemetry")
		c.Set("userID", userID)
		c.Next()
	})
	r.PATCH("/sync/telemetry", telemetry_handlers.SyncTelemetryHandler)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPatch, "/sync/telemetry", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK && w.Code != http.StatusAccepted {
			b.Fatalf("[%s] expected 200/202, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}
