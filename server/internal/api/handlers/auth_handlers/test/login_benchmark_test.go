package auth_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/auth_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkLoginHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	require.NoError(b, env.CleanMongo(ctx))
	require.NoError(b, pkg.InitSnowflake(1))
	b.Setenv("JWT_SECRET", "bench-jwt-secret-key")
	b.Setenv("NUMAN_IDENTITY_HMAC_SECRET", "bench-hmac-secret-key")

	primary := ds.Users[0]
	const pass = "SecretPass123"
	_, err := env.Postgres.ExecContext(ctx, `UPDATE auth.users SET password_hash = $1 WHERE id = $2`, pass, primary.Lite.ID)
	require.NoError(b, err)

	r := gin.New()
	r.POST("/login", auth_handlers.LoginHandler)

	payload, _ := json.Marshal(auth_models.LoginInput{
		Email:                  primary.Email,
		PasswordHash:           pass,
		FirebaseInstallationID: "fb-login-bench",
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/login", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
