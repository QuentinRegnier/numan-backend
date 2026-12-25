package conversation_handlers_benchmark_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/conversation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const (
	stressConvLimit     = 50
	stressConvBatchSize = 20
)

func stressConversationBenchmarks() []test.StressBenchEntry {
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressAddMember_Redis", Route: "POST /group/user/set", Mode: test.StressModeRedis, Volume: "500 members", Fn: BenchmarkStressAddMember_Redis},
		{Name: "BenchmarkStressAddMember_Mongo", Route: "POST /group/user/set", Mode: test.StressModeMongo, Volume: "500 members", Fn: BenchmarkStressAddMember_Mongo},
		{Name: "BenchmarkStressAddMember_Postgres", Route: "POST /group/user/set", Mode: test.StressModePostgres, Volume: "500 members", Fn: BenchmarkStressAddMember_Postgres},

		{Name: "BenchmarkStressCreateCommunity_Redis", Route: "POST /conversation/community/set", Mode: test.StressModeRedis, Volume: "500 users", Fn: BenchmarkStressCreateCommunity_Redis},
		{Name: "BenchmarkStressCreateCommunity_Mongo", Route: "POST /conversation/community/set", Mode: test.StressModeMongo, Volume: "500 users", Fn: BenchmarkStressCreateCommunity_Mongo},
		{Name: "BenchmarkStressCreateCommunity_Postgres", Route: "POST /conversation/community/set", Mode: test.StressModePostgres, Volume: "500 users", Fn: BenchmarkStressCreateCommunity_Postgres},

		{Name: "BenchmarkStressCreateConversation_Redis", Route: "POST /conversation/set", Mode: test.StressModeRedis, Volume: "500 users", Fn: BenchmarkStressCreateConversation_Redis},
		{Name: "BenchmarkStressCreateConversation_Mongo", Route: "POST /conversation/set", Mode: test.StressModeMongo, Volume: "500 users", Fn: BenchmarkStressCreateConversation_Mongo},
		{Name: "BenchmarkStressCreateConversation_Postgres", Route: "POST /conversation/set", Mode: test.StressModePostgres, Volume: "500 users", Fn: BenchmarkStressCreateConversation_Postgres},

		{Name: "BenchmarkStressGetConversations_Redis", Route: "POST /conversation/get", Mode: test.StressModeRedis, Volume: "120 convs", Fn: BenchmarkStressGetConversations_Redis},
		{Name: "BenchmarkStressGetConversations_Mongo", Route: "POST /conversation/get", Mode: test.StressModeMongo, Volume: "120 convs", Fn: BenchmarkStressGetConversations_Mongo},
		{Name: "BenchmarkStressGetConversations_Postgres", Route: "POST /conversation/get", Mode: test.StressModePostgres, Volume: "120 convs", Fn: BenchmarkStressGetConversations_Postgres},

		{Name: "BenchmarkStressGetUserConvs_Redis", Route: "POST /conversation/user/get", Mode: test.StressModeRedis, Volume: "120 convs", Fn: BenchmarkStressGetUserConvs_Redis},
		{Name: "BenchmarkStressGetUserConvs_Mongo", Route: "POST /conversation/user/get", Mode: test.StressModeMongo, Volume: "120 convs", Fn: BenchmarkStressGetUserConvs_Mongo},
		{Name: "BenchmarkStressGetUserConvs_Postgres", Route: "POST /conversation/user/get", Mode: test.StressModePostgres, Volume: "120 convs", Fn: BenchmarkStressGetUserConvs_Postgres},

		{Name: "BenchmarkStressGetWatermarks_Redis", Route: "POST /conversation/watermarks/get", Mode: test.StressModeRedis, Volume: "500 members", Fn: BenchmarkStressGetWatermarks_Redis},
		{Name: "BenchmarkStressGetWatermarks_Mongo", Route: "POST /conversation/watermarks/get", Mode: test.StressModeMongo, Volume: "500 members", Fn: BenchmarkStressGetWatermarks_Mongo},
		{Name: "BenchmarkStressGetWatermarks_Postgres", Route: "POST /conversation/watermarks/get", Mode: test.StressModePostgres, Volume: "500 members", Fn: BenchmarkStressGetWatermarks_Postgres},

		{Name: "BenchmarkStressJoinGroup_Redis", Route: "POST /group/join", Mode: test.StressModeRedis, Volume: "500 members", Fn: BenchmarkStressJoinGroup_Redis},
		{Name: "BenchmarkStressJoinGroup_Mongo", Route: "POST /group/join", Mode: test.StressModeMongo, Volume: "500 members", Fn: BenchmarkStressJoinGroup_Mongo},
		{Name: "BenchmarkStressJoinGroup_Postgres", Route: "POST /group/join", Mode: test.StressModePostgres, Volume: "500 members", Fn: BenchmarkStressJoinGroup_Postgres},

		{Name: "BenchmarkStressLeaveConversation_Redis", Route: "DELETE /conversation/delete", Mode: test.StressModeRedis, Volume: "500 members", Fn: BenchmarkStressLeaveConversation_Redis},
		{Name: "BenchmarkStressLeaveConversation_Mongo", Route: "DELETE /conversation/delete", Mode: test.StressModeMongo, Volume: "500 members", Fn: BenchmarkStressLeaveConversation_Mongo},
		{Name: "BenchmarkStressLeaveConversation_Postgres", Route: "DELETE /conversation/delete", Mode: test.StressModePostgres, Volume: "500 members", Fn: BenchmarkStressLeaveConversation_Postgres},

		{Name: "BenchmarkStressPinConversation_Redis", Route: "POST /conversation/pin", Mode: test.StressModeRedis, Volume: "120 convs", Fn: BenchmarkStressPinConversation_Redis},
		{Name: "BenchmarkStressPinConversation_Mongo", Route: "POST /conversation/pin", Mode: test.StressModeMongo, Volume: "120 convs", Fn: BenchmarkStressPinConversation_Mongo},
		{Name: "BenchmarkStressPinConversation_Postgres", Route: "POST /conversation/pin", Mode: test.StressModePostgres, Volume: "120 convs", Fn: BenchmarkStressPinConversation_Postgres},

		{Name: "BenchmarkStressSuggestContacts_Redis", Route: "POST /conversation/suggest", Mode: test.StressModeRedis, Volume: "500 users", Fn: BenchmarkStressSuggestContacts_Redis},
		{Name: "BenchmarkStressSuggestContacts_Mongo", Route: "POST /conversation/suggest", Mode: test.StressModeMongo, Volume: "500 users", Fn: BenchmarkStressSuggestContacts_Mongo},
		{Name: "BenchmarkStressSuggestContacts_Postgres", Route: "POST /conversation/suggest", Mode: test.StressModePostgres, Volume: "500 users", Fn: BenchmarkStressSuggestContacts_Postgres},

		{Name: "BenchmarkStressUnpinConversation_Redis", Route: "DELETE /conversation/unpin", Mode: test.StressModeRedis, Volume: "120 convs", Fn: BenchmarkStressUnpinConversation_Redis},
		{Name: "BenchmarkStressUnpinConversation_Mongo", Route: "DELETE /conversation/unpin", Mode: test.StressModeMongo, Volume: "120 convs", Fn: BenchmarkStressUnpinConversation_Mongo},
		{Name: "BenchmarkStressUnpinConversation_Postgres", Route: "DELETE /conversation/unpin", Mode: test.StressModePostgres, Volume: "120 convs", Fn: BenchmarkStressUnpinConversation_Postgres},

		{Name: "BenchmarkStressUpdateConversation_Redis", Route: "PUT /conversation/update", Mode: test.StressModeRedis, Volume: "120 convs", Fn: BenchmarkStressUpdateConversation_Redis},
		{Name: "BenchmarkStressUpdateConversation_Mongo", Route: "PUT /conversation/update", Mode: test.StressModeMongo, Volume: "120 convs", Fn: BenchmarkStressUpdateConversation_Mongo},
		{Name: "BenchmarkStressUpdateConversation_Postgres", Route: "PUT /conversation/update", Mode: test.StressModePostgres, Volume: "120 convs", Fn: BenchmarkStressUpdateConversation_Postgres},
	}
}

func BenchmarkStressAddMember_Redis(b *testing.B) { benchStressAddMember(b, test.StressModeRedis) }
func BenchmarkStressAddMember_Mongo(b *testing.B) { benchStressAddMember(b, test.StressModeMongo) }
func BenchmarkStressAddMember_Postgres(b *testing.B) {
	benchStressAddMember(b, test.StressModePostgres)
}
func BenchmarkStressCreateCommunity_Redis(b *testing.B) {
	benchStressCreateCommunity(b, test.StressModeRedis)
}
func BenchmarkStressCreateCommunity_Mongo(b *testing.B) {
	benchStressCreateCommunity(b, test.StressModeMongo)
}
func BenchmarkStressCreateCommunity_Postgres(b *testing.B) {
	benchStressCreateCommunity(b, test.StressModePostgres)
}
func BenchmarkStressCreateConversation_Redis(b *testing.B) {
	benchStressCreateConversation(b, test.StressModeRedis)
}
func BenchmarkStressCreateConversation_Mongo(b *testing.B) {
	benchStressCreateConversation(b, test.StressModeMongo)
}
func BenchmarkStressCreateConversation_Postgres(b *testing.B) {
	benchStressCreateConversation(b, test.StressModePostgres)
}
func BenchmarkStressGetConversations_Redis(b *testing.B) {
	benchStressGetConversationsBatch(b, test.StressModeRedis)
}
func BenchmarkStressGetConversations_Mongo(b *testing.B) {
	benchStressGetConversationsBatch(b, test.StressModeMongo)
}
func BenchmarkStressGetConversations_Postgres(b *testing.B) {
	benchStressGetConversationsBatch(b, test.StressModePostgres)
}
func BenchmarkStressGetUserConvs_Redis(b *testing.B) {
	benchStressGetUserConvs(b, test.StressModeRedis)
}
func BenchmarkStressGetUserConvs_Mongo(b *testing.B) {
	benchStressGetUserConvs(b, test.StressModeMongo)
}
func BenchmarkStressGetUserConvs_Postgres(b *testing.B) {
	benchStressGetUserConvs(b, test.StressModePostgres)
}
func BenchmarkStressGetWatermarks_Redis(b *testing.B) {
	benchStressGetWatermarks(b, test.StressModeRedis)
}
func BenchmarkStressGetWatermarks_Mongo(b *testing.B) {
	benchStressGetWatermarks(b, test.StressModeMongo)
}
func BenchmarkStressGetWatermarks_Postgres(b *testing.B) {
	benchStressGetWatermarks(b, test.StressModePostgres)
}
func BenchmarkStressJoinGroup_Redis(b *testing.B) { benchStressJoinGroup(b, test.StressModeRedis) }
func BenchmarkStressJoinGroup_Mongo(b *testing.B) { benchStressJoinGroup(b, test.StressModeMongo) }
func BenchmarkStressJoinGroup_Postgres(b *testing.B) {
	benchStressJoinGroup(b, test.StressModePostgres)
}
func BenchmarkStressLeaveConversation_Redis(b *testing.B) {
	benchStressLeaveConversation(b, test.StressModeRedis)
}
func BenchmarkStressLeaveConversation_Mongo(b *testing.B) {
	benchStressLeaveConversation(b, test.StressModeMongo)
}
func BenchmarkStressLeaveConversation_Postgres(b *testing.B) {
	benchStressLeaveConversation(b, test.StressModePostgres)
}
func BenchmarkStressPinConversation_Redis(b *testing.B) {
	benchStressPinConversation(b, test.StressModeRedis)
}
func BenchmarkStressPinConversation_Mongo(b *testing.B) {
	benchStressPinConversation(b, test.StressModeMongo)
}
func BenchmarkStressPinConversation_Postgres(b *testing.B) {
	benchStressPinConversation(b, test.StressModePostgres)
}
func BenchmarkStressSuggestContacts_Redis(b *testing.B) {
	benchStressSuggestContacts(b, test.StressModeRedis)
}
func BenchmarkStressSuggestContacts_Mongo(b *testing.B) {
	benchStressSuggestContacts(b, test.StressModeMongo)
}
func BenchmarkStressSuggestContacts_Postgres(b *testing.B) {
	benchStressSuggestContacts(b, test.StressModePostgres)
}
func BenchmarkStressUnpinConversation_Redis(b *testing.B) {
	benchStressUnpinConversation(b, test.StressModeRedis)
}
func BenchmarkStressUnpinConversation_Mongo(b *testing.B) {
	benchStressUnpinConversation(b, test.StressModeMongo)
}
func BenchmarkStressUnpinConversation_Postgres(b *testing.B) {
	benchStressUnpinConversation(b, test.StressModePostgres)
}
func BenchmarkStressUpdateConversation_Redis(b *testing.B) {
	benchStressUpdateConversation(b, test.StressModeRedis)
}
func BenchmarkStressUpdateConversation_Mongo(b *testing.B) {
	benchStressUpdateConversation(b, test.StressModeMongo)
}
func BenchmarkStressUpdateConversation_Postgres(b *testing.B) {
	benchStressUpdateConversation(b, test.StressModePostgres)
}

func setupConvStressEnv(b *testing.B, mode string) (*test.RealBenchEnv, context.Context, *test.StressDataset) {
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

func benchStressAddMember(b *testing.B, mode string) {
	gin.SetMode(gin.TestMode)
	require.NoError(b, pkg.InitSnowflake(1))
	_, ctx, ds := setupConvStressEnv(b, mode)
	newMemberID := int64(990002)

	seedUsers := func() {
		_ = object_cache_service.SetConversationInObjectCache(ctx, ds.Conversations[0])
		_ = redis.UsersLite.SetObject(ctx, newMemberID, lite_models.UserLiteRequest{ID: newMemberID, Username: "stress_new_member", TrustScore: 0.90})
	}
	if mode == test.StressModeRedis {
		seedUsers()
	}

	r := gin.New()
	r.POST("/group/user/set", func(c *gin.Context) {
		c.Set("userID", ds.PrimaryUserID)
		conversation_handlers.AddMemberHandler(c)
	})
	payload, _ := json.Marshal(conversation_models.AddMemberInput{
		ConversationID: ds.MegaConvID,
		ParticipantIDs: []int64{newMemberID},
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, seedUsers)
		doConvBenchReq(b, r, http.MethodPost, "/group/user/set", payload)
	}
}

func benchStressCreateCommunity(b *testing.B, mode string) {
	gin.SetMode(gin.TestMode)
	require.NoError(b, pkg.InitSnowflake(1))
	_, ctx, ds := setupConvStressEnv(b, mode)
	modUser := ds.Users[2].Lite    // moderator
	ownerUser := ds.Users[10].Lite // target owner

	seedPrereqs := func() {
		_ = redis.UsersLite.SetObject(ctx, modUser.ID, modUser)
		_ = redis.UsersLite.SetObject(ctx, ownerUser.ID, ownerUser)
	}

	r := gin.New()
	r.POST("/conversation/community/set", func(c *gin.Context) {
		c.Set("userID", modUser.ID)
		conversation_handlers.CreateCommunityHandler(c)
	})
	payload, _ := json.Marshal(conversation_models.CreateCommunityInput{
		Title:   "Stress Community Go 1.25",
		Lang:    "fr",
		OwnerID: ownerUser.ID,
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, seedPrereqs)
		doConvBenchReq(b, r, http.MethodPost, "/conversation/community/set", payload)
	}
}

func benchStressCreateConversation(b *testing.B, mode string) {
	gin.SetMode(gin.TestMode)
	require.NoError(b, pkg.InitSnowflake(1))
	_, ctx, ds := setupConvStressEnv(b, mode)

	participantIDs := make([]int64, 0, 10)
	for i := 1; i <= 10; i++ {
		participantIDs = append(participantIDs, ds.Users[i].Lite.ID)
	}
	seedPrereqs := func() {
		_ = redis.UsersLite.SetObject(ctx, ds.Users[0].Lite.ID, ds.Users[0].Lite)
		for i := 1; i <= 10; i++ {
			_ = redis.UsersLite.SetObject(ctx, ds.Users[i].Lite.ID, ds.Users[i].Lite)
		}
	}

	r := gin.New()
	r.POST("/conversation/set", func(c *gin.Context) {
		c.Set("userID", ds.PrimaryUserID)
		conversation_handlers.CreateConversationHandler(c)
	})
	payload, _ := json.Marshal(conversation_models.CreateConversationInput{
		Type:           variables.ConversationTypeGroup,
		Title:          "Stress Group 10 Members",
		ParticipantIDs: participantIDs,
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, seedPrereqs)
		doConvBenchReq(b, r, http.MethodPost, "/conversation/set", payload)
	}
}

func benchStressGetUserConvs(b *testing.B, mode string) {
	gin.SetMode(gin.TestMode)
	_, ctx, ds := setupConvStressEnv(b, mode)

	limit := min(stressConvLimit, len(ds.Conversations))
	if mode == test.StressModeRedis {
		for _, c := range ds.Conversations {
			mem := member_models.MemberPayload{
				ID: c.ID*10 + 1, ConversationID: c.ID, UserID: ds.PrimaryUserID, Role: variables.MemberRoleOwner,
				Settings: member_models.DefaultMemberSettings(c.Type), JoinedAt: c.CreatedAt, CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt,
			}
			require.NoError(b, object_cache_service.SetMemberInObjectCache(ctx, mem))
		}
	}

	r := gin.New()
	r.POST("/conversation/user/get", func(c *gin.Context) {
		c.Set("userID", ds.PrimaryUserID)
		conversation_handlers.GetUserConversationsHandler(c)
	})
	payload := []byte(fmt.Sprintf(`{"limit":%d,"offset":0}`, limit))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doConvBenchReq(b, r, http.MethodPost, "/conversation/user/get", payload)
	}
}

func benchStressGetConversationsBatch(b *testing.B, mode string) {
	gin.SetMode(gin.TestMode)
	_, ctx, ds := setupConvStressEnv(b, mode)

	batchSize := min(stressConvBatchSize, len(ds.Conversations))
	idStrs := make([]string, 0, batchSize)
	for i := 0; i < batchSize; i++ {
		c := ds.Conversations[i]
		idStrs = append(idStrs, strconv.FormatInt(c.ID, 10))
		if mode == test.StressModeRedis {
			mem := member_models.MemberPayload{
				ID: c.ID*10 + 1, ConversationID: c.ID, UserID: ds.PrimaryUserID, Role: variables.MemberRoleOwner,
				Settings: member_models.DefaultMemberSettings(c.Type), JoinedAt: c.CreatedAt, CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt,
			}
			require.NoError(b, object_cache_service.SetMemberInObjectCache(ctx, mem))
		}
	}
	payload := []byte(fmt.Sprintf(`{"conversation_ids":[%s]}`, strings.Join(idStrs, ",")))

	r := gin.New()
	r.POST("/conversation/get", func(c *gin.Context) {
		c.Set("userID", ds.PrimaryUserID)
		conversation_handlers.GetConversationsHandler(c)
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doConvBenchReq(b, r, http.MethodPost, "/conversation/get", payload)
	}
}

func benchStressGetWatermarks(b *testing.B, mode string) {
	gin.SetMode(gin.TestMode)
	_, _, ds := setupConvStressEnv(b, mode)

	r := gin.New()
	r.POST("/conversation/watermarks/get", func(c *gin.Context) {
		c.Set("userID", ds.PrimaryUserID)
		conversation_handlers.GetWatermarksHandler(c)
	})
	payload, _ := json.Marshal(conversation_models.GetWatermarksInput{ConversationID: ds.MegaConvID})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doConvBenchReq(b, r, http.MethodPost, "/conversation/watermarks/get", payload)
	}
}

func benchStressJoinGroup(b *testing.B, mode string) {
	gin.SetMode(gin.TestMode)
	require.NoError(b, pkg.InitSnowflake(1))
	_, ctx, ds := setupConvStressEnv(b, mode)

	var currentUID int64
	r := gin.New()
	r.POST("/group/join", func(c *gin.Context) {
		c.Set("userID", currentUID)
		conversation_handlers.JoinGroupHandler(c)
	})
	payload, _ := json.Marshal(conversation_models.JoinGroupInput{
		ConversationID: ds.MegaConvID,
		Internal:       true,
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		currentUID = int64(980000 + i)
		seedJoiner := func() {
			_ = redis.UsersLite.SetObject(ctx, currentUID, lite_models.UserLiteRequest{ID: currentUID, Username: fmt.Sprintf("joiner_%d", currentUID), TrustScore: 0.90})
		}
		if mode == test.StressModeRedis {
			seedJoiner()
		}
		b.StartTimer()
		test.ResetL1ForFallback(b, mode, seedJoiner)
		doConvBenchReq(b, r, http.MethodPost, "/group/join", payload)
	}
	// Drain async system-message goroutines spawned by JoinGroup before b.Cleanup resets PostgresDB.
	b.StopTimer()
	time.Sleep(100 * time.Millisecond)
}

func benchStressLeaveConversation(b *testing.B, mode string) {
	gin.SetMode(gin.TestMode)
	require.NoError(b, pkg.InitSnowflake(1))
	_, ctx, ds := setupConvStressEnv(b, mode)
	leaver := ds.MegaMembers[10] // Normal member

	r := gin.New()
	r.DELETE("/conversation/delete", func(c *gin.Context) {
		c.Set("userID", leaver.UserID)
		conversation_handlers.LeaveConversationHandler(c)
	})
	payload, _ := json.Marshal(conversation_models.LeaveConversationInput{ConversationID: ds.MegaConvID})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			_ = object_cache_service.SetMemberInObjectCache(ctx, leaver)
			_ = redis.ConvParticipants.SAdd(ctx, leaver.ConversationID, leaver.UserID)
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, func() {
				_ = object_cache_service.SetConversationInObjectCache(ctx, ds.Conversations[0])
			})
		}
		doConvBenchReq(b, r, http.MethodDelete, "/conversation/delete", payload)
	}
}

func benchStressPinConversation(b *testing.B, mode string) {
	gin.SetMode(gin.TestMode)
	_, _, ds := setupConvStressEnv(b, mode)

	r := gin.New()
	r.POST("/conversation/pin", func(c *gin.Context) {
		c.Set("userID", ds.PrimaryUserID)
		conversation_handlers.PinConversationHandler(c)
	})
	r.DELETE("/conversation/unpin", func(c *gin.Context) {
		c.Set("userID", ds.PrimaryUserID)
		conversation_handlers.UnpinConversationHandler(c)
	})
	pinPayload, _ := json.Marshal(conversation_models.PinConversationInput{ConversationID: ds.MegaConvID})
	unpinPayload, _ := json.Marshal(conversation_models.UnpinConversationInput{ConversationID: ds.MegaConvID})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			doConvBenchReq(b, r, http.MethodDelete, "/conversation/unpin", unpinPayload)
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, nil)
		}
		doConvBenchReq(b, r, http.MethodPost, "/conversation/pin", pinPayload)
	}
}

func benchStressUnpinConversation(b *testing.B, mode string) {
	gin.SetMode(gin.TestMode)
	_, _, ds := setupConvStressEnv(b, mode)

	r := gin.New()
	r.POST("/conversation/pin", func(c *gin.Context) {
		c.Set("userID", ds.PrimaryUserID)
		conversation_handlers.PinConversationHandler(c)
	})
	r.DELETE("/conversation/unpin", func(c *gin.Context) {
		c.Set("userID", ds.PrimaryUserID)
		conversation_handlers.UnpinConversationHandler(c)
	})
	pinPayload, _ := json.Marshal(conversation_models.PinConversationInput{ConversationID: ds.MegaConvID})
	unpinPayload, _ := json.Marshal(conversation_models.UnpinConversationInput{ConversationID: ds.MegaConvID})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			doConvBenchReq(b, r, http.MethodPost, "/conversation/pin", pinPayload)
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, nil)
		}
		doConvBenchReq(b, r, http.MethodDelete, "/conversation/unpin", unpinPayload)
	}
}

func benchStressSuggestContacts(b *testing.B, mode string) {
	gin.SetMode(gin.TestMode)
	_, _, ds := setupConvStressEnv(b, mode)

	r := gin.New()
	r.POST("/conversation/suggest", func(c *gin.Context) {
		c.Set("userID", ds.PrimaryUserID)
		conversation_handlers.SuggestContactsHandler(c)
	})
	payload, _ := json.Marshal(conversation_models.SuggestInput{Query: "user", Limit: 20})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doConvBenchReq(b, r, http.MethodPost, "/conversation/suggest", payload)
	}
}

func benchStressUpdateConversation(b *testing.B, mode string) {
	gin.SetMode(gin.TestMode)
	_, _, ds := setupConvStressEnv(b, mode)

	r := gin.New()
	r.PUT("/conversation/update", func(c *gin.Context) {
		c.Set("userID", ds.PrimaryUserID)
		conversation_handlers.UpdateConversationHandler(c)
	})
	payload, _ := json.Marshal(conversation_models.UpdateConversationInput{
		ConversationID: ds.MegaConvID,
		Title:          "Updated Stress Community Title",
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doConvBenchReq(b, r, http.MethodPut, "/conversation/update", payload)
	}
}
