package user_settings_handlers_benchmark_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/user_settings_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkUpdateProfileHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	require.NoError(b, env.CleanMongo(ctx))
	userID := ds.PrimaryUserID
	if err := object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{
		ID: 1, UserID: userID,
	}); err != nil {
		b.Fatalf("seed settings: %v", err)
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-update-profile")
		c.Set("userID", userID)
		c.Next()
	})
	r.PUT("/settings/profile/update", user_settings_handlers.UpdateProfileHandler)

	body := []byte(`{"username":"alicebench01","email":"` + ds.Users[0].Email + `","first_name":"Alice","last_name":"Dupont","bio":"Bench bio","location":"Lyon"}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPut, "/settings/profile/update", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
