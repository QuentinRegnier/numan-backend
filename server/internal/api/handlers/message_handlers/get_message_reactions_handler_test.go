package message_handlers_test

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetMessageReactionsHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	seedMessageConvL1(t, 8101, 1001)
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"id"}, nil), nil
	}, nil)

	t.Run("200 OK returns message reactions", func(t *testing.T) {
		r := setupMessageTestRouter(int64(1001))
		body, _ := json.Marshal(message_models.GetMessageReactionsInput{MessageID: 9101, Limit: 20})
		req := httptest.NewRequest(http.MethodPost, "/messages/reactions/list", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	})

	t.Run("400 Bad Request and 401 Unauthorized", func(t *testing.T) {
		r := setupMessageTestRouter(int64(1001))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/messages/reactions/list", bytes.NewBufferString(`{}`)))
		assert.Equal(t, http.StatusBadRequest, w.Code)

		w2 := httptest.NewRecorder()
		setupMessageTestRouter(nil).ServeHTTP(w2, httptest.NewRequest(http.MethodPost, "/messages/reactions/list", bytes.NewBufferString(`{"conversation_id":8101,"message_id":9101}`)))
		assert.Equal(t, http.StatusUnauthorized, w2.Code)
	})
}
