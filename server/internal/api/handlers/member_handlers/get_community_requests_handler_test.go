package member_handlers_test

import (
	"bytes"
	"database/sql/driver"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetCommunityRequestsHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	seedMemberConvL1(t, 7105, 1001, 1002, variables.MemberRolePending)
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"id"}, nil), nil
	}, nil)

	t.Run("200 OK returns community requests list", func(t *testing.T) {
		r := setupMemberTestRouter(int64(1001))
		req := httptest.NewRequest(http.MethodPost, "/conversation/community/members/requests/get", bytes.NewBufferString(`{"conversation_id":7105,"limit":20,"offset":0}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	})

	t.Run("400 Bad Request and 401 Unauthorized", func(t *testing.T) {
		r := setupMemberTestRouter(int64(1001))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/conversation/community/members/requests/get", bytes.NewBufferString(`{}`)))
		assert.Equal(t, http.StatusBadRequest, w.Code)

		w2 := httptest.NewRecorder()
		setupMemberTestRouter(nil).ServeHTTP(w2, httptest.NewRequest(http.MethodPost, "/conversation/community/members/requests/get", bytes.NewBufferString(`{"conversation_id":7105}`)))
		assert.Equal(t, http.StatusUnauthorized, w2.Code)
	})
}
