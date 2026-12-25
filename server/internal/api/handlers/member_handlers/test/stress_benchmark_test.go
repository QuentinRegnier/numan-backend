package member_handlers_benchmark_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/member_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

const stressMemberLimit = 50

func stressMemberBenchmarks() []test.StressBenchEntry {
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressAcceptCommunityReq_Redis", Route: "POST /conversation/community/members/requests/accept", Mode: test.StressModeRedis, Volume: "60 reqs", Fn: BenchmarkStressAcceptCommunityReq_Redis},
		{Name: "BenchmarkStressAcceptCommunityReq_Mongo", Route: "POST /conversation/community/members/requests/accept", Mode: test.StressModeMongo, Volume: "60 reqs", Fn: BenchmarkStressAcceptCommunityReq_Mongo},
		{Name: "BenchmarkStressAcceptCommunityReq_Postgres", Route: "POST /conversation/community/members/requests/accept", Mode: test.StressModePostgres, Volume: "60 reqs", Fn: BenchmarkStressAcceptCommunityReq_Postgres},

		{Name: "BenchmarkStressBanMember_Redis", Route: "DELETE /group/user/ban/set", Mode: test.StressModeRedis, Volume: "500 members", Fn: BenchmarkStressBanMember_Redis},
		{Name: "BenchmarkStressBanMember_Mongo", Route: "DELETE /group/user/ban/set", Mode: test.StressModeMongo, Volume: "500 members", Fn: BenchmarkStressBanMember_Mongo},
		{Name: "BenchmarkStressBanMember_Postgres", Route: "DELETE /group/user/ban/set", Mode: test.StressModePostgres, Volume: "500 members", Fn: BenchmarkStressBanMember_Postgres},

		{Name: "BenchmarkStressDemoteMember_Redis", Route: "DELETE /group/promote/delete", Mode: test.StressModeRedis, Volume: "500 members", Fn: BenchmarkStressDemoteMember_Redis},
		{Name: "BenchmarkStressDemoteMember_Mongo", Route: "DELETE /group/promote/delete", Mode: test.StressModeMongo, Volume: "500 members", Fn: BenchmarkStressDemoteMember_Mongo},
		{Name: "BenchmarkStressDemoteMember_Postgres", Route: "DELETE /group/promote/delete", Mode: test.StressModePostgres, Volume: "500 members", Fn: BenchmarkStressDemoteMember_Postgres},

		{Name: "BenchmarkStressGetBannedMembers_Redis", Route: "POST /group/user/ban/get", Mode: test.StressModeRedis, Volume: "100 banned", Fn: BenchmarkStressGetBannedMembers_Redis},
		{Name: "BenchmarkStressGetBannedMembers_Mongo", Route: "POST /group/user/ban/get", Mode: test.StressModeMongo, Volume: "100 banned", Fn: BenchmarkStressGetBannedMembers_Mongo},
		{Name: "BenchmarkStressGetBannedMembers_Postgres", Route: "POST /group/user/ban/get", Mode: test.StressModePostgres, Volume: "100 banned", Fn: BenchmarkStressGetBannedMembers_Postgres},

		{Name: "BenchmarkStressGetCommunityReqs_Redis", Route: "POST /conversation/community/members/requests/get", Mode: test.StressModeRedis, Volume: "60 reqs", Fn: BenchmarkStressGetCommunityReqs_Redis},
		{Name: "BenchmarkStressGetCommunityReqs_Mongo", Route: "POST /conversation/community/members/requests/get", Mode: test.StressModeMongo, Volume: "60 reqs", Fn: BenchmarkStressGetCommunityReqs_Mongo},
		{Name: "BenchmarkStressGetCommunityReqs_Postgres", Route: "POST /conversation/community/members/requests/get", Mode: test.StressModePostgres, Volume: "60 reqs", Fn: BenchmarkStressGetCommunityReqs_Postgres},

		{Name: "BenchmarkStressGetConvMembers_Redis", Route: "POST /conversation/members/get", Mode: test.StressModeRedis, Volume: "500 members", Fn: BenchmarkStressGetConvMembers_Redis},
		{Name: "BenchmarkStressGetConvMembers_Mongo", Route: "POST /conversation/members/get", Mode: test.StressModeMongo, Volume: "500 members", Fn: BenchmarkStressGetConvMembers_Mongo},
		{Name: "BenchmarkStressGetConvMembers_Postgres", Route: "POST /conversation/members/get", Mode: test.StressModePostgres, Volume: "500 members", Fn: BenchmarkStressGetConvMembers_Postgres},

		{Name: "BenchmarkStressGetMutedMembers_Redis", Route: "POST /conversations/members/muted", Mode: test.StressModeRedis, Volume: "60 muted", Fn: BenchmarkStressGetMutedMembers_Redis},
		{Name: "BenchmarkStressGetMutedMembers_Mongo", Route: "POST /conversations/members/muted", Mode: test.StressModeMongo, Volume: "60 muted", Fn: BenchmarkStressGetMutedMembers_Mongo},
		{Name: "BenchmarkStressGetMutedMembers_Postgres", Route: "POST /conversations/members/muted", Mode: test.StressModePostgres, Volume: "60 muted", Fn: BenchmarkStressGetMutedMembers_Postgres},

		{Name: "BenchmarkStressMuteMember_Redis", Route: "POST /conversations/members/mute", Mode: test.StressModeRedis, Volume: "500 members", Fn: BenchmarkStressMuteMember_Redis},
		{Name: "BenchmarkStressMuteMember_Mongo", Route: "POST /conversations/members/mute", Mode: test.StressModeMongo, Volume: "500 members", Fn: BenchmarkStressMuteMember_Mongo},
		{Name: "BenchmarkStressMuteMember_Postgres", Route: "POST /conversations/members/mute", Mode: test.StressModePostgres, Volume: "500 members", Fn: BenchmarkStressMuteMember_Postgres},

		{Name: "BenchmarkStressPromoteMember_Redis", Route: "POST /group/promote/set", Mode: test.StressModeRedis, Volume: "500 members", Fn: BenchmarkStressPromoteMember_Redis},
		{Name: "BenchmarkStressPromoteMember_Mongo", Route: "POST /group/promote/set", Mode: test.StressModeMongo, Volume: "500 members", Fn: BenchmarkStressPromoteMember_Mongo},
		{Name: "BenchmarkStressPromoteMember_Postgres", Route: "POST /group/promote/set", Mode: test.StressModePostgres, Volume: "500 members", Fn: BenchmarkStressPromoteMember_Postgres},

		{Name: "BenchmarkStressRefuseCommunityReq_Redis", Route: "POST /conversation/community/members/requests/refusal", Mode: test.StressModeRedis, Volume: "60 reqs", Fn: BenchmarkStressRefuseCommunityReq_Redis},
		{Name: "BenchmarkStressRefuseCommunityReq_Mongo", Route: "POST /conversation/community/members/requests/refusal", Mode: test.StressModeMongo, Volume: "60 reqs", Fn: BenchmarkStressRefuseCommunityReq_Mongo},
		{Name: "BenchmarkStressRefuseCommunityReq_Postgres", Route: "POST /conversation/community/members/requests/refusal", Mode: test.StressModePostgres, Volume: "60 reqs", Fn: BenchmarkStressRefuseCommunityReq_Postgres},

		{Name: "BenchmarkStressUnbanMembers_Redis", Route: "POST /group/user/ban/delete", Mode: test.StressModeRedis, Volume: "100 banned", Fn: BenchmarkStressUnbanMembers_Redis},
		{Name: "BenchmarkStressUnbanMembers_Mongo", Route: "POST /group/user/ban/delete", Mode: test.StressModeMongo, Volume: "100 banned", Fn: BenchmarkStressUnbanMembers_Mongo},
		{Name: "BenchmarkStressUnbanMembers_Postgres", Route: "POST /group/user/ban/delete", Mode: test.StressModePostgres, Volume: "100 banned", Fn: BenchmarkStressUnbanMembers_Postgres},

		{Name: "BenchmarkStressUpdateMemberSettings_Redis", Route: "PATCH /conversation/settings", Mode: test.StressModeRedis, Volume: "500 members", Fn: BenchmarkStressUpdateMemberSettings_Redis},
		{Name: "BenchmarkStressUpdateMemberSettings_Mongo", Route: "PATCH /conversation/settings", Mode: test.StressModeMongo, Volume: "500 members", Fn: BenchmarkStressUpdateMemberSettings_Mongo},
		{Name: "BenchmarkStressUpdateMemberSettings_Postgres", Route: "PATCH /conversation/settings", Mode: test.StressModePostgres, Volume: "500 members", Fn: BenchmarkStressUpdateMemberSettings_Postgres},
	}
}

func BenchmarkStressAcceptCommunityReq_Redis(b *testing.B) {
	benchStressAcceptCommunityReq(b, test.StressModeRedis)
}
func BenchmarkStressAcceptCommunityReq_Mongo(b *testing.B) {
	benchStressAcceptCommunityReq(b, test.StressModeMongo)
}
func BenchmarkStressAcceptCommunityReq_Postgres(b *testing.B) {
	benchStressAcceptCommunityReq(b, test.StressModePostgres)
}
func BenchmarkStressBanMember_Redis(b *testing.B) { benchStressBanMember(b, test.StressModeRedis) }
func BenchmarkStressBanMember_Mongo(b *testing.B) { benchStressBanMember(b, test.StressModeMongo) }
func BenchmarkStressBanMember_Postgres(b *testing.B) {
	benchStressBanMember(b, test.StressModePostgres)
}
func BenchmarkStressDemoteMember_Redis(b *testing.B) {
	benchStressDemoteMember(b, test.StressModeRedis)
}
func BenchmarkStressDemoteMember_Mongo(b *testing.B) {
	benchStressDemoteMember(b, test.StressModeMongo)
}
func BenchmarkStressDemoteMember_Postgres(b *testing.B) {
	benchStressDemoteMember(b, test.StressModePostgres)
}
func BenchmarkStressGetBannedMembers_Redis(b *testing.B) {
	benchStressGetBannedMembers(b, test.StressModeRedis)
}
func BenchmarkStressGetBannedMembers_Mongo(b *testing.B) {
	benchStressGetBannedMembers(b, test.StressModeMongo)
}
func BenchmarkStressGetBannedMembers_Postgres(b *testing.B) {
	benchStressGetBannedMembers(b, test.StressModePostgres)
}
func BenchmarkStressGetCommunityReqs_Redis(b *testing.B) {
	benchStressGetCommunityReqs(b, test.StressModeRedis)
}
func BenchmarkStressGetCommunityReqs_Mongo(b *testing.B) {
	benchStressGetCommunityReqs(b, test.StressModeMongo)
}
func BenchmarkStressGetCommunityReqs_Postgres(b *testing.B) {
	benchStressGetCommunityReqs(b, test.StressModePostgres)
}
func BenchmarkStressGetConvMembers_Redis(b *testing.B) {
	benchStressGetConversationMembers(b, test.StressModeRedis)
}
func BenchmarkStressGetConvMembers_Mongo(b *testing.B) {
	benchStressGetConversationMembers(b, test.StressModeMongo)
}
func BenchmarkStressGetConvMembers_Postgres(b *testing.B) {
	benchStressGetConversationMembers(b, test.StressModePostgres)
}
func BenchmarkStressGetMutedMembers_Redis(b *testing.B) {
	benchStressGetMutedMembers(b, test.StressModeRedis)
}
func BenchmarkStressGetMutedMembers_Mongo(b *testing.B) {
	benchStressGetMutedMembers(b, test.StressModeMongo)
}
func BenchmarkStressGetMutedMembers_Postgres(b *testing.B) {
	benchStressGetMutedMembers(b, test.StressModePostgres)
}
func BenchmarkStressMuteMember_Redis(b *testing.B) { benchStressMuteMember(b, test.StressModeRedis) }
func BenchmarkStressMuteMember_Mongo(b *testing.B) { benchStressMuteMember(b, test.StressModeMongo) }
func BenchmarkStressMuteMember_Postgres(b *testing.B) {
	benchStressMuteMember(b, test.StressModePostgres)
}
func BenchmarkStressPromoteMember_Redis(b *testing.B) {
	benchStressPromoteMember(b, test.StressModeRedis)
}
func BenchmarkStressPromoteMember_Mongo(b *testing.B) {
	benchStressPromoteMember(b, test.StressModeMongo)
}
func BenchmarkStressPromoteMember_Postgres(b *testing.B) {
	benchStressPromoteMember(b, test.StressModePostgres)
}
func BenchmarkStressRefuseCommunityReq_Redis(b *testing.B) {
	benchStressRefuseCommunityReq(b, test.StressModeRedis)
}
func BenchmarkStressRefuseCommunityReq_Mongo(b *testing.B) {
	benchStressRefuseCommunityReq(b, test.StressModeMongo)
}
func BenchmarkStressRefuseCommunityReq_Postgres(b *testing.B) {
	benchStressRefuseCommunityReq(b, test.StressModePostgres)
}
func BenchmarkStressUnbanMembers_Redis(b *testing.B) {
	benchStressUnbanMembers(b, test.StressModeRedis)
}
func BenchmarkStressUnbanMembers_Mongo(b *testing.B) {
	benchStressUnbanMembers(b, test.StressModeMongo)
}
func BenchmarkStressUnbanMembers_Postgres(b *testing.B) {
	benchStressUnbanMembers(b, test.StressModePostgres)
}
func BenchmarkStressUpdateMemberSettings_Redis(b *testing.B) {
	benchStressUpdateMemberSettings(b, test.StressModeRedis)
}
func BenchmarkStressUpdateMemberSettings_Mongo(b *testing.B) {
	benchStressUpdateMemberSettings(b, test.StressModeMongo)
}
func BenchmarkStressUpdateMemberSettings_Postgres(b *testing.B) {
	benchStressUpdateMemberSettings(b, test.StressModePostgres)
}

func setupMemberStressEnv(b *testing.B, mode string) (*test.RealBenchEnv, context.Context, *test.StressDataset) {
	b.Helper()
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	if mode == test.StressModePostgres {
		require.NoError(b, env.CleanMongo(ctx))
	}
	return env, ctx, ds
}

func seedPendingRequests(b *testing.B, ctx context.Context, env *test.RealBenchEnv, ds *test.StressDataset, mode string) {
	b.Helper()
	if len(ds.MegaRequests) == 0 {
		return
	}
	for _, rm := range ds.MegaRequests {
		_, err := env.Postgres.ExecContext(ctx,
			`INSERT INTO auth.users (id, username, email, password_hash, first_name, last_name, bio, grade, trust_score, created_at, updated_at)
			 VALUES ($1, $2, $3, '$2a$10$benchhashplaceholder', 'Pending', 'User', '', 0, 0.50, $4, $4)
			 ON CONFLICT (id) DO NOTHING`,
			rm.UserID, fmt.Sprintf("req_%d", rm.UserID), fmt.Sprintf("req_%d@numan.bench.local", rm.UserID), ds.NowMs,
		)
		require.NoError(b, err)

		settingsJSON, _ := json.Marshal(rm.Settings)
		_, err = env.Postgres.ExecContext(ctx,
			`INSERT INTO messaging.members (id, conversation_id, user_id, role, settings, joined_at, unread_count, created_at, updated_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			 ON CONFLICT (conversation_id, user_id) DO NOTHING`,
			rm.ID, rm.ConversationID, rm.UserID, rm.Role, string(settingsJSON), rm.JoinedAt, rm.UnreadCount, rm.CreatedAt, rm.UpdatedAt,
		)
		require.NoError(b, err)
	}
	if mode == test.StressModeMongo {
		docs := make([]any, 0, len(ds.MegaRequests))
		for _, rm := range ds.MegaRequests {
			docs = append(docs, bson.D{
				{Key: "id", Value: rm.ID},
				{Key: "conversation_id", Value: rm.ConversationID},
				{Key: "user_id", Value: rm.UserID},
				{Key: "role", Value: rm.Role},
				{Key: "joined_at", Value: rm.JoinedAt},
				{Key: "unread_count", Value: rm.UnreadCount},
				{Key: "created_at", Value: rm.CreatedAt},
				{Key: "updated_at", Value: rm.UpdatedAt},
			})
		}
		_, err := env.MongoDB.Collection("messaging.members").InsertMany(ctx, docs)
		require.NoError(b, err)
	}
}

func benchStressAcceptCommunityReq(b *testing.B, mode string) {
	gin.SetMode(gin.TestMode)
	require.NoError(b, pkg.InitSnowflake(1))
	env, ctx, ds := setupMemberStressEnv(b, mode)
	owner := ds.MegaMembers[0]
	pending := ds.MegaRequests[0]
	seedPendingRequests(b, ctx, env, ds, mode)

	r := gin.New()
	r.POST("/conversation/community/members/requests/accept", func(c *gin.Context) {
		c.Set("userID", owner.UserID)
		member_handlers.AcceptCommunityRequestHandler(c)
	})
	payload := []byte(fmt.Sprintf(`{"conversation_id":%d,"target_user_id":%d}`, ds.MegaConvID, pending.UserID))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			_ = object_cache_service.SetMemberInObjectCache(ctx, pending)
			_ = redis.UsersLite.SetObject(ctx, pending.UserID, lite_models.UserLiteRequest{ID: pending.UserID, Username: "pending_user"})
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, func() {
				_ = object_cache_service.SetConversationInObjectCache(ctx, ds.Conversations[0])
			})
		}
		doMemberBenchReq(b, r, http.MethodPost, "/conversation/community/members/requests/accept", payload)
	}
	// Drain async system-message goroutines spawned by AcceptCommunityRequest before the next benchmark truncates Postgres.
	b.StopTimer()
	time.Sleep(200 * time.Millisecond)
}

func benchStressBanMember(b *testing.B, mode string) {
	gin.SetMode(gin.TestMode)
	require.NoError(b, pkg.InitSnowflake(1))
	_, ctx, ds := setupMemberStressEnv(b, mode)
	owner := ds.MegaMembers[0]
	target := ds.MegaMembers[10] // Normal member

	r := gin.New()
	r.DELETE("/group/user/ban/set", func(c *gin.Context) {
		c.Set("userID", owner.UserID)
		member_handlers.BanMemberHandler(c)
	})
	payload := []byte(fmt.Sprintf(`{"conversation_id":%d,"target_user_id":%d}`, ds.MegaConvID, target.UserID))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			_ = object_cache_service.SetMemberInObjectCache(ctx, target)
			_ = redis.ConvParticipants.SAdd(ctx, target.ConversationID, target.UserID)
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, nil)
		}
		doMemberBenchReq(b, r, http.MethodDelete, "/group/user/ban/set", payload)
	}
	b.StopTimer()
	time.Sleep(100 * time.Millisecond)
}

func benchStressDemoteMember(b *testing.B, mode string) {
	gin.SetMode(gin.TestMode)
	require.NoError(b, pkg.InitSnowflake(1))
	env, ctx, ds := setupMemberStressEnv(b, mode)
	owner := ds.MegaMembers[0]
	admin := ds.MegaMembers[1] // Admin member

	r := gin.New()
	r.DELETE("/group/promote/delete", func(c *gin.Context) {
		c.Set("userID", owner.UserID)
		member_handlers.DemoteMemberHandler(c)
	})
	payload := []byte(fmt.Sprintf(`{"conversation_id":%d,"target_user_id":%d}`, ds.MegaConvID, admin.UserID))

	restore := func() {
		_, _ = env.Postgres.ExecContext(ctx, `UPDATE messaging.members SET role = $1 WHERE id = $2`, admin.Role, admin.ID)
		_, _ = env.MongoDB.Collection("messaging.members").UpdateOne(ctx, bson.M{"id": admin.ID}, bson.M{"$set": bson.M{"role": admin.Role}})
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			_ = object_cache_service.SetMemberInObjectCache(ctx, admin)
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, restore)
		}
		doMemberBenchReq(b, r, http.MethodDelete, "/group/promote/delete", payload)
	}
	b.StopTimer()
	time.Sleep(150 * time.Millisecond)
}

func benchStressGetBannedMembers(b *testing.B, mode string) {
	gin.SetMode(gin.TestMode)
	_, ctx, ds := setupMemberStressEnv(b, mode)
	owner := ds.MegaMembers[0]

	if mode == test.StressModeRedis {
		for _, bm := range ds.MegaBanned {
			require.NoError(b, redis.UsersLite.SetObject(ctx, bm.UserID, lite_models.UserLiteRequest{ID: bm.UserID, Username: fmt.Sprintf("banned_%d", bm.UserID)}))
		}
	}

	r := gin.New()
	r.POST("/group/user/ban/get", func(c *gin.Context) {
		c.Set("userID", owner.UserID)
		member_handlers.GetBannedMembersHandler(c)
	})
	payload := []byte(fmt.Sprintf(`{"conversation_id":%d,"limit":%d,"offset":0}`, ds.MegaConvID, len(ds.MegaBanned)))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doMemberBenchReq(b, r, http.MethodPost, "/group/user/ban/get", payload)
	}
}

func benchStressGetCommunityReqs(b *testing.B, mode string) {
	gin.SetMode(gin.TestMode)
	env, ctx, ds := setupMemberStressEnv(b, mode)
	owner := ds.MegaMembers[0]
	seedPendingRequests(b, ctx, env, ds, mode)

	if mode == test.StressModeRedis {
		for _, rm := range ds.MegaRequests {
			require.NoError(b, redis.UsersLite.SetObject(ctx, rm.UserID, lite_models.UserLiteRequest{ID: rm.UserID, Username: fmt.Sprintf("req_%d", rm.UserID)}))
		}
	}

	r := gin.New()
	r.POST("/conversation/community/members/requests/get", func(c *gin.Context) {
		c.Set("userID", owner.UserID)
		member_handlers.GetCommunityRequestsHandler(c)
	})
	payload := []byte(fmt.Sprintf(`{"conversation_id":%d,"limit":%d,"offset":0}`, ds.MegaConvID, stressMemberLimit))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doMemberBenchReq(b, r, http.MethodPost, "/conversation/community/members/requests/get", payload)
	}
}

func benchStressGetConversationMembers(b *testing.B, mode string) {
	gin.SetMode(gin.TestMode)
	_, _, ds := setupMemberStressEnv(b, mode)
	owner := ds.MegaMembers[0]

	r := gin.New()
	r.POST("/conversation/members/get", func(c *gin.Context) {
		c.Set("userID", owner.UserID)
		member_handlers.GetConversationMembersHandler(c)
	})
	payload := []byte(fmt.Sprintf(`{"conversation_id":%d,"limit":%d,"offset":0}`, ds.MegaConvID, stressMemberLimit))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doMemberBenchReq(b, r, http.MethodPost, "/conversation/members/get", payload)
	}
}

func benchStressGetMutedMembers(b *testing.B, mode string) {
	gin.SetMode(gin.TestMode)
	_, ctx, ds := setupMemberStressEnv(b, mode)
	owner := ds.MegaMembers[0]

	if mode == test.StressModeRedis {
		for _, mm := range ds.MegaMuted {
			require.NoError(b, redis.UsersLite.SetObject(ctx, mm.UserID, lite_models.UserLiteRequest{ID: mm.UserID, Username: fmt.Sprintf("muted_%d", mm.UserID)}))
		}
	}

	r := gin.New()
	r.POST("/conversations/members/muted", func(c *gin.Context) {
		c.Set("userID", owner.UserID)
		member_handlers.GetMutedMembersHandler(c)
	})
	payload := []byte(fmt.Sprintf(`{"conversation_id":%d,"limit":%d,"offset":0}`, ds.MegaConvID, len(ds.MegaMuted)))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doMemberBenchReq(b, r, http.MethodPost, "/conversations/members/muted", payload)
	}
}

func benchStressMuteMember(b *testing.B, mode string) {
	gin.SetMode(gin.TestMode)
	require.NoError(b, pkg.InitSnowflake(1))
	_, _, ds := setupMemberStressEnv(b, mode)
	owner := ds.MegaMembers[0]
	target := ds.MegaMembers[12]

	r := gin.New()
	r.POST("/conversations/members/mute", func(c *gin.Context) {
		c.Set("userID", owner.UserID)
		member_handlers.MuteMemberHandler(c)
	})
	payload, _ := json.Marshal(member_models.MuteMemberInput{
		ConversationID:  ds.MegaConvID,
		TargetUserID:    target.UserID,
		RestrictedUntil: domain.NowMillis() + int64(time.Hour/time.Millisecond),
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doMemberBenchReq(b, r, http.MethodPost, "/conversations/members/mute", payload)
	}
	// Drain async system-message goroutines spawned by MuteMember before b.Cleanup resets PostgresDB.
	b.StopTimer()
	time.Sleep(100 * time.Millisecond)
}

func benchStressPromoteMember(b *testing.B, mode string) {
	gin.SetMode(gin.TestMode)
	require.NoError(b, pkg.InitSnowflake(1))
	_, ctx, ds := setupMemberStressEnv(b, mode)
	owner := ds.MegaMembers[0]
	target := ds.MegaMembers[15] // Normal member

	r := gin.New()
	r.POST("/group/promote/set", func(c *gin.Context) {
		c.Set("userID", owner.UserID)
		member_handlers.PromoteMemberHandler(c)
	})
	payload := []byte(fmt.Sprintf(`{"conversation_id":%d,"target_user_id":%d}`, ds.MegaConvID, target.UserID))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			_ = object_cache_service.SetMemberInObjectCache(ctx, target)
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, nil)
		}
		doMemberBenchReq(b, r, http.MethodPost, "/group/promote/set", payload)
	}
}

func benchStressRefuseCommunityReq(b *testing.B, mode string) {
	gin.SetMode(gin.TestMode)
	env, ctx, ds := setupMemberStressEnv(b, mode)
	owner := ds.MegaMembers[0]
	pending := ds.MegaRequests[0]
	seedPendingRequests(b, ctx, env, ds, mode)

	r := gin.New()
	r.POST("/conversation/community/members/requests/refusal", func(c *gin.Context) {
		c.Set("userID", owner.UserID)
		member_handlers.RefuseCommunityRequestHandler(c)
	})
	payload := []byte(fmt.Sprintf(`{"conversation_id":%d,"target_user_id":%d}`, ds.MegaConvID, pending.UserID))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			_ = object_cache_service.SetMemberInObjectCache(ctx, pending)
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, nil)
		}
		doMemberBenchReq(b, r, http.MethodPost, "/conversation/community/members/requests/refusal", payload)
	}
}

func benchStressUnbanMembers(b *testing.B, mode string) {
	gin.SetMode(gin.TestMode)
	_, ctx, ds := setupMemberStressEnv(b, mode)
	owner := ds.MegaMembers[0]
	banned := ds.MegaBanned[0]

	r := gin.New()
	r.POST("/group/user/ban/delete", func(c *gin.Context) {
		c.Set("userID", owner.UserID)
		member_handlers.UnbanMembersHandler(c)
	})
	payload := []byte(fmt.Sprintf(`{"conversation_id":%d,"target_user_ids":[%d]}`, ds.MegaConvID, banned.UserID))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			_ = object_cache_service.SetMemberInObjectCache(ctx, banned)
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, nil)
		}
		doMemberBenchReq(b, r, http.MethodPost, "/group/user/ban/delete", payload)
	}
}

func benchStressUpdateMemberSettings(b *testing.B, mode string) {
	gin.SetMode(gin.TestMode)
	_, _, ds := setupMemberStressEnv(b, mode)
	target := ds.MegaMembers[10]

	r := gin.New()
	r.PATCH("/conversation/settings", func(c *gin.Context) {
		c.Set("userID", target.UserID)
		member_handlers.UpdateMemberSettingsHandler(c)
	})
	payload := []byte(fmt.Sprintf(`{"conversation_id":%d,"is_muted":1,"media_auto_download":true}`, ds.MegaConvID))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doMemberBenchReq(b, r, http.MethodPatch, "/conversation/settings", payload)
	}
}
