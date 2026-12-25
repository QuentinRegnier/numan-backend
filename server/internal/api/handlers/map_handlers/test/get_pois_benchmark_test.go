package map_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/map_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/map_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkGetPOIsInBBoxHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))

	ctx := context.Background()
	require.NoError(b, env.FlushRedis(ctx))
	for i := int64(0); i < 10; i++ {
		require.NoError(b, object_cache_service.SetPOIInObjectCache(ctx, map_models.POIPayload{
			ID: 501 + i, Type: 1, Title: "Tour Eiffel", Latitude: 48.85837 + float64(i)*0.001, Longitude: 2.29448, Address: "Paris", Rating: 4.9,
		}))
	}

	r := gin.New()
	r.POST("/map/poi/get", func(c *gin.Context) {
		c.Set("userID", int64(2001))
		map_handlers.GetPOIsInBBoxHandler(c)
	})
	payload, _ := json.Marshal(map_models.GetPoisInBBoxInput{SWLat: 48.80, SWLng: 2.25, NELat: 48.90, NELng: 2.35})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/map/poi/get", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
