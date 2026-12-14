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

func TestUnpinConversationHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	seedGroupConversationL1(t, 6405, 301, 302)
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"pinned_index"}, nil), nil
	}, nil)

	t.Run("200 OK unpins conversation", func(t *testing.T) {
		r := setupConversationTestRouter(int64(301))
		// Pin first then unpin
		pinBody, _ := json.Marshal(conversation_models.PinConversationInput{ConversationID: 6405})
		wPin := httptest.NewRecorder()
		r.ServeHTTP(wPin, httptest.NewRequest(http.MethodPost, "/conversation/pin", bytes.NewReader(pinBody)))
		require.Equal(t, http.StatusOK, wPin.Code)

		body, _ := json.Marshal(conversation_models.UnpinConversationInput{ConversationID: 6405})
		req := httptest.NewRequest(http.MethodDelete, "/conversation/unpin", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	})

	t.Run("400 Bad Request and 401 Unauthorized", func(t *testing.T) {
		r := setupConversationTestRouter(int64(301))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/conversation/unpin", bytes.NewBufferString(`{}`)))
		assert.Equal(t, http.StatusBadRequest, w.Code)

		rUnauth := setupConversationTestRouter(nil)
		w2 := httptest.NewRecorder()
		rUnauth.ServeHTTP(w2, httptest.NewRequest(http.MethodDelete, "/conversation/unpin", bytes.NewBufferString(`{"conversation_id":6405}`)))
		assert.Equal(t, http.StatusUnauthorized, w2.Code)
	})
}
