package sync_handlers_test

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSyncMessagesHandler(t *testing.T) {
	t.Run("200_returns_empty_deltas_for_valid_member", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		ctx := context.Background()
		require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conversation_models.ConversationPayload{
			ID: 8001, Type: variables.ConversationTypeGroup,
		}))
		require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
			ID: 1, ConversationID: 8001, UserID: 42, Role: variables.MemberRoleNormal,
		}))

		r := setupSyncRouter(int64(42))
		w := performSyncRequest(r, "/sync/messages", map[string]any{
			"conversation_id": 8001,
			"since_ms":        0,
		})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out sync_models.SyncMessagesOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.NotNil(t, out.Messages)
	})

	t.Run("403_non_member_is_forbidden", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		ctx := context.Background()
		require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conversation_models.ConversationPayload{
			ID: 8001, Type: variables.ConversationTypeGroup,
		}))
		_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)
		t.Cleanup(dbCleanup)

		r := setupSyncRouter(int64(999))
		w := performSyncRequest(r, "/sync/messages", map[string]any{
			"conversation_id": 8001,
			"since_ms":        0,
		})
		require.True(t, w.Code == http.StatusForbidden || w.Code == http.StatusNotFound, "got %d: %s", w.Code, w.Body.String())
	})

	t.Run("400_missing_conversation_id", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupSyncRouter(int64(42))
		w := performSyncRequest(r, "/sync/messages", map[string]any{"since_ms": 0})
		require.Equal(t, http.StatusBadRequest, w.Code)
	})
}
