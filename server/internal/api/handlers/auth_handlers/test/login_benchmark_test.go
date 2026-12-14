package auth_handlers_benchmark_test

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/auth_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkLoginHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedisTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	b.Setenv("JWT_SECRET", "bench-jwt-secret-key")
	b.Setenv("NUMAN_IDENTITY_HMAC_SECRET", "bench-hmac-secret-key")

	now := domain.NowTime()
	_, cleanup := test.SetupMockDB(&testing.T{}, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		q := strings.ToLower(query)
		if strings.Contains(q, "load_user") && !strings.Contains(q, "session") {
			return test.NewMockRows(
				[]string{
					"id", "username", "email", "email_verified", "phone", "phone_verified",
					"password_hash", "first_name", "last_name", "birthdate", "sex", "bio",
					"profile_picture_id", "grade", "location", "school", "work", "badges",
					"desactivated", "banned", "ban_reason", "ban_expires_at", "created_at", "updated_at",
					"two_factor_enabled", "two_factor_method", "totp_secret", "trust_score", "last_infraction_at",
				},
				[][]driver.Value{{
					int64(1001), "alice", "alice@numan.app", true, "+33612345678", true,
					"SecretPass123", "Alice", "Dupont", "2000-01-01T00:00:00Z", 1, "Bio",
					nil, 0, "Paris", nil, nil, "{}",
					false, false, nil, nil, now, now,
					false, 0, nil, 0.80, int64(0),
				}},
			), nil
		}
		return test.NewMockRows([]string{"id"}, nil), nil
	}, func(query string, args []driver.NamedValue) (driver.Result, error) {
		return driver.RowsAffected(1), nil
	})
	b.Cleanup(cleanup)

	r := gin.New()
	r.POST("/login", auth_handlers.LoginHandler)

	payload, _ := json.Marshal(auth_models.LoginInput{
		Email:                  "alice@numan.app",
		PasswordHash:           "SecretPass123",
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
