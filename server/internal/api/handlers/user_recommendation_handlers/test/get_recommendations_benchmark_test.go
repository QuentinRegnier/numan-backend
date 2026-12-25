package user_recommendation_handlers_benchmark_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/user_recommendation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/user_recommendation_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func seedRecoBenchUser(b *testing.B, ctx context.Context, id int64, username string) {
	b.Helper()
	u := auth_models.UserPayload{
		ID:        id,
		Username:  username,
		FirstName: username,
		LastName:  "Bench",
		Location:  "Paris",
	}
	if err := redis.UsersAuth.SetObjectInt64(ctx, id, u); err != nil {
		b.Fatalf("seed user: %v", err)
	}
	s := user_settings_models.UserSettingsPayload{
		ID:     id,
		UserID: id,
		Privacy: user_settings_models.PrivacySettings{
			ShowLocation: true,
		},
		DisplayAndContent: user_settings_models.DisplayAndContentSettings{
			Language: 0,
		},
	}
	if err := object_cache_service.SetUserSettings(ctx, s); err != nil {
		b.Fatalf("seed settings: %v", err)
	}
	if err := cache_service.AddUserToSpeedCache(ctx, u, s); err != nil {
		b.Fatalf("seed speed cache: %v", err)
	}
}

func BenchmarkGetUserRecommendationsHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	require.NoError(b, env.ResetAll(ctx))

	const callerID = int64(900)
	seedRecoBenchUser(b, ctx, callerID, "caller_900")
	seedRecoBenchUser(b, ctx, 901, "reco_901")
	seedRecoBenchUser(b, ctx, 902, "reco_902")
	if err := user_recommendation_service.GenerateUserRecommendations(ctx, callerID); err != nil {
		b.Fatalf("generate recommendations: %v", err)
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-user-reco-get")
		c.Set("userID", callerID)
		c.Next()
	})
	r.POST("/users/recommendations", user_recommendation_handlers.GetUserRecommendationsHandler)

	body := []byte(`{"sort":"global","limit":20}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/users/recommendations", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}

func BenchmarkForceUserRecommendationsHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	require.NoError(b, env.ResetAll(ctx))

	const callerID = int64(910)
	seedRecoBenchUser(b, ctx, callerID, "caller_910")
	seedRecoBenchUser(b, ctx, 911, "reco_911")
	seedRecoBenchUser(b, ctx, 912, "reco_912")
	if err := user_recommendation_service.GenerateUserRecommendations(ctx, callerID); err != nil {
		b.Fatalf("generate recommendations: %v", err)
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-user-reco-force")
		c.Set("userID", callerID)
		c.Next()
	})
	r.POST("/users/recommendations/force", user_recommendation_handlers.ForceUserRecommendationsHandler)

	body := []byte(`{"sort":"geo","limit":10}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/users/recommendations/force", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}

func seedRecoBenchRichUser(b *testing.B, ctx context.Context, id int64, mediaID int64, username string) {
	b.Helper()
	u := auth_models.UserPayload{
		ID:               id,
		Username:         username,
		FirstName:        username,
		LastName:         "Bench",
		Location:         "Paris",
		ProfilePictureID: mediaID,
	}
	if err := redis.UsersAuth.SetObjectInt64(ctx, id, u); err != nil {
		b.Fatalf("seed rich user: %v", err)
	}
	s := user_settings_models.UserSettingsPayload{
		ID:     id,
		UserID: id,
		Privacy: user_settings_models.PrivacySettings{
			ShowLocation:     true,
			ShowOnlineStatus: true,
		},
		DisplayAndContent: user_settings_models.DisplayAndContentSettings{
			Language: 0,
		},
	}
	if err := object_cache_service.SetUserSettings(ctx, s); err != nil {
		b.Fatalf("seed rich settings: %v", err)
	}
	if err := cache_service.AddUserToSpeedCache(ctx, u, s); err != nil {
		b.Fatalf("seed rich speed cache: %v", err)
	}
	if mediaID > 0 {
		m := media_models.MediaPayload{
			ID:          mediaID,
			OwnerID:     id,
			StoragePath: "avatars/bench.avif",
			Visibility:  variables.MediaVisibilityPublic,
		}
		if err := object_cache_service.SetMediaInObjectCache(ctx, m); err != nil {
			b.Fatalf("seed avatar media: %v", err)
		}
	}
	if err := cache_service.MarkUserOnline(ctx, id); err != nil {
		b.Fatalf("seed presence: %v", err)
	}
}

func BenchmarkGetUserRecommendationsHandlerWithAvatarsAndPresence(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	require.NoError(b, env.ResetAll(ctx))

	const callerID = int64(920)
	seedRecoBenchRichUser(b, ctx, callerID, 9200, "caller_920")
	seedRecoBenchRichUser(b, ctx, 921, 9210, "reco_921")
	seedRecoBenchRichUser(b, ctx, 922, 9220, "reco_922")
	if err := user_recommendation_service.GenerateUserRecommendations(ctx, callerID); err != nil {
		b.Fatalf("generate recommendations: %v", err)
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-user-reco-get-rich")
		c.Set("userID", callerID)
		c.Next()
	})
	r.POST("/users/recommendations", user_recommendation_handlers.GetUserRecommendationsHandler)

	body := []byte(`{"sort":"global","limit":20}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/users/recommendations", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}

func BenchmarkGetUserRecommendationsHandlerCacheMiss(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, env.ResetAll(context.Background()))

	origWait := variables.UserRecoSyncWaitTimeout
	variables.UserRecoSyncWaitTimeout = 0
	b.Cleanup(func() {
		variables.UserRecoSyncWaitTimeout = origWait
	})

	const callerID = int64(930)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-user-reco-cache-miss")
		c.Set("userID", callerID)
		c.Next()
	})
	r.POST("/users/recommendations", user_recommendation_handlers.GetUserRecommendationsHandler)

	body := []byte(`{"sort":"global","limit":20}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/users/recommendations", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
