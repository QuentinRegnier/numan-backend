package conversation_handlers_benchmark_test

import (
	"bytes"
	"context"
	"net/http/httptest"
	"strconv"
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

func seedConvBench(b *testing.B, convID, ownerID, memberID int64) {
	b.Helper()
	ctx := context.Background()
	now := domain.NowMillis()
	conv := conversation_models.ConversationPayload{
		ID: convID, Type: variables.ConversationTypeCommunityPub, Title: "Bench Community",
		State: variables.ConversationStateActive, Lang: "fr",
		Settings:  conversation_models.ConversationSettings{AddMemberPermission: true, WritePermission: 0},
		CreatedAt: now, UpdatedAt: now,
	}
	owner := member_models.MemberPayload{
		ID: convID*10 + 1, ConversationID: convID, UserID: ownerID, Role: variables.MemberRoleOwner,
		Settings: member_models.DefaultMemberSettings(conv.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	require.NoError(b, object_cache_service.SetConversationInObjectCache(ctx, conv))
	require.NoError(b, object_cache_service.SetMemberInObjectCache(ctx, owner))
	require.NoError(b, redis.ConvParticipants.SAdd(ctx, convID, ownerID))
	require.NoError(b, redis.UsersLite.SetObject(ctx, ownerID, lite_models.UserLiteRequest{ID: ownerID, Username: "owner_bench", Grade: variables.UserGradeModerator, TrustScore: 0.90}))
	require.NoError(b, redis.UserInbox.ZAdd(ctx, ownerID, float64(now), strconv.FormatInt(convID, 10)))

	if memberID > 0 {
		m := member_models.MemberPayload{
			ID: convID*10 + 2, ConversationID: convID, UserID: memberID, Role: variables.MemberRoleNormal,
			Settings: member_models.DefaultMemberSettings(conv.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
		}
		require.NoError(b, object_cache_service.SetMemberInObjectCache(ctx, m))
		require.NoError(b, redis.ConvParticipants.SAdd(ctx, convID, memberID))
		require.NoError(b, redis.UsersLite.SetObject(ctx, memberID, lite_models.UserLiteRequest{ID: memberID, Username: "member_bench", Grade: variables.UserGradeUser, TrustScore: 0.85}))
		require.NoError(b, redis.UserInbox.ZAdd(ctx, memberID, float64(now), strconv.FormatInt(convID, 10)))
	}
}

func doConvBenchReq(b *testing.B, r *gin.Engine, method, path string, payload []byte) {
	b.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code < 200 || w.Code >= 300 {
		b.Fatalf("expected 2xx for %s %s, got %d: %s", method, path, w.Code, w.Body.String())
	}
}
