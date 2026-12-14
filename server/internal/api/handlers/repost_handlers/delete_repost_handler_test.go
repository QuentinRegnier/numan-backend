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

func TestDeleteRepostHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	seedRepostFixtures(t, 5402, 1001, 2002)

	t.Run("200 OK deletes repost", func(t *testing.T) {
		r := setupRepostTestRouter(int64(2002))
		wCreate := httptest.NewRecorder()
		r.ServeHTTP(wCreate, httptest.NewRequest(http.MethodPost, "/repost/set", bytes.NewBufferString(`{"post_id":5402}`)))
		require.True(t, wCreate.Code == http.StatusOK || wCreate.Code == http.StatusCreated)

		req := httptest.NewRequest(http.MethodPost, "/repost/delete", bytes.NewBufferString(`{"post_id":5402}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	})

	t.Run("400 Bad Request and 401 Unauthorized", func(t *testing.T) {
		w := httptest.NewRecorder()
		setupRepostTestRouter(int64(2002)).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/repost/delete", bytes.NewBufferString(`{}`)))
		assert.Equal(t, http.StatusBadRequest, w.Code)

		w2 := httptest.NewRecorder()
		setupRepostTestRouter(nil).ServeHTTP(w2, httptest.NewRequest(http.MethodPost, "/repost/delete", bytes.NewBufferString(`{"post_id":5402}`)))
		assert.Equal(t, http.StatusUnauthorized, w2.Code)
	})
}
