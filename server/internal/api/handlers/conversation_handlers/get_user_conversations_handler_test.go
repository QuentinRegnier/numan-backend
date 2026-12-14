package conversation_handlers_test

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetUserConversationsHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	seedGroupConversationL1(t, 6302, 301, 302)
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"id"}, nil), nil
	}, nil)

	t.Run("200 OK returns user paginated conversations", func(t *testing.T) {
		r := setupConversationTestRouter(int64(301))
		body, _ := json.Marshal(conversation_models.GetUserConversationsInput{Limit: 1, Offset: 0})
		req := httptest.NewRequest(http.MethodPost, "/conversation/user/get", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	})

	t.Run("400 Bad Request on invalid JSON and 401 when unauthenticated", func(t *testing.T) {
		r := setupConversationTestRouter(int64(301))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/conversation/user/get", bytes.NewBufferString(`{bad`)))
		assert.Equal(t, http.StatusBadRequest, w.Code)

		rUnauth := setupConversationTestRouter(nil)
		w2 := httptest.NewRecorder()
		rUnauth.ServeHTTP(w2, httptest.NewRequest(http.MethodPost, "/conversation/user/get", bytes.NewBufferString(`{}`)))
		assert.Equal(t, http.StatusUnauthorized, w2.Code)
	})
}
