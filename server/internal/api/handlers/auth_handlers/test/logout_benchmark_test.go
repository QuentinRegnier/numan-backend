package auth_handlers_benchmark_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/auth_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkLogoutHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	now := domain.NowMillis()
	sess := auth_models.SessionsPayload{
		ID:                     8001,
		UserID:                 ds.PrimaryUserID,
		FirebaseInstallationID: "fb-bench-logout",
		CreatedAt:              now,
		ExpiresAt:              now + int64(time.Hour/time.Millisecond),
	}

	r := gin.New()
	r.POST("/logout", func(c *gin.Context) {
		c.Set("userID", ds.PrimaryUserID)
		c.Set("firebase_installation_id", "fb-bench-logout")
		auth_handlers.LogoutHandler(c)
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		require.NoError(b, cache_service.SetSessionInCache(ctx, sess))
		b.StartTimer()
		req := httptest.NewRequest(http.MethodPost, "/logout", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
