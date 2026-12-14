package comment_handlers_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetCommentsHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	seedCommentFixtures(t, 5001, 6001, 1001)

	t.Run("200 OK returns comments from L1 ZSET", func(t *testing.T) {
		r := setupCommentTestRouter(int64(1001))
		body, _ := json.Marshal(comment_models.GetCommentsInput{
			PostID: 5001,
			Limit:  20,
			Offset: 0,
		})
		req := httptest.NewRequest(http.MethodPost, "/comment/get", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		var comments []comment_models.GetCommentOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &comments))
		require.Len(t, comments, 1)
		assert.Contains(t, w.Body.String(), "Commentaire initial")
	})

	t.Run("400 Bad Request on missing post_id", func(t *testing.T) {
		r := setupCommentTestRouter(int64(1001))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/comment/get", bytes.NewBufferString(`{}`)))
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("401 Unauthorized when caller missing", func(t *testing.T) {
		r := setupCommentTestRouter(nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/comment/get", bytes.NewBufferString(`{"post_id":5001}`)))
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})
}
