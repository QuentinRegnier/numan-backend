package auth_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/auth_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/cuckoo"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/gin-gonic/gin"
	cuckoolib "github.com/seiflotfy/cuckoofilter"
	"github.com/stretchr/testify/require"
)

func BenchmarkSignUpHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	require.NoError(b, pkg.InitSnowflake(1))
	require.NoError(b, cache_service.MarkBanEvasionBlacklistReady(ctx))
	b.Setenv("JWT_SECRET", "bench-jwt-secret-key")
	b.Setenv("NUMAN_IDENTITY_HMAC_SECRET", "bench-hmac-secret-key")

	// Initialise un Cuckoo Filter en RAM (sans goroutine pub/sub) pour refléter le chemin nominal O(1)
	prevCuckoo := cuckoo.GlobalCuckoo
	cuckoo.GlobalCuckoo = cuckoolib.NewFilter(100000)
	b.Cleanup(func() { cuckoo.GlobalCuckoo = prevCuckoo })

	r := gin.New()
	r.POST("/signup", auth_handlers.SignUpHandler)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		payload, _ := json.Marshal(auth_models.SignUpInput{
			Username:               fmt.Sprintf("BenchUser%d", i),
			Email:                  fmt.Sprintf("bench.user.%d@numan.app", i),
			Phone:                  fmt.Sprintf("+33611%06d", i%1000000),
			PasswordHash:           "SuperSecretPass123",
			FirstName:              "Bench",
			LastName:               "User",
			Birthdate:              "15051995",
			Gender:                 1,
			FirebaseInstallationID: fmt.Sprintf("fb-bench-%d", i),
		})
		b.StartTimer()
		req := httptest.NewRequest(http.MethodPost, "/signup", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
