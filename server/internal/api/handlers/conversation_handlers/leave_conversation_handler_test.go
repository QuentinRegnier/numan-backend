package conversation_handlers_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLeaveConversationHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	seedGroupConversationL1(t, 6402, 301, 302)

	t.Run("200 OK member leaves conversation", func(t *testing.T) {
		r := setupConversationTestRouter(int64(302))
		body, _ := json.Marshal(conversation_models.LeaveConversationInput{ConversationID: 6402})
		req := httptest.NewRequest(http.MethodDelete, "/conversation/delete", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	})

	t.Run("400 Bad Request and 401 Unauthorized", func(t *testing.T) {
		r := setupConversationTestRouter(int64(302))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/conversation/delete", bytes.NewBufferString(`{}`)))
		assert.Equal(t, http.StatusBadRequest, w.Code)

		rUnauth := setupConversationTestRouter(nil)
		w2 := httptest.NewRecorder()
		rUnauth.ServeHTTP(w2, httptest.NewRequest(http.MethodDelete, "/conversation/delete", bytes.NewBufferString(`{"conversation_id":6402}`)))
		assert.Equal(t, http.StatusUnauthorized, w2.Code)
	})
}
