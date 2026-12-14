package like_handlers_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/like_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLikeCommentHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	seedLikeFixtures(t, 5101, 6101, 1001)

	t.Run("200 OK likes and unlikes comment", func(t *testing.T) {
		r := setupLikeTestRouter(int64(1001))
		body, _ := json.Marshal(like_models.LikeCommentInput{CommentID: 6101, Action: "like"})
		req := httptest.NewRequest(http.MethodPost, "/like/comment/set", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		body2, _ := json.Marshal(like_models.LikeCommentInput{CommentID: 6101, Action: "unlike"})
		req2 := httptest.NewRequest(http.MethodPost, "/like/comment/set", bytes.NewReader(body2))
		req2.Header.Set("Content-Type", "application/json")
		w2 := httptest.NewRecorder()
		r.ServeHTTP(w2, req2)
		require.Equal(t, http.StatusOK, w2.Code, "body=%s", w2.Body.String())
	})

	t.Run("400 Bad Request on invalid action and 401 when unauthenticated", func(t *testing.T) {
		r := setupLikeTestRouter(int64(1001))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/like/comment/set", bytes.NewBufferString(`{"comment_id":6101,"action":"invalid"}`)))
		assert.Equal(t, http.StatusBadRequest, w.Code)

		rUnauth := setupLikeTestRouter(nil)
		w2 := httptest.NewRecorder()
		rUnauth.ServeHTTP(w2, httptest.NewRequest(http.MethodPost, "/like/comment/set", bytes.NewBufferString(`{"comment_id":6101,"action":"like"}`)))
		assert.Equal(t, http.StatusUnauthorized, w2.Code)
	})
}
