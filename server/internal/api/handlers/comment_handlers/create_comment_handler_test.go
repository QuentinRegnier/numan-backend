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
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateCommentHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	seedCommentFixtures(t, 5001, 6001, 1001)

	t.Run("200 OK creates comment and enqueues write-behind", func(t *testing.T) {
		r := setupCommentTestRouter(int64(1001))
		body, _ := json.Marshal(comment_models.CreateCommentInput{
			PostID:  5001,
			Content: "Super publication !",
		})
		req := httptest.NewRequest(http.MethodPost, "/comment/set", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.Contains(t, w.Body.String(), "Commentaire en cours de publication")
	})

	t.Run("400 Bad Request on empty content", func(t *testing.T) {
		r := setupCommentTestRouter(int64(1001))
		body, _ := json.Marshal(comment_models.CreateCommentInput{
			PostID:  5001,
			Content: "    ",
		})
		req := httptest.NewRequest(http.MethodPost, "/comment/set", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code)
		var errResp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
		assert.NotEmpty(t, errResp.Code)
	})

	t.Run("401 Unauthorized when caller missing", func(t *testing.T) {
		r := setupCommentTestRouter(nil)
		req := httptest.NewRequest(http.MethodPost, "/comment/set", bytes.NewBufferString(`{"post_id":5001,"content":"hi"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})
}
