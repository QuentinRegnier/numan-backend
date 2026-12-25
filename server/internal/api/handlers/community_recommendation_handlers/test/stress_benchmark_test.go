package community_recommendation_handlers_benchmark_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/community_recommendation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func stressCommunityRecoBenchmarks() []test.StressBenchEntry {
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressGetCommunityRecos_Redis", Route: "POST /communities/recommendations", Mode: test.StressModeRedis, Volume: "120c/250f", Fn: BenchmarkStressGetCommunityRecos_Redis},
		{Name: "BenchmarkStressGetCommunityRecos_Mongo", Route: "POST /communities/recommendations", Mode: test.StressModeMongo, Volume: "120c/250f", Fn: BenchmarkStressGetCommunityRecos_Mongo},
		{Name: "BenchmarkStressGetCommunityRecos_Postgres", Route: "POST /communities/recommendations", Mode: test.StressModePostgres, Volume: "120c/250f", Fn: BenchmarkStressGetCommunityRecos_Postgres},

		{Name: "BenchmarkStressPinCommunity_Redis", Route: "POST /admin/communities/pin", Mode: test.StressModeRedis, Volume: "120 convs", Fn: BenchmarkStressPinCommunity_Redis},
		{Name: "BenchmarkStressPinCommunity_Mongo", Route: "POST /admin/communities/pin", Mode: test.StressModeMongo, Volume: "120 convs", Fn: BenchmarkStressPinCommunity_Mongo},
		{Name: "BenchmarkStressPinCommunity_Postgres", Route: "POST /admin/communities/pin", Mode: test.StressModePostgres, Volume: "120 convs", Fn: BenchmarkStressPinCommunity_Postgres},

		{Name: "BenchmarkStressSetPartner_Redis", Route: "POST /admin/communities/partner", Mode: test.StressModeRedis, Volume: "120 convs", Fn: BenchmarkStressSetPartner_Redis},
		{Name: "BenchmarkStressSetPartner_Mongo", Route: "POST /admin/communities/partner", Mode: test.StressModeMongo, Volume: "120 convs", Fn: BenchmarkStressSetPartner_Mongo},
		{Name: "BenchmarkStressSetPartner_Postgres", Route: "POST /admin/communities/partner", Mode: test.StressModePostgres, Volume: "120 convs", Fn: BenchmarkStressSetPartner_Postgres},

		{Name: "BenchmarkStressUnpinCommunity_Redis", Route: "POST /admin/communities/unpin", Mode: test.StressModeRedis, Volume: "120 convs", Fn: BenchmarkStressUnpinCommunity_Redis},
		{Name: "BenchmarkStressUnpinCommunity_Mongo", Route: "POST /admin/communities/unpin", Mode: test.StressModeMongo, Volume: "120 convs", Fn: BenchmarkStressUnpinCommunity_Mongo},
		{Name: "BenchmarkStressUnpinCommunity_Postgres", Route: "POST /admin/communities/unpin", Mode: test.StressModePostgres, Volume: "120 convs", Fn: BenchmarkStressUnpinCommunity_Postgres},
	}
}

func BenchmarkStressGetCommunityRecos_Redis(b *testing.B) {
	runGetCommunityRecommendationsStress(b, test.StressModeRedis)
}
func BenchmarkStressGetCommunityRecos_Mongo(b *testing.B) {
	runGetCommunityRecommendationsStress(b, test.StressModeMongo)
}
func BenchmarkStressGetCommunityRecos_Postgres(b *testing.B) {
	runGetCommunityRecommendationsStress(b, test.StressModePostgres)
}
func BenchmarkStressPinCommunity_Redis(b *testing.B) {
	runAdminCommunityActionStress(b, test.StressModeRedis, "pin")
}
func BenchmarkStressPinCommunity_Mongo(b *testing.B) {
	runAdminCommunityActionStress(b, test.StressModeMongo, "pin")
}
func BenchmarkStressPinCommunity_Postgres(b *testing.B) {
	runAdminCommunityActionStress(b, test.StressModePostgres, "pin")
}
func BenchmarkStressSetPartner_Redis(b *testing.B) {
	runAdminCommunityActionStress(b, test.StressModeRedis, "partner")
}
func BenchmarkStressSetPartner_Mongo(b *testing.B) {
	runAdminCommunityActionStress(b, test.StressModeMongo, "partner")
}
func BenchmarkStressSetPartner_Postgres(b *testing.B) {
	runAdminCommunityActionStress(b, test.StressModePostgres, "partner")
}
func BenchmarkStressUnpinCommunity_Redis(b *testing.B) {
	runAdminCommunityActionStress(b, test.StressModeRedis, "unpin")
}
func BenchmarkStressUnpinCommunity_Mongo(b *testing.B) {
	runAdminCommunityActionStress(b, test.StressModeMongo, "unpin")
}
func BenchmarkStressUnpinCommunity_Postgres(b *testing.B) {
	runAdminCommunityActionStress(b, test.StressModePostgres, "unpin")
}

func seedCommunityRecoL1(b *testing.B, ctx context.Context, ds *test.StressDataset) {
	b.Helper()
	n := len(ds.Conversations)
	ranked := make([]cache_service.RankedCommunityEntry, 0, n)
	convMetas := make(map[int64]any, n)
	speedComms := make(map[int64]any, n)

	for i, c := range ds.Conversations {
		c.Type = variables.ConversationTypeCommunityPub
		c.IsPartner = i%10 == 0
		convMetas[c.ID] = service.ToConvLiteRequest(c)
		speedComms[c.ID] = lite_models.CommunityLiteRequest{
			ID:          c.ID,
			Name:        c.Title,
			Description: c.Description,
			MemberCount: 50 + i*7,
		}
		if i < 50 {
			require.NoError(b, object_cache_service.SetConversationInObjectCache(ctx, c))
		}
		ranked = append(ranked, cache_service.RankedCommunityEntry{
			ConversationID: c.ID,
			Score:          float64(n-i) * 1.35,
		})
	}
	require.NoError(b, redis.ConvMeta.SetMany(ctx, convMetas))
	require.NoError(b, redis.SpeedCommunity.SetMany(ctx, speedComms))
	require.NoError(b, cache_service.ReplaceRankedCommunitiesByLang(ctx, "fr", ranked))
	require.NoError(b, cache_service.ReplaceCommunityPinsByLang(ctx, "fr", map[int]int64{
		1:  ds.Conversations[10].ID,
		3:  ds.Conversations[20].ID,
		10: ds.Conversations[30].ID,
	}))

	inKey := fmt.Sprintf("in:%d:%d", variables.RelationStateFriend, ds.PrimaryUserID)
	outKey := fmt.Sprintf("out:%d:%d", variables.RelationStateFriend, ds.PrimaryUserID)
	for i, rel := range ds.Friends {
		friendID := rel.TargetID
		friendStr := strconv.FormatInt(friendID, 10)
		if i < len(ds.Friends)/2 {
			require.NoError(b, redis.SpeedRelationsIndex.ZAdd(ctx, inKey, float64(1000+i), friendStr))
		} else {
			require.NoError(b, redis.SpeedRelationsIndex.ZAdd(ctx, outKey, float64(1000+i), friendStr))
		}
		members := make([]any, 5)
		for k := 0; k < 5; k++ {
			targetConvID := ds.Conversations[(i*3+k*17)%n].ID
			members[k] = strconv.FormatInt(targetConvID, 10)
		}
		require.NoError(b, redis.UserPublicComms.SAdd(ctx, friendID, members...))
	}
}

func runGetCommunityRecommendationsStress(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	switch mode {
	case test.StressModeRedis:
		seedCommunityRecoL1(b, ctx, ds)
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	r.POST("/communities/recommendations", func(c *gin.Context) {
		c.Set("userID", ds.PrimaryUserID)
		community_recommendation_handlers.GetCommunityRecommendationsHandler(c)
	})
	payload := []byte(`{"lang":"fr","limit":20,"offset":0}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPost, "/communities/recommendations", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("mode=%s expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func runAdminCommunityActionStress(b *testing.B, mode, action string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	adminUser := ds.Users[1].Lite // Grade == UserGradeAdmin
	targetConv := ds.Conversations[0]
	_, err := env.Postgres.ExecContext(ctx, `UPDATE messaging.conversations SET type = $1, lang = 'fr' WHERE id = $2`, variables.ConversationTypeCommunityPub, targetConv.ID)
	require.NoError(b, err)

	seedAdmin := func() {
		_ = redis.UsersLite.SetObject(ctx, adminUser.ID, adminUser)
	}

	switch mode {
	case test.StressModeRedis:
		for _, c := range ds.Conversations {
			c.Type = variables.ConversationTypeCommunityPub
			require.NoError(b, redis.ConvMeta.SetObject(ctx, c.ID, service.ToConvLiteRequest(c)))
		}
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	var path string
	var payload []byte
	switch action {
	case "pin":
		path = "/admin/communities/pin"
		r.POST(path, func(c *gin.Context) {
			c.Set("userID", adminUser.ID)
			community_recommendation_handlers.PinCommunityHandler(c)
		})
		payload = []byte(fmt.Sprintf(`{"conversation_id":%d,"slot":1}`, targetConv.ID))
	case "partner":
		path = "/admin/communities/partner"
		r.POST(path, func(c *gin.Context) {
			c.Set("userID", adminUser.ID)
			community_recommendation_handlers.SetPartnerHandler(c)
		})
		payload = []byte(fmt.Sprintf(`{"conversation_id":%d,"is_partner":true}`, targetConv.ID))
	case "unpin":
		path = "/admin/communities/unpin"
		r.POST(path, func(c *gin.Context) {
			c.Set("userID", adminUser.ID)
			community_recommendation_handlers.UnpinCommunityHandler(c)
		})
		payload = []byte(fmt.Sprintf(`{"conversation_id":%d}`, targetConv.ID))
	default:
		b.Fatalf("unknown action %q", action)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, seedAdmin)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("mode=%s action=%s expected 200, got %d: %s", mode, action, w.Code, w.Body.String())
		}
	}
}
