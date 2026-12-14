package auth_handlers_benchmark_test

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"fmt"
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

func BenchmarkSignUpHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedisTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	b.Setenv("JWT_SECRET", "bench-jwt-secret-key")
	b.Setenv("NUMAN_IDENTITY_HMAC_SECRET", "bench-hmac-secret-key")

	_, cleanup := test.SetupMockDB(&testing.T{}, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"exists"}, [][]driver.Value{{false}}), nil
	}, func(query string, args []driver.NamedValue) (driver.Result, error) {
		return driver.RowsAffected(1), nil
	})
	b.Cleanup(cleanup)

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
