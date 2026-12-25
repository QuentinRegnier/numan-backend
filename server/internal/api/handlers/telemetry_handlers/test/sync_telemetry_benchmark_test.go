package telemetry_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/telemetry_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
)

func buildTelemetryRouter(userID int64) *gin.Engine {
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-sync-telemetry")
		c.Set("userID", userID)
		c.Next()
	})
	r.PATCH("/sync/telemetry", telemetry_handlers.SyncTelemetryHandler)
	return r
}

func seedTelemetryUserL1(b *testing.B, userID int64, trustScore float64, ts int64) {
	b.Helper()
	ctx := context.Background()

	vec := make([]float32, variables.VectorDimTotal)
	vec[0] = 0.5
	vec[1] = 0.25

	userLite := lite_models.UserLiteRequest{
		ID:         userID,
		Username:   "bench_user",
		TrustScore: trustScore,
	}
	if err := repoRedis.UsersLite.SetObjectInt64(ctx, userID, userLite); err != nil {
		b.Fatalf("seed UsersLite failed: %v", err)
	}

	profile := lite_models.TelemetryProfileLite{
		Vector:          vec,
		TopTags:         []string{"go", "backend", "perf"},
		ConfidenceScore: trustScore,
		TimestampMs:     ts,
		LangWeights:     user_settings_models.DefaultLangWeights(variables.LangFR),
	}
	if err := cache_service.SetTelemetryProfile(ctx, userID, profile); err != nil {
		b.Fatalf("seed TelemetryProfile failed: %v", err)
	}

	settings := user_settings_models.UserSettingsPayload{
		ID:     userID + 10000,
		UserID: userID,
		DisplayAndContent: user_settings_models.DisplayAndContentSettings{
			Language: variables.LangFR,
		},
		TelemetryVector:      vec,
		TelemetryTags:        []string{"go", "backend", "perf"},
		TelemetryTimestamp:   ts,
		TelemetryLangWeights: user_settings_models.DefaultLangWeights(variables.LangFR),
		CreatedAt:            ts - 86400000,
		UpdatedAt:            ts,
	}
	if err := object_cache_service.SetUserSettings(ctx, settings); err != nil {
		b.Fatalf("seed UserSettings failed: %v", err)
	}
}

func seedTelemetryPostsL1(b *testing.B, count int) []int64 {
	b.Helper()
	ctx := context.Background()
	now := domain.NowMillis()
	ids := make([]int64, 0, count)
	langs := []int{variables.LangFR, variables.LangEN, variables.LangES, variables.LangDE}
	for i := 0; i < count; i++ {
		id := int64(50000 + i)
		vec := make([]float32, variables.VectorDimTotal)
		vec[i%variables.VectorDimTotal] = 0.8
		p := post_models.PostPayload{
			ID:        id,
			UserID:    int64(100 + (i % 10)),
			Content:   "Benchmark post content",
			Lang:      langs[i%len(langs)],
			Vector:    vec,
			ViewCount: 10 + i,
			CreatedAt: now - int64(i)*60000,
			UpdatedAt: now,
		}
		if err := object_cache_service.SetPostInObjectCache(ctx, p); err != nil {
			b.Fatalf("seed Post %d failed: %v", id, err)
		}
		ids = append(ids, id)
	}
	return ids
}

func marshalTelemetryBody(b *testing.B, ts int64, trustScore float64, events []map[string]any) []byte {
	b.Helper()
	vec := make([]float64, variables.VectorDimTotal)
	vec[0] = 0.5
	vec[1] = 0.3
	payload := map[string]any{
		"schema_version": 1,
		"vector": map[string]any{
			"dims":   variables.VectorDimTotal,
			"values": vec,
		},
		"meta": map[string]any{
			"confidence_score":  trustScore,
			"client_updated_at": ts,
		},
		"top_tags": []string{"go", "backend", "perf"},
	}
	if len(events) > 0 {
		payload["telemetry"] = events
	}
	body, err := json.Marshal(payload)
	if err != nil {
		b.Fatalf("marshal payload failed: %v", err)
	}
	return body
}

// BenchmarkSyncTelemetryHandler mesure le chemin nominal (L1 cache hit : UserLite, TelemetryProfile, UserSettings).
func BenchmarkSyncTelemetryHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = pkg.InitSnowflake(1)
	test.SetupTestRedisTB(b)

	now := domain.NowMillis()
	seedTelemetryUserL1(b, 42, 0.75, now-1000)
	body := marshalTelemetryBody(b, now, 0.75, nil)
	r := buildTelemetryRouter(42)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPatch, "/sync/telemetry", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK && w.Code != http.StatusAccepted {
			b.Fatalf("expected 200/202, got %d: %s", w.Code, w.Body.String())
		}
	}
}

// BenchmarkSyncTelemetryHandler_ColdMiss mesure le scénario initial (utilisateur absent du cache L1).
func BenchmarkSyncTelemetryHandler_ColdMiss(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = pkg.InitSnowflake(1)
	test.SetupTestRedisTB(b)

	body := marshalTelemetryBody(b, domain.NowMillis(), 0.75, nil)
	r := buildTelemetryRouter(42)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPatch, "/sync/telemetry", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK && w.Code != http.StatusAccepted {
			b.Fatalf("expected 200/202, got %d: %s", w.Code, w.Body.String())
		}
	}
}

// BenchmarkSyncTelemetryHandler_BatchEvents mesure un batch réaliste de 50 événements (mix lectures cognitives & ghost scrolls).
func BenchmarkSyncTelemetryHandler_BatchEvents(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = pkg.InitSnowflake(1)
	test.SetupTestRedisTB(b)

	now := domain.NowMillis()
	seedTelemetryUserL1(b, 42, 0.75, now-1000)
	postIDs := seedTelemetryPostsL1(b, 50)

	events := make([]map[string]any, 0, len(postIDs))
	for i, pid := range postIDs {
		if i%3 == 0 {
			// Ghost scroll (< 500ms, sans interaction)
			events = append(events, map[string]any{
				"post_id":       pid,
				"dwell_time_ms": 200,
			})
		} else {
			// Lecture cognitive
			events = append(events, map[string]any{
				"post_id":       pid,
				"dwell_time_ms": 2500,
				"is_clicked":    i%2 == 0,
				"deep_scroll":   i%5 == 0,
			})
		}
	}

	body := marshalTelemetryBody(b, now, 0.75, events)
	r := buildTelemetryRouter(42)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPatch, "/sync/telemetry", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK && w.Code != http.StatusAccepted {
			b.Fatalf("expected 200/202, got %d: %s", w.Code, w.Body.String())
		}
	}
}
