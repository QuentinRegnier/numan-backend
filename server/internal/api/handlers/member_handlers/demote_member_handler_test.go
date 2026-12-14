package member_handlers_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDemoteMemberHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	seedMemberConvL1(t, 7103, 1001, 1002, variables.MemberRoleAdmin)

	t.Run("200 OK owner demotes admin", func(t *testing.T) {
		r := setupMemberTestRouter(int64(1001))
		req := httptest.NewRequest(http.MethodDelete, "/group/promote/delete", bytes.NewBufferString(`{"conversation_id":7103,"target_user_id":1002}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	})

	t.Run("400 Bad Request and 401 Unauthorized", func(t *testing.T) {
		r := setupMemberTestRouter(int64(1001))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/group/promote/delete", bytes.NewBufferString(`{}`)))
		assert.Equal(t, http.StatusBadRequest, w.Code)

		w2 := httptest.NewRecorder()
		setupMemberTestRouter(nil).ServeHTTP(w2, httptest.NewRequest(http.MethodDelete, "/group/promote/delete", bytes.NewBufferString(`{"conversation_id":7103,"target_user_id":1002}`)))
		assert.Equal(t, http.StatusUnauthorized, w2.Code)
	})
}
