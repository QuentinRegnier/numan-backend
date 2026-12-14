package report_handlers_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/report_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupReportTestRouter(callerID any) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	if callerID != nil {
		r.Use(func(c *gin.Context) {
			c.Set("userID", callerID)
			c.Next()
		})
	}
	r.POST("/report", report_handlers.CreateReportHandler)
	return r
}

func TestCreateReportHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))

	t.Run("200/201 creates report", func(t *testing.T) {
		r := setupReportTestRouter(int64(42))
		req := httptest.NewRequest(http.MethodPost, "/report", bytes.NewBufferString(`{"target_type":0,"target_ids":[101],"category":1,"reason":"spam"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.True(t, w.Code == http.StatusOK || w.Code == http.StatusCreated, "code=%d body=%s", w.Code, w.Body.String())
	})

	t.Run("400 Bad Request and 401 Unauthorized", func(t *testing.T) {
		w := httptest.NewRecorder()
		setupReportTestRouter(int64(42)).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/report", bytes.NewBufferString(`{}`)))
		assert.Equal(t, http.StatusBadRequest, w.Code)

		w2 := httptest.NewRecorder()
		setupReportTestRouter(nil).ServeHTTP(w2, httptest.NewRequest(http.MethodPost, "/report", bytes.NewBufferString(`{"target_type":0,"target_ids":[101],"category":1}`)))
		assert.Equal(t, http.StatusUnauthorized, w2.Code)
	})
}
