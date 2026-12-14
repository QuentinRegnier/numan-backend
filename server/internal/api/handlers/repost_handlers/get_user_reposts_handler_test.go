package repost_handlers_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetUserRepostsHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	seedRepostFixtures(t, 5403, 1001, 2002)

	t.Run("200 OK returns user reposts from L1", func(t *testing.T) {
		r := setupRepostTestRouter(int64(2002))
		wCreate := httptest.NewRecorder()
		r.ServeHTTP(wCreate, httptest.NewRequest(http.MethodPost, "/repost/set", bytes.NewBufferString(`{"post_id":5403}`)))
		require.True(t, wCreate.Code == http.StatusOK || wCreate.Code == http.StatusCreated)

		req := httptest.NewRequest(http.MethodPost, "/repost/user/get", bytes.NewBufferString(`{"user_id":2002,"limit":1,"offset":0}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	})

	t.Run("400 Bad Request and 401 Unauthorized", func(t *testing.T) {
		w := httptest.NewRecorder()
		setupRepostTestRouter(int64(2002)).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/repost/user/get", bytes.NewBufferString(`{}`)))
		assert.Equal(t, http.StatusBadRequest, w.Code)

		w2 := httptest.NewRecorder()
		setupRepostTestRouter(nil).ServeHTTP(w2, httptest.NewRequest(http.MethodPost, "/repost/user/get", bytes.NewBufferString(`{"user_id":2002}`)))
		assert.Equal(t, http.StatusUnauthorized, w2.Code)
	})
}
