package member_handlers_benchmark_test

import (
	"bytes"
	"context"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func seedMemberBenchL1(b *testing.B, convID, ownerID, targetID int64, targetRole int) {
	b.Helper()
	ctx := context.Background()
	now := domain.NowMillis()
	conv := conversation_models.ConversationPayload{
		ID: convID, Type: variables.ConversationTypeCommunityPub, Title: "Member Bench",
		State: variables.ConversationStateActive, Lang: "fr",
		Settings: conversation_models.ConversationSettings{AddMemberPermission: true}, CreatedAt: now, UpdatedAt: now,
	}
	owner := member_models.MemberPayload{
		ID: convID*10 + 1, ConversationID: convID, UserID: ownerID, Role: variables.MemberRoleOwner,
		Settings: member_models.DefaultMemberSettings(conv.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	require.NoError(b, object_cache_service.SetConversationInObjectCache(ctx, conv))
	require.NoError(b, object_cache_service.SetMemberInObjectCache(ctx, owner))
	require.NoError(b, redis.ConvParticipants.SAdd(ctx, convID, ownerID))
	require.NoError(b, redis.UsersLite.SetObject(ctx, ownerID, lite_models.UserLiteRequest{ID: ownerID, Username: "owner_m"}))

	if targetID > 0 {
		target := member_models.MemberPayload{
			ID: convID*10 + 2, ConversationID: convID, UserID: targetID, Role: targetRole,
			Settings: member_models.DefaultMemberSettings(conv.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
		}
		require.NoError(b, object_cache_service.SetMemberInObjectCache(ctx, target))
		if targetRole >= variables.MemberRoleNormal {
			require.NoError(b, redis.ConvParticipants.SAdd(ctx, convID, targetID))
		}
		require.NoError(b, redis.UsersLite.SetObject(ctx, targetID, lite_models.UserLiteRequest{ID: targetID, Username: "target_m"}))
	}
}

func doMemberBenchReq(b *testing.B, r *gin.Engine, method, path string, payload []byte) {
	b.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code < 200 || w.Code >= 300 {
		b.Fatalf("expected 2xx for %s %s, got %d: %s", method, path, w.Code, w.Body.String())
	}
}
