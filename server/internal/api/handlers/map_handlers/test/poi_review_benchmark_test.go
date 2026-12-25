package map_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/map_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/map_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func setupPOIReviewBench(b *testing.B) *gin.Engine {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	ctx := context.Background()
	require.NoError(b, env.FlushRedis(ctx))
	require.NoError(b, object_cache_service.SetPOIInObjectCache(ctx, map_models.POIPayload{
		ID: 5001, Type: 1, Title: "Tour Eiffel", Latitude: 48.858370, Longitude: 2.294481, Address: "Paris",
	}))
	require.NoError(b, redis.UsersLite.SetObject(ctx, int64(2001), lite_models.UserLiteRequest{ID: 2001, Username: "quentin"}))

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("userID", int64(2001))
		c.Next()
	})
	r.POST("/map/poi/review/set", map_handlers.SetPOIReviewHandler)
	r.POST("/map/poi/review/get", map_handlers.GetPOIReviewsHandler)
	r.DELETE("/map/poi/review/delete", map_handlers.DeletePOIReviewHandler)
	return r
}

func BenchmarkSetPOIReviewHandler(b *testing.B) {
	r := setupPOIReviewBench(b)
	payload, _ := json.Marshal(map_models.CreatePOIReviewInput{POIID: 5001, Rating: 5, Content: "Superbe lieu !"})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/map/poi/review/set", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}

func BenchmarkGetPOIReviewsHandler(b *testing.B) {
	r := setupPOIReviewBench(b)
	setPayload, _ := json.Marshal(map_models.CreatePOIReviewInput{POIID: 5001, Rating: 5, Content: "Superbe lieu !"})
	wInit := httptest.NewRecorder()
	reqInit := httptest.NewRequest(http.MethodPost, "/map/poi/review/set", bytes.NewReader(setPayload))
	reqInit.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(wInit, reqInit)
	require.Equal(b, http.StatusOK, wInit.Code)

	payload, _ := json.Marshal(map_models.GetPOIReviewsInput{POIID: 5001, Limit: 20, Offset: 0})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/map/poi/review/get", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}

func BenchmarkDeletePOIReviewHandler(b *testing.B) {
	r := setupPOIReviewBench(b)
	setPayload, _ := json.Marshal(map_models.CreatePOIReviewInput{POIID: 5001, Rating: 5, Content: "À supprimer"})
	delPayload, _ := json.Marshal(map_models.DeletePOIReviewInput{POIID: 5001})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		reqInit := httptest.NewRequest(http.MethodPost, "/map/poi/review/set", bytes.NewReader(setPayload))
		reqInit.Header.Set("Content-Type", "application/json")
		wInit := httptest.NewRecorder()
		r.ServeHTTP(wInit, reqInit)
		b.StartTimer()
		req := httptest.NewRequest(http.MethodDelete, "/map/poi/review/delete", bytes.NewReader(delPayload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
