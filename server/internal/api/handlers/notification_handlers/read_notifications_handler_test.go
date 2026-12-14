package notification_handlers_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/notification_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadNotificationsHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)

	t.Run("200 OK marks notifications as read", func(t *testing.T) {
		r := setupNotificationTestRouter(int64(1001))
		body, _ := json.Marshal(notification_models.ReadNotificationsInput{ReadUpToID: 9999})
		req := httptest.NewRequest(http.MethodPost, "/notifications/read", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	})

	t.Run("400 Bad Request and 401 Unauthorized", func(t *testing.T) {
		r := setupNotificationTestRouter(int64(1001))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/notifications/read", bytes.NewBufferString(`{bad`)))
		assert.Equal(t, http.StatusBadRequest, w.Code)

		w2 := httptest.NewRecorder()
		setupNotificationTestRouter(nil).ServeHTTP(w2, httptest.NewRequest(http.MethodPost, "/notifications/read", bytes.NewBufferString(`{"read_all":true}`)))
		assert.Equal(t, http.StatusUnauthorized, w2.Code)
	})
}
