package post_handlers_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeletePostHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	seedPostL1(t, 5201, 1001)

	t.Run("403 Forbidden when non-owner tries to delete", func(t *testing.T) {
		r := setupPostTestRouter(int64(2002))
		body, _ := json.Marshal(post_models.DeletePostInput{PostID: 5201})
		req := httptest.NewRequest(http.MethodDelete, "/posts/delete", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		assert.Equal(t, http.StatusForbidden, w.Code)
	})

	t.Run("200 OK deletes owned post", func(t *testing.T) {
		r := setupPostTestRouter(int64(1001))
		body, _ := json.Marshal(post_models.DeletePostInput{PostID: 5201})
		req := httptest.NewRequest(http.MethodDelete, "/posts/delete", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	})

	t.Run("400 Bad Request and 401 Unauthorized", func(t *testing.T) {
		r := setupPostTestRouter(int64(1001))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/posts/delete", bytes.NewBufferString(`{}`)))
		assert.Equal(t, http.StatusBadRequest, w.Code)

		w2 := httptest.NewRecorder()
		setupPostTestRouter(nil).ServeHTTP(w2, httptest.NewRequest(http.MethodDelete, "/posts/delete", bytes.NewBufferString(`{"post_id":5201}`)))
		assert.Equal(t, http.StatusUnauthorized, w2.Code)
	})
}
