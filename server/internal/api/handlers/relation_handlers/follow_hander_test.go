package relation_handlers_test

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

func TestFollowAndUnFollowHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	seedRelationUsersL1(t, 1001, 2002)

	t.Run("200 OK follows and unfollows user", func(t *testing.T) {
		r := setupRelationTestRouter(int64(1001))
		req := httptest.NewRequest(http.MethodPost, "/follow/set", bytes.NewBufferString(`{"target_id":2002}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		req2 := httptest.NewRequest(http.MethodDelete, "/follow/delete", bytes.NewBufferString(`{"target_id":2002}`))
		req2.Header.Set("Content-Type", "application/json")
		w2 := httptest.NewRecorder()
		r.ServeHTTP(w2, req2)
		require.Equal(t, http.StatusOK, w2.Code, "body=%s", w2.Body.String())
	})

	t.Run("400 Bad Request and 401 Unauthorized", func(t *testing.T) {
		r := setupRelationTestRouter(int64(1001))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/follow/set", bytes.NewBufferString(`{}`)))
		assert.Equal(t, http.StatusBadRequest, w.Code)

		w2 := httptest.NewRecorder()
		setupRelationTestRouter(nil).ServeHTTP(w2, httptest.NewRequest(http.MethodPost, "/follow/set", bytes.NewBufferString(`{"target_id":2002}`)))
		assert.Equal(t, http.StatusUnauthorized, w2.Code)
	})
}
