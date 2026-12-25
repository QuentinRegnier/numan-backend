package admin_map_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers/map_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/map_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkDeletePOIHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	ctx := context.Background()
	require.NoError(b, env.FlushRedis(ctx))

	r := gin.New()
	r.DELETE("/admin/map/poi/delete", func(c *gin.Context) {
		c.Set("userID", int64(4001))
		c.Set("user_grade", variables.UserGradeAdmin)
		map_handlers.DeletePOIHandler(c)
	})
	payload, _ := json.Marshal(map_models.DeletePOIInput{POIIDs: []int64{703}})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		require.NoError(b, object_cache_service.SetPOIInObjectCache(ctx, map_models.POIPayload{
			ID: 703, Type: 2, Title: "Delete POI", Latitude: 48.8540, Longitude: 2.3331, Address: "Paris",
		}))
		b.StartTimer()
		req := httptest.NewRequest(http.MethodDelete, "/admin/map/poi/delete", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
