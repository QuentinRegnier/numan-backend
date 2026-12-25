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

func BenchmarkUpdatePOIHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, env.FlushRedis(context.Background()))
	require.NoError(b, pkg.InitSnowflake(1))
	require.NoError(b, object_cache_service.SetPOIInObjectCache(context.Background(), map_models.POIPayload{
		ID: 702, Type: 2, Title: "Old POI", Latitude: 48.8540, Longitude: 2.3331, Address: "Paris",
	}))

	r := gin.New()
	r.PUT("/admin/map/poi/update", func(c *gin.Context) {
		c.Set("userID", int64(4001))
		c.Set("user_grade", variables.UserGradeAdmin)
		map_handlers.UpdatePOIHandler(c)
	})
	title := "Updated POI"
	payload, _ := json.Marshal(map_models.UpdatePOIInput{ID: 702, Title: &title})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPut, "/admin/map/poi/update", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
