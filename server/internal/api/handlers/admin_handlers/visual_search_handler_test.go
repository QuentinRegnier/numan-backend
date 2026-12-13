package admin_handlers_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

func TestVisualSearchHandlers_ValidationAndAuth(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("missing_auth_returns_401", func(t *testing.T) {
		r := gin.New()
		r.POST("/admin/media/visual-search", admin_handlers.StartVisualSearchHandler)
		req := httptest.NewRequest(http.MethodPost, "/admin/media/visual-search", bytes.NewBufferString(`{"blob_id":1}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("invalid_search_id_on_expand_and_moderate_returns_400", func(t *testing.T) {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set("userID", int64(99))
			c.Next()
		})
		r.POST("/admin/media/visual-search/:search_id/expand", admin_handlers.ExpandVisualSearchHandler)
		r.POST("/admin/media/visual-search/:search_id/moderate", admin_handlers.BulkModerateVisualMatchesHandler)

		req1 := httptest.NewRequest(http.MethodPost, "/admin/media/visual-search/not-an-id/expand", bytes.NewBufferString(`{"limit":500}`))
		req1.Header.Set("Content-Type", "application/json")
		w1 := httptest.NewRecorder()
		r.ServeHTTP(w1, req1)
		assert.Equal(t, http.StatusBadRequest, w1.Code)

		req2 := httptest.NewRequest(http.MethodPost, "/admin/media/visual-search/0/moderate", bytes.NewBufferString(`{"media_ids":[1],"action":"quarantine","reason":"ok test"}`))
		req2.Header.Set("Content-Type", "application/json")
		w2 := httptest.NewRecorder()
		r.ServeHTTP(w2, req2)
		assert.Equal(t, http.StatusBadRequest, w2.Code)
	})

	t.Run("invalid_bulk_moderation_action_rejected_400", func(t *testing.T) {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set("userID", int64(99))
			c.Next()
		})
		r.POST("/admin/media/visual-search/:search_id/moderate", admin_handlers.BulkModerateVisualMatchesHandler)

		req := httptest.NewRequest(http.MethodPost, "/admin/media/visual-search/12345/moderate", bytes.NewBufferString(`{"media_ids":[1],"action":"hard_delete","reason":"forbidden physical delete"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("preserve_requires_case_ref_returns_400", func(t *testing.T) {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set("userID", int64(99))
			c.Next()
		})
		r.POST("/admin/media/visual-search/:search_id/preserve", admin_handlers.PreserveVisualMatchesHandler)

		req := httptest.NewRequest(http.MethodPost, "/admin/media/visual-search/12345/preserve", bytes.NewBufferString(`{"media_ids":[1],"reason":"Requisition valide"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})
}
