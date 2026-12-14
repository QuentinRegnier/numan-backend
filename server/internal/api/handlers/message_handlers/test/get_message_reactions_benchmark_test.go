package message_handlers_benchmark_test

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/message_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkGetMessageReactionsHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedisTB(b)
	ctx := context.Background()
	now := domain.NowMillis()
	conv := conversation_models.ConversationPayload{ID: 8101, Type: variables.ConversationTypeGroup, Title: "Chat", State: variables.ConversationStateActive, CreatedAt: now, UpdatedAt: now}
	member := member_models.MemberPayload{ID: 81011, ConversationID: 8101, UserID: 1001, Role: variables.MemberRoleOwner, Settings: member_models.DefaultMemberSettings(conv.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now}
	require.NoError(b, object_cache_service.SetConversationInObjectCache(ctx, conv))
	require.NoError(b, object_cache_service.SetMemberInObjectCache(ctx, member))
	require.NoError(b, object_cache_service.SetMessageInObjectCache(ctx, message_models.MessagePayload{
		ID: 9101, ConversationID: 8101, SenderID: 1001, Content: "Hello bench", Visibility: true, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(b, redis.ConvParticipants.SAdd(ctx, int64(8101), int64(1001)))

	_, cleanup := test.SetupMockDB(&testing.T{}, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"id"}, nil), nil
	}, nil)
	b.Cleanup(cleanup)

	r := gin.New()
	r.POST("/messages/reactions/list", func(c *gin.Context) {
		c.Set("userID", int64(1001))
		message_handlers.GetMessageReactionsHandler(c)
	})
	payload, _ := json.Marshal(message_models.GetMessageReactionsInput{MessageID: 9101, Limit: 20})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/messages/reactions/list", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
