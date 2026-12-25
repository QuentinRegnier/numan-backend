package sync_handlers_benchmark_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/sync_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
)

func BenchmarkSyncMessagesHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	_ = env.FlushRedis(ctx)
	if err := object_cache_service.SetConversationInObjectCache(ctx, conversation_models.ConversationPayload{
		ID: 8001, Type: variables.ConversationTypeGroup,
	}); err != nil {
		b.Fatalf("seed conv failed: %v", err)
	}
	if err := object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID: 1, ConversationID: 8001, UserID: 42, Role: variables.MemberRoleNormal,
	}); err != nil {
		b.Fatalf("seed member failed: %v", err)
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-sync-messages")
		c.Set("userID", int64(42))
		c.Next()
	})
	r.POST("/sync/messages", sync_handlers.SyncMessagesHandler)

	body := []byte(`{"conversation_id":8001,"since_ms":0}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/sync/messages", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
