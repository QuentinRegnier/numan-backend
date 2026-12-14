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

func TestPinConversationHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	seedGroupConversationL1(t, 6403, 301, 302)
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"pinned_index"}, nil), nil
	}, nil)

	t.Run("200 OK pins conversation", func(t *testing.T) {
		r := setupConversationTestRouter(int64(301))
		body, _ := json.Marshal(conversation_models.PinConversationInput{ConversationID: 6403})
		req := httptest.NewRequest(http.MethodPost, "/conversation/pin", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	})

	t.Run("400 Bad Request and 401 Unauthorized", func(t *testing.T) {
		r := setupConversationTestRouter(int64(301))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/conversation/pin", bytes.NewBufferString(`{}`)))
		assert.Equal(t, http.StatusBadRequest, w.Code)

		rUnauth := setupConversationTestRouter(nil)
		w2 := httptest.NewRecorder()
		rUnauth.ServeHTTP(w2, httptest.NewRequest(http.MethodPost, "/conversation/pin", bytes.NewBufferString(`{"conversation_id":6403}`)))
		assert.Equal(t, http.StatusUnauthorized, w2.Code)
	})
}
