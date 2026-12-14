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

func TestGetUserPostsHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	seedPostL1(t, 5203, 1001)

	t.Run("200 OK returns user posts from L1", func(t *testing.T) {
		r := setupPostTestRouter(int64(1001))
		body, _ := json.Marshal(post_models.GetUserPostsInput{TargetUserID: 1001, Limit: 1, Offset: 0})
		req := httptest.NewRequest(http.MethodPost, "/posts/user/get", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.Contains(t, w.Body.String(), "Publication de test")
	})

	t.Run("400 Bad Request and 401 Unauthorized", func(t *testing.T) {
		r := setupPostTestRouter(int64(1001))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/posts/user/get", bytes.NewBufferString(`{}`)))
		assert.Equal(t, http.StatusBadRequest, w.Code)

		w2 := httptest.NewRecorder()
		setupPostTestRouter(nil).ServeHTTP(w2, httptest.NewRequest(http.MethodPost, "/posts/user/get", bytes.NewBufferString(`{"user_id":1001}`)))
		assert.Equal(t, http.StatusUnauthorized, w2.Code)
	})
}
