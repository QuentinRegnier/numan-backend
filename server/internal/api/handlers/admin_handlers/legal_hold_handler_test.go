package admin_handlers_test

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateLegalHoldHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	test.SetupTestRedis(t)
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"id"}, nil), nil
	}, func(query string, args []driver.NamedValue) (driver.Result, error) {
		return driver.RowsAffected(1), nil
	})

	t.Run("missing_auth_returns_401", func(t *testing.T) {
		r := gin.New()
		r.POST("/admin/gdpr/legal-hold", admin_handlers.CreateLegalHoldHandler)

		req := httptest.NewRequest(http.MethodPost, "/admin/gdpr/legal-hold", bytes.NewBufferString(`{}`))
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
		r.POST("/admin/gdpr/legal-hold", admin_handlers.CreateLegalHoldHandler)

		body, err := json.Marshal(moderation_models.CreateLegalHoldInput{
			TargetType: compliance_models.LegalHoldTargetPost,
			TargetID:   5001,
			Reason:     "Réquisition Parquet",
			CaseRef:    "REQ-2026-5001",
		})
		require.NoError(t, err)

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/admin/gdpr/legal-hold", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code)
	})
}

func TestReleaseLegalHoldHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	test.SetupTestRedis(t)
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "UPDATE moderation.legal_holds") {
			return test.NewMockRows([]string{"vault_media_paths"}, [][]driver.Value{{`{}`}}), nil
		}
		return test.NewMockRows([]string{"id"}, nil), nil
	}, func(query string, args []driver.NamedValue) (driver.Result, error) {
		return driver.RowsAffected(1), nil
	})

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("userID", int64(9001))
		c.Next()
	})
	r.POST("/admin/gdpr/legal-hold/release", admin_handlers.ReleaseLegalHoldHandler)

	t.Run("valid_request_returns_200", func(t *testing.T) {
		body, err := json.Marshal(moderation_models.ReleaseLegalHoldInput{
			HoldID:        999,
			LegalBasisRef: "MAINLEVEE-2026-5001",
		})
		require.NoError(t, err)

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/admin/gdpr/legal-hold/release", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("missing_legal_basis_ref_returns_400", func(t *testing.T) {
		body, err := json.Marshal(moderation_models.ReleaseLegalHoldInput{HoldID: 999})
		require.NoError(t, err)

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/admin/gdpr/legal-hold/release", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusBadRequest, w.Code)
	})
}
