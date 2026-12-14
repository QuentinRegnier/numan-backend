package conversation_handlers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateCommunityHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(101), lite_models.UserLiteRequest{ID: 101, Username: "mod", Grade: variables.UserGradeModerator, TrustScore: 0.90}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(102), lite_models.UserLiteRequest{ID: 102, Username: "owner", Grade: variables.UserGradeUser, TrustScore: 0.90}))

	t.Run("200/201 creates public community", func(t *testing.T) {
		r := setupConversationTestRouter(int64(101))
		body, _ := json.Marshal(conversation_models.CreateCommunityInput{Title: "Go FR", Lang: "fr", OwnerID: 102})
		req := httptest.NewRequest(http.MethodPost, "/conversation/community/set", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.True(t, w.Code == http.StatusOK || w.Code == http.StatusCreated, "code=%d body=%s", w.Code, w.Body.String())
	})

	t.Run("400 Bad Request on invalid JSON and 401 on missing auth", func(t *testing.T) {
		r := setupConversationTestRouter(int64(101))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/conversation/community/set", bytes.NewBufferString(`{bad`)))
		assert.Equal(t, http.StatusBadRequest, w.Code)

		rUnauth := setupConversationTestRouter(nil)
		w2 := httptest.NewRecorder()
		rUnauth.ServeHTTP(w2, httptest.NewRequest(http.MethodPost, "/conversation/community/set", bytes.NewBufferString(`{"title":"Go"}`)))
		assert.Equal(t, http.StatusUnauthorized, w2.Code)
	})
}
