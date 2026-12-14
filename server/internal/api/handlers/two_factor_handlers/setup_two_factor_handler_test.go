package two_factor_handlers_test

import (
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSetupTwoFactorHandler(t *testing.T) {
	t.Run("200_initializes_totp_setup", func(t *testing.T) {
		t.Setenv("JWT_SECRET", "test-jwt-secret-2fa")
		_ = test.SetupTestRedis(t)
		_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return mockTwoFactorUserRows(42, "alice", "alice@example.com", "$2a$10$hash", "", 0), nil
		}, nil)
		t.Cleanup(dbCleanup)

		r := setupTwoFactorRouter(int64(42))
		w := performTwoFactorRequest(r, http.MethodPost, "/auth/2fa/setup", map[string]any{
			"method": variables.TwoFactorMethodTOTP,
		})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out two_factor_models.SetupTwoFactorOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.NotEmpty(t, out.SetupToken)
		assert.NotEmpty(t, out.TOTPSecret)
	})

	t.Run("401_missing_userID", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupTwoFactorRouter(nil)
		w := performTwoFactorRequest(r, http.MethodPost, "/auth/2fa/setup", map[string]any{"method": 2})
		require.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("400_invalid_method", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupTwoFactorRouter(int64(42))
		w := performTwoFactorRequest(r, http.MethodPost, "/auth/2fa/setup", map[string]any{"method": 99})
		require.Equal(t, http.StatusBadRequest, w.Code)
	})
}
