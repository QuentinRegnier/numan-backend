package admin_handlers_test

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGeneratePHAROSPackageHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	test.SetupTestRedis(t)
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"id"}, nil), nil
	}, func(query string, args []driver.NamedValue) (driver.Result, error) {
		return driver.RowsAffected(1), nil
	})

	t.Run("missing_auth_returns_401", func(t *testing.T) {
		r := gin.New()
		r.POST("/admin/moderation/pharos-package", admin_handlers.GeneratePHAROSPackageHandler)

		req := httptest.NewRequest(http.MethodPost, "/admin/moderation/pharos-package", bytes.NewBufferString(`{}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("valid_request_returns_200", func(t *testing.T) {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set("userID", int64(9001))
			c.Next()
		})
		r.POST("/admin/moderation/pharos-package", admin_handlers.GeneratePHAROSPackageHandler)

		body, err := json.Marshal(moderation_models.PHAROSPackageInput{
			TargetType:    compliance_models.LegalHoldTargetPost,
			TargetID:      5001,
			LegalBasisRef: "PHAROS-2026-5001",
		})
		require.NoError(t, err)

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/admin/moderation/pharos-package", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code)
	})
}
