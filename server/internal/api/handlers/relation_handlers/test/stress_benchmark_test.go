package relation_handlers_benchmark_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/relation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const (
	stressRelPoolSize = 250
	stressRelLimit    = 50
)

func stressRelationBenchmarks() []test.StressBenchEntry {
	pageVol := fmt.Sprintf("%d/%d rels", stressRelLimit, stressRelPoolSize)
	poolVol := fmt.Sprintf("%d rels", stressRelPoolSize)
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressBlock_Redis", Route: "POST /block/set", Mode: test.StressModeRedis, Volume: poolVol, Fn: BenchmarkStressBlock_Redis},
		{Name: "BenchmarkStressBlock_Mongo", Route: "POST /block/set", Mode: test.StressModeMongo, Volume: poolVol, Fn: BenchmarkStressBlock_Mongo},
		{Name: "BenchmarkStressBlock_Postgres", Route: "POST /block/set", Mode: test.StressModePostgres, Volume: poolVol, Fn: BenchmarkStressBlock_Postgres},

		{Name: "BenchmarkStressUnBlock_Redis", Route: "DELETE /block/delete", Mode: test.StressModeRedis, Volume: poolVol, Fn: BenchmarkStressUnBlock_Redis},
		{Name: "BenchmarkStressUnBlock_Mongo", Route: "DELETE /block/delete", Mode: test.StressModeMongo, Volume: poolVol, Fn: BenchmarkStressUnBlock_Mongo},
		{Name: "BenchmarkStressUnBlock_Postgres", Route: "DELETE /block/delete", Mode: test.StressModePostgres, Volume: poolVol, Fn: BenchmarkStressUnBlock_Postgres},

		{Name: "BenchmarkStressFollow_Redis", Route: "POST /follow/set", Mode: test.StressModeRedis, Volume: poolVol, Fn: BenchmarkStressFollow_Redis},
		{Name: "BenchmarkStressFollow_Mongo", Route: "POST /follow/set", Mode: test.StressModeMongo, Volume: poolVol, Fn: BenchmarkStressFollow_Mongo},
		{Name: "BenchmarkStressFollow_Postgres", Route: "POST /follow/set", Mode: test.StressModePostgres, Volume: poolVol, Fn: BenchmarkStressFollow_Postgres},

		{Name: "BenchmarkStressUnFollow_Redis", Route: "DELETE /follow/delete", Mode: test.StressModeRedis, Volume: poolVol, Fn: BenchmarkStressUnFollow_Redis},
		{Name: "BenchmarkStressUnFollow_Mongo", Route: "DELETE /follow/delete", Mode: test.StressModeMongo, Volume: poolVol, Fn: BenchmarkStressUnFollow_Mongo},
		{Name: "BenchmarkStressUnFollow_Postgres", Route: "DELETE /follow/delete", Mode: test.StressModePostgres, Volume: poolVol, Fn: BenchmarkStressUnFollow_Postgres},

		{Name: "BenchmarkStressFriend_Redis", Route: "POST /friend/set", Mode: test.StressModeRedis, Volume: poolVol, Fn: BenchmarkStressFriend_Redis},
		{Name: "BenchmarkStressFriend_Mongo", Route: "POST /friend/set", Mode: test.StressModeMongo, Volume: poolVol, Fn: BenchmarkStressFriend_Mongo},
		{Name: "BenchmarkStressFriend_Postgres", Route: "POST /friend/set", Mode: test.StressModePostgres, Volume: poolVol, Fn: BenchmarkStressFriend_Postgres},

		{Name: "BenchmarkStressUnFriend_Redis", Route: "DELETE /friend/delete", Mode: test.StressModeRedis, Volume: poolVol, Fn: BenchmarkStressUnFriend_Redis},
		{Name: "BenchmarkStressUnFriend_Mongo", Route: "DELETE /friend/delete", Mode: test.StressModeMongo, Volume: poolVol, Fn: BenchmarkStressUnFriend_Mongo},
		{Name: "BenchmarkStressUnFriend_Postgres", Route: "DELETE /friend/delete", Mode: test.StressModePostgres, Volume: poolVol, Fn: BenchmarkStressUnFriend_Postgres},

		{Name: "BenchmarkStressGetBlocked_Redis", Route: "POST /block/get", Mode: test.StressModeRedis, Volume: pageVol, Fn: BenchmarkStressGetBlocked_Redis},
		{Name: "BenchmarkStressGetBlocked_Mongo", Route: "POST /block/get", Mode: test.StressModeMongo, Volume: pageVol, Fn: BenchmarkStressGetBlocked_Mongo},
		{Name: "BenchmarkStressGetBlocked_Postgres", Route: "POST /block/get", Mode: test.StressModePostgres, Volume: pageVol, Fn: BenchmarkStressGetBlocked_Postgres},

		{Name: "BenchmarkStressGetFollowers_Redis", Route: "POST /follow/get", Mode: test.StressModeRedis, Volume: pageVol, Fn: BenchmarkStressGetFollowers_Redis},
		{Name: "BenchmarkStressGetFollowers_Mongo", Route: "POST /follow/get", Mode: test.StressModeMongo, Volume: pageVol, Fn: BenchmarkStressGetFollowers_Mongo},
		{Name: "BenchmarkStressGetFollowers_Postgres", Route: "POST /follow/get", Mode: test.StressModePostgres, Volume: pageVol, Fn: BenchmarkStressGetFollowers_Postgres},

		{Name: "BenchmarkStressGetFriends_Redis", Route: "POST /friend/get", Mode: test.StressModeRedis, Volume: pageVol, Fn: BenchmarkStressGetFriends_Redis},
		{Name: "BenchmarkStressGetFriends_Mongo", Route: "POST /friend/get", Mode: test.StressModeMongo, Volume: pageVol, Fn: BenchmarkStressGetFriends_Mongo},
		{Name: "BenchmarkStressGetFriends_Postgres", Route: "POST /friend/get", Mode: test.StressModePostgres, Volume: pageVol, Fn: BenchmarkStressGetFriends_Postgres},
	}
}

func newRelStressRouter(uid int64) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("userID", uid); c.Next() })
	r.POST("/block/set", relation_handlers.BlockHandler)
	r.DELETE("/block/delete", relation_handlers.UnBlockHandler)
	r.POST("/follow/set", relation_handlers.FollowHandler)
	r.DELETE("/follow/delete", relation_handlers.UnFollowHandler)
	r.POST("/friend/set", relation_handlers.FriendHandler)
	r.DELETE("/friend/delete", relation_handlers.UnFriendHandler)
	r.POST("/block/get", relation_handlers.GetBlockedUsersHandler)
	r.POST("/follow/get", relation_handlers.GetFollowersHandler)
	r.POST("/friend/get", relation_handlers.GetFriendsHandler)
	return r
}

func seedDatasetUsersAndSettings(b *testing.B, ctx context.Context, ds *test.StressDataset, limit int) {
	b.Helper()
	ds.SeedUsersL1(b, ctx, limit)
	for i := 0; i < 2 && i < len(ds.Users); i++ {
		uid := ds.Users[i].Lite.ID
		require.NoError(b, object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{
			ID: uid, UserID: uid, CreatedAt: ds.NowMs, UpdatedAt: ds.NowMs,
		}))
	}
}

func runStressRelMutation(b *testing.B, mode, method, path, setupPath string, initialState int) {
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	targetID := ds.Users[1].Lite.ID

	switch mode {
	case test.StressModeRedis:
		seedDatasetUsersAndSettings(b, ctx, ds, stressRelPoolSize)
		for _, rel := range ds.Followers {
			require.NoError(b, cache_service.UpdateRelationState(ctx, rel.TargetID, rel.SenderID, rel.State, rel.CreatedAt))
		}
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := newRelStressRouter(ds.PrimaryUserID)
	payload := []byte(fmt.Sprintf(`{"target_id":%d}`, targetID))
	restorePrereqs := func() {
		seedDatasetUsersAndSettings(b, ctx, ds, 2)
		if initialState != variables.RelationStateNone {
			_ = cache_service.UpdateRelationState(ctx, targetID, ds.PrimaryUserID, initialState, ds.NowMs)
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			if setupPath != "" {
				b.StopTimer()
				doRelBenchReq(b, r, http.MethodPost, setupPath, payload)
				b.StartTimer()
			}
		} else {
			test.ResetL1ForFallback(b, mode, restorePrereqs)
		}

		doRelBenchReq(b, r, method, path, payload)
	}
}

func runStressGetRelations(b *testing.B, mode, path string, state int) {
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	ownerID := ds.PrimaryUserID
	var rels []test.StressRelation
	switch state {
	case variables.RelationStateFollow:
		rels = ds.Followers
	case variables.RelationStateFriend:
		rels = ds.Friends
	case variables.RelationStateBlocked:
		rels = ds.Blocked
	}

	restorePrereqs := func() {
		ds.SeedUsersL1(b, ctx, len(ds.Users))
	}

	switch mode {
	case test.StressModeRedis:
		ds.SeedUsersL1(b, ctx, len(ds.Users))
		for _, rel := range rels {
			if state == variables.RelationStateBlocked {
				require.NoError(b, cache_service.UpdateRelationState(ctx, rel.TargetID, rel.SenderID, rel.State, rel.CreatedAt))
			} else {
				peerID := rel.SenderID
				if peerID == ownerID {
					peerID = rel.TargetID
				}
				require.NoError(b, cache_service.UpdateRelationState(ctx, ownerID, peerID, state, rel.CreatedAt))
				require.NoError(b, cache_service.UpdateRelationState(ctx, peerID, ds.PrimaryUserID, variables.RelationStateFollow, rel.CreatedAt))
			}
		}
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := newRelStressRouter(ownerID)
	var payload []byte
	if state == variables.RelationStateBlocked {
		payload = []byte(fmt.Sprintf(`{"limit":%d,"offset":0}`, stressRelLimit))
	} else {
		payload = []byte(fmt.Sprintf(`{"target_id":%d,"limit":%d,"offset":0}`, ownerID, stressRelLimit))
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, restorePrereqs)
		doRelBenchReq(b, r, http.MethodPost, path, payload)
	}
}

func BenchmarkStressBlock_Redis(b *testing.B) {
	runStressRelMutation(b, test.StressModeRedis, http.MethodPost, "/block/set", "", variables.RelationStateNone)
}
func BenchmarkStressBlock_Mongo(b *testing.B) {
	runStressRelMutation(b, test.StressModeMongo, http.MethodPost, "/block/set", "", variables.RelationStateNone)
}
func BenchmarkStressBlock_Postgres(b *testing.B) {
	runStressRelMutation(b, test.StressModePostgres, http.MethodPost, "/block/set", "", variables.RelationStateNone)
}

func BenchmarkStressUnBlock_Redis(b *testing.B) {
	runStressRelMutation(b, test.StressModeRedis, http.MethodDelete, "/block/delete", "/block/set", variables.RelationStateBlocked)
}
func BenchmarkStressUnBlock_Mongo(b *testing.B) {
	runStressRelMutation(b, test.StressModeMongo, http.MethodDelete, "/block/delete", "/block/set", variables.RelationStateBlocked)
}
func BenchmarkStressUnBlock_Postgres(b *testing.B) {
	runStressRelMutation(b, test.StressModePostgres, http.MethodDelete, "/block/delete", "/block/set", variables.RelationStateBlocked)
}

func BenchmarkStressFollow_Redis(b *testing.B) {
	runStressRelMutation(b, test.StressModeRedis, http.MethodPost, "/follow/set", "", variables.RelationStateNone)
}
func BenchmarkStressFollow_Mongo(b *testing.B) {
	runStressRelMutation(b, test.StressModeMongo, http.MethodPost, "/follow/set", "", variables.RelationStateNone)
}
func BenchmarkStressFollow_Postgres(b *testing.B) {
	runStressRelMutation(b, test.StressModePostgres, http.MethodPost, "/follow/set", "", variables.RelationStateNone)
}

func BenchmarkStressUnFollow_Redis(b *testing.B) {
	runStressRelMutation(b, test.StressModeRedis, http.MethodDelete, "/follow/delete", "/follow/set", variables.RelationStateFollow)
}
func BenchmarkStressUnFollow_Mongo(b *testing.B) {
	runStressRelMutation(b, test.StressModeMongo, http.MethodDelete, "/follow/delete", "/follow/set", variables.RelationStateFollow)
}
func BenchmarkStressUnFollow_Postgres(b *testing.B) {
	runStressRelMutation(b, test.StressModePostgres, http.MethodDelete, "/follow/delete", "/follow/set", variables.RelationStateFollow)
}

func BenchmarkStressFriend_Redis(b *testing.B) {
	runStressRelMutation(b, test.StressModeRedis, http.MethodPost, "/friend/set", "", variables.RelationStateNone)
}
func BenchmarkStressFriend_Mongo(b *testing.B) {
	runStressRelMutation(b, test.StressModeMongo, http.MethodPost, "/friend/set", "", variables.RelationStateNone)
}
func BenchmarkStressFriend_Postgres(b *testing.B) {
	runStressRelMutation(b, test.StressModePostgres, http.MethodPost, "/friend/set", "", variables.RelationStateNone)
}

func BenchmarkStressUnFriend_Redis(b *testing.B) {
	runStressRelMutation(b, test.StressModeRedis, http.MethodDelete, "/friend/delete", "/friend/set", variables.RelationStateFriend)
}
func BenchmarkStressUnFriend_Mongo(b *testing.B) {
	runStressRelMutation(b, test.StressModeMongo, http.MethodDelete, "/friend/delete", "/friend/set", variables.RelationStateFriend)
}
func BenchmarkStressUnFriend_Postgres(b *testing.B) {
	runStressRelMutation(b, test.StressModePostgres, http.MethodDelete, "/friend/delete", "/friend/set", variables.RelationStateFriend)
}

func BenchmarkStressGetBlocked_Redis(b *testing.B) {
	runStressGetRelations(b, test.StressModeRedis, "/block/get", variables.RelationStateBlocked)
}
func BenchmarkStressGetBlocked_Mongo(b *testing.B) {
	runStressGetRelations(b, test.StressModeMongo, "/block/get", variables.RelationStateBlocked)
}
func BenchmarkStressGetBlocked_Postgres(b *testing.B) {
	runStressGetRelations(b, test.StressModePostgres, "/block/get", variables.RelationStateBlocked)
}

func BenchmarkStressGetFollowers_Redis(b *testing.B) {
	runStressGetRelations(b, test.StressModeRedis, "/follow/get", variables.RelationStateFollow)
}
func BenchmarkStressGetFollowers_Mongo(b *testing.B) {
	runStressGetRelations(b, test.StressModeMongo, "/follow/get", variables.RelationStateFollow)
}
func BenchmarkStressGetFollowers_Postgres(b *testing.B) {
	runStressGetRelations(b, test.StressModePostgres, "/follow/get", variables.RelationStateFollow)
}

func BenchmarkStressGetFriends_Redis(b *testing.B) {
	runStressGetRelations(b, test.StressModeRedis, "/friend/get", variables.RelationStateFriend)
}
func BenchmarkStressGetFriends_Mongo(b *testing.B) {
	runStressGetRelations(b, test.StressModeMongo, "/friend/get", variables.RelationStateFriend)
}
func BenchmarkStressGetFriends_Postgres(b *testing.B) {
	runStressGetRelations(b, test.StressModePostgres, "/friend/get", variables.RelationStateFriend)
}
