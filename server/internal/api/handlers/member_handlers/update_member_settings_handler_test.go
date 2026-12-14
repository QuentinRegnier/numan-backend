package member_handlers_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpdateMemberSettingsHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	seedMemberConvL1(t, 7112, 1001, 1002, variables.MemberRoleNormal)

	t.Run("200 OK updates member settings", func(t *testing.T) {
		r := setupMemberTestRouter(int64(1002))
		body, _ := json.Marshal(member_models.UpdateMemberSettingsInput{
			ConversationID:    7112,
			IsMuted:           1,
			MediaAutoDownload: true,
		})
		req := httptest.NewRequest(http.MethodPatch, "/conversation/settings", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	})

	t.Run("400 Bad Request and 401 Unauthorized", func(t *testing.T) {
		r := setupMemberTestRouter(int64(1002))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPatch, "/conversation/settings", bytes.NewBufferString(`{}`)))
		assert.Equal(t, http.StatusBadRequest, w.Code)

		w2 := httptest.NewRecorder()
		setupMemberTestRouter(nil).ServeHTTP(w2, httptest.NewRequest(http.MethodPatch, "/conversation/settings", bytes.NewBufferString(`{"conversation_id":7112}`)))
		assert.Equal(t, http.StatusUnauthorized, w2.Code)
	})
}
