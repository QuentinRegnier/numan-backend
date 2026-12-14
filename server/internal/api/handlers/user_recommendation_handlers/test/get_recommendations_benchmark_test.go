package user_recommendation_handlers_benchmark_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/user_recommendation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/user_recommendation_service"
	"github.com/gin-gonic/gin"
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
	if err := redis.Users.SetObject(ctx, id, u); err != nil {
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
	test.SetupTestRedisTB(b)
	b.Cleanup(test.ResetCollections())
	mongo.UserRecoSkips = nil

	ctx := context.Background()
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
	test.SetupTestRedisTB(b)
	b.Cleanup(test.ResetCollections())
	mongo.UserRecoSkips = nil

	ctx := context.Background()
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
