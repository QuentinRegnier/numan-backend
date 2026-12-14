package member_handlers_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMuteMemberHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	seedMemberConvL1(t, 7108, 1001, 1002, variables.MemberRoleNormal)

	t.Run("200 OK owner mutes member", func(t *testing.T) {
		r := setupMemberTestRouter(int64(1001))
		body, _ := json.Marshal(member_models.MuteMemberInput{
			ConversationID:  7108,
			TargetUserID:    1002,
			RestrictedUntil: domain.NowMillis() + int64(time.Hour/time.Millisecond),
		})
		req := httptest.NewRequest(http.MethodPost, "/conversations/members/mute", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	})

	t.Run("400 Bad Request and 401 Unauthorized", func(t *testing.T) {
		r := setupMemberTestRouter(int64(1001))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/conversations/members/mute", bytes.NewBufferString(`{}`)))
		assert.Equal(t, http.StatusBadRequest, w.Code)

		w2 := httptest.NewRecorder()
		setupMemberTestRouter(nil).ServeHTTP(w2, httptest.NewRequest(http.MethodPost, "/conversations/members/mute", bytes.NewBufferString(`{"conversation_id":7108,"target_user_id":1002}`)))
		assert.Equal(t, http.StatusUnauthorized, w2.Code)
	})
}
