package variables_handlers_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers/variables_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/variables_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupVariablesTestRouter(callerID any) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	if callerID != nil {
		r.Use(func(c *gin.Context) {
			c.Set("userID", callerID)
			c.Next()
		})
	}
	r.GET("/admin/variables/get", variables_handlers.GetVariablesHandler)
	r.PATCH("/admin/variables/update", variables_handlers.UpdateVariablesHandler)
	return r
}

func seedAdminUserL1(t *testing.T, userID int64, grade int) {
	t.Helper()
	err := cache_service.UpdateUserLiteInSpeedCache(context.Background(), lite_models.UserLiteRequest{
		ID:       userID,
		Username: "admin_tester",
		Grade:    grade,
	})
	require.NoError(t, err)
}

func TestGetVariablesHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	seedAdminUserL1(t, 4001, variables.UserGradeAdmin)
	seedAdminUserL1(t, 4002, variables.UserGradeUser)

	t.Run("200 OK returns dynamic variables snapshot for admin", func(t *testing.T) {
		r := setupVariablesTestRouter(int64(4001))
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/admin/variables/get", nil)
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		var out variables_models.GetVariablesOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.NotEmpty(t, out.Variables)
		assert.NotEmpty(t, out.Details)
	})

	t.Run("401 Unauthorized when userID missing from context", func(t *testing.T) {
		r := setupVariablesTestRouter(nil)
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/admin/variables/get", nil)
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusUnauthorized, w.Code)
		var errResp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
		assert.NotEmpty(t, errResp.Code)
		assert.NotContains(t, w.Body.String(), "goroutine")
	})

	t.Run("400 Bad Request when userID is malformed string", func(t *testing.T) {
		r := setupVariablesTestRouter("not-a-number")
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/admin/variables/get", nil)
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("403 Forbidden when caller is not admin", func(t *testing.T) {
		r := setupVariablesTestRouter(int64(4002))
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/admin/variables/get", nil)
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusForbidden, w.Code)
		var errResp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
		assert.Equal(t, numan_error.CodeForbidden, errResp.Code)
	})
}
