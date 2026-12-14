package conversation_handlers_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpdateConversationHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	seedGroupConversationL1(t, 6406, 301, 302)

	t.Run("200 OK owner updates conversation title", func(t *testing.T) {
		r := setupConversationTestRouter(int64(301))
		body, _ := json.Marshal(conversation_models.UpdateConversationInput{
			ConversationID: 6406,
			Title:          "Updated Community Title",
		})
		req := httptest.NewRequest(http.MethodPut, "/conversation/update", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	})

	t.Run("403 Forbidden when regular member tries to update", func(t *testing.T) {
		r := setupConversationTestRouter(int64(302))
		body, _ := json.Marshal(conversation_models.UpdateConversationInput{
			ConversationID: 6406,
			Title:          "Unauthorized Edit",
		})
		req := httptest.NewRequest(http.MethodPut, "/conversation/update", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		assert.Equal(t, http.StatusForbidden, w.Code)
	})

	t.Run("400 Bad Request and 401 Unauthorized", func(t *testing.T) {
		r := setupConversationTestRouter(int64(301))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/conversation/update", bytes.NewBufferString(`{}`)))
		assert.Equal(t, http.StatusBadRequest, w.Code)

		rUnauth := setupConversationTestRouter(nil)
		w2 := httptest.NewRecorder()
		rUnauth.ServeHTTP(w2, httptest.NewRequest(http.MethodPut, "/conversation/update", bytes.NewBufferString(`{"conversation_id":6406}`)))
		assert.Equal(t, http.StatusUnauthorized, w2.Code)
	})
}
