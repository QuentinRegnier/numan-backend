package member_handlers_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAcceptCommunityRequestHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	seedMemberConvL1(t, 7101, 1001, 1002, variables.MemberRolePending)

	t.Run("200 OK accepts pending community request", func(t *testing.T) {
		r := setupMemberTestRouter(int64(1001))
		body, _ := json.Marshal(member_models.AcceptCommunityRequestInput{ConversationID: 7101, TargetUserID: 1002})
		req := httptest.NewRequest(http.MethodPost, "/conversation/community/members/requests/accept", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	})

	t.Run("400 Bad Request and 401 Unauthorized", func(t *testing.T) {
		r := setupMemberTestRouter(int64(1001))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/conversation/community/members/requests/accept", bytes.NewBufferString(`{}`)))
		assert.Equal(t, http.StatusBadRequest, w.Code)

		w2 := httptest.NewRecorder()
		setupMemberTestRouter(nil).ServeHTTP(w2, httptest.NewRequest(http.MethodPost, "/conversation/community/members/requests/accept", bytes.NewBufferString(`{"conversation_id":7101,"target_user_id":1002}`)))
		assert.Equal(t, http.StatusUnauthorized, w2.Code)
	})
}
