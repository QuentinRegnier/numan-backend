package comment_handlers_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpdateCommentHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	seedCommentFixtures(t, 5001, 6001, 1001)

	t.Run("200 OK updates owned comment", func(t *testing.T) {
		r := setupCommentTestRouter(int64(1001))
		body, _ := json.Marshal(comment_models.UpdateCommentInput{
			CommentID: 6001,
			Content:   "Commentaire modifié !",
		})
		req := httptest.NewRequest(http.MethodPut, "/comment/update", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.Contains(t, w.Body.String(), "Commentaire mis à jour")
	})

	t.Run("403 Forbidden when non-owner tries to update", func(t *testing.T) {
		r := setupCommentTestRouter(int64(2002))
		body, _ := json.Marshal(comment_models.UpdateCommentInput{
			CommentID: 6001,
			Content:   "Tentative non autorisée",
		})
		req := httptest.NewRequest(http.MethodPut, "/comment/update", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusForbidden, w.Code)
		var errResp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
		assert.Equal(t, numan_error.CodeForbidden, errResp.Code)
	})

	t.Run("400 Bad Request on empty content", func(t *testing.T) {
		r := setupCommentTestRouter(int64(1001))
		body, _ := json.Marshal(comment_models.UpdateCommentInput{
			CommentID: 6001,
			Content:   "   ",
		})
		req := httptest.NewRequest(http.MethodPut, "/comment/update", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code)
	})
}
