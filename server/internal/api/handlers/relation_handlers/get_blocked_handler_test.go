package relation_handlers_test

import (
	"bytes"
	"database/sql/driver"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetBlockedUsersHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	seedRelationUsersL1(t, 1001, 2002)
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"id"}, nil), nil
	}, nil)

	t.Run("200 OK returns blocked users", func(t *testing.T) {
		r := setupRelationTestRouter(int64(1001))
		req := httptest.NewRequest(http.MethodPost, "/block/get", bytes.NewBufferString(`{"limit":20,"offset":0}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	})

	t.Run("401 Unauthorized when caller missing", func(t *testing.T) {
		w := httptest.NewRecorder()
		setupRelationTestRouter(nil).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/block/get", bytes.NewBufferString(`{}`)))
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})
}
