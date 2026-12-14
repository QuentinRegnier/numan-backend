package post_handlers_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpdatePostHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	seedPostL1(t, 5204, 1001)

	t.Run("200 OK owner updates post", func(t *testing.T) {
		r := setupPostTestRouter(int64(1001))
		body, _ := json.Marshal(post_models.UpdatePostInput{
			PostID:     5204,
			Content:    "Contenu mis à jour !",
			Visibility: variables.PostVisibilityAll,
		})
		req := httptest.NewRequest(http.MethodPut, "/posts/update", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	})

	t.Run("403 Forbidden when non-owner tries to update", func(t *testing.T) {
		r := setupPostTestRouter(int64(2002))
		body, _ := json.Marshal(post_models.UpdatePostInput{
			PostID:     5204,
			Content:    "Hack",
			Visibility: variables.PostVisibilityAll,
		})
		req := httptest.NewRequest(http.MethodPut, "/posts/update", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		assert.Equal(t, http.StatusForbidden, w.Code)
	})

	t.Run("400 Bad Request and 401 Unauthorized", func(t *testing.T) {
		r := setupPostTestRouter(int64(1001))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/posts/update", bytes.NewBufferString(`{}`)))
		assert.Equal(t, http.StatusBadRequest, w.Code)

		w2 := httptest.NewRecorder()
		setupPostTestRouter(nil).ServeHTTP(w2, httptest.NewRequest(http.MethodPut, "/posts/update", bytes.NewBufferString(`{"post_id":5204}`)))
		assert.Equal(t, http.StatusUnauthorized, w2.Code)
	})
}
