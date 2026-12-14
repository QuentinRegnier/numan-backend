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
)

func BenchmarkUpdateProfileHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	test.SetupTestRedisTB(b)
	_, dbCleanup := test.SetupMockDB(&testing.T{}, mockBenchSettingsDBQuery(42, "alice"), nil)
	b.Cleanup(dbCleanup)
	if err := object_cache_service.SetUserSettings(context.Background(), user_settings_models.UserSettingsPayload{
		ID: 501, UserID: 42,
	}); err != nil {
		b.Fatalf("seed settings: %v", err)
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-update-profile")
		c.Set("userID", int64(42))
		c.Next()
	})
	r.PUT("/settings/profile/update", user_settings_handlers.UpdateProfileHandler)

	body := []byte(`{"username":"alice","email":"alice@example.com","first_name":"Alice","last_name":"Dupont","bio":"Bench bio","location":"Lyon"}`)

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
