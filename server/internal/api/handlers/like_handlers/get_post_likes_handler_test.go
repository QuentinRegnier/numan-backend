package like_handlers_test

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/like_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetPostLikesHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	seedLikeFixtures(t, 5101, 6101, 1001)
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"id"}, nil), nil
	}, nil)

	t.Run("200 OK returns post likes from L1", func(t *testing.T) {
		r := setupLikeTestRouter(int64(1001))
		body, _ := json.Marshal(like_models.GetPostLikesInput{PostID: 5101, Limit: 20, Offset: 0})
		req := httptest.NewRequest(http.MethodPost, "/like/post/get", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	})

	t.Run("400 Bad Request and 401 Unauthorized", func(t *testing.T) {
		r := setupLikeTestRouter(int64(1001))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/like/post/get", bytes.NewBufferString(`{}`)))
		assert.Equal(t, http.StatusBadRequest, w.Code)

		rUnauth := setupLikeTestRouter(nil)
		w2 := httptest.NewRecorder()
		rUnauth.ServeHTTP(w2, httptest.NewRequest(http.MethodPost, "/like/post/get", bytes.NewBufferString(`{"post_id":5101}`)))
		assert.Equal(t, http.StatusUnauthorized, w2.Code)
	})
}
