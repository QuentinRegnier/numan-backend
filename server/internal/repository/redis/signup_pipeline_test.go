package redis_test

import (
	"context"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEvalSignupRiskPipeline(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	nowMs := domain.NowMillis()
	cutoffMs := nowMs - time.Hour.Milliseconds()
	recentKey := variables.BanEvasionSetRecentSubnet + ":198.51.100.0/24"

	res1 := redis.EvalSignupRiskPipeline(ctx, "subnet:198.51.100.0/24", "ua:hash-1", recentKey, "u1:1", cutoffMs, nowMs, time.Hour)
	require.NoError(t, res1.SubnetErr)
	require.NoError(t, res1.UAErr)
	assert.Equal(t, int64(1), res1.SubnetCount)
	assert.Equal(t, int64(1), res1.UACount)
	assert.False(t, res1.RecentBanSubnet)

	require.NoError(t, redis.BanEvasionIdentityBlacklist.SetPrimitive(ctx, recentKey, "1"))

	res2 := redis.EvalSignupRiskPipeline(ctx, "subnet:198.51.100.0/24", "ua:hash-1", recentKey, "u2:2", cutoffMs, nowMs, time.Hour)
	require.NoError(t, res2.SubnetErr)
	require.NoError(t, res2.UAErr)
	assert.Equal(t, int64(2), res2.SubnetCount)
	assert.Equal(t, int64(2), res2.UACount)
	assert.True(t, res2.RecentBanSubnet)
}

func TestCommitSignupStateAndEnqueue(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	userID := int64(900101)
	sessionID := int64(900202)
	settingsID := int64(900303)
	nowMs := domain.NowMillis()

	userPayload := auth_models.UserPayload{
		ID:           userID,
		Username:     "PipeUser",
		Email:        "pipe@numan.app",
		Phone:        "+33611223344",
		PasswordHash: "hashedpassword",
		TrustScore:   variables.TrustScoreInitial,
		CreatedAt:    nowMs,
		UpdatedAt:    nowMs,
	}
	sessionPayload := auth_models.SessionsPayload{
		ID:                     sessionID,
		UserID:                 userID,
		MasterToken:            "mt-123",
		FirebaseInstallationID: "fb-pipe-1",
		CreatedAt:              nowMs,
		ExpiresAt:              nowMs + 3600000,
	}
	userLite := lite_models.UserLiteRequest{
		ID:         userID,
		Username:   "PipeUser",
		TrustScore: variables.TrustScoreInitial,
	}
	settingsPayload := user_settings_models.UserSettingsPayload{
		ID:     settingsID,
		UserID: userID,
		DisplayAndContent: user_settings_models.DisplayAndContentSettings{
			Language: 1,
		},
		CreatedAt: nowMs,
		UpdatedAt: nowMs,
	}

	commitRes := redis.CommitSignupStateAndEnqueue(ctx, redis.SignupCommitRequest{
		UserID:              userID,
		SessionID:           sessionID,
		SessionIndexKey:     "900101:fb-pipe-1",
		LexEntry:            "pipeuser:900101",
		LexGlobalKey:        variables.LexicographicGlobalKey,
		TimelineEmptyMarker: variables.UserTimelineEmptyMarker,
		UserLang:            1,
		IndexLang:           true,
		UserAuth:            userPayload,
		Session:             sessionPayload,
		UserLite:            userLite,
		UserSettings:        settingsPayload,
		EnqueueItems: []redis.EnqueueItem{
			{ID: userID, PartitionKey: 0, Entity: redis.EntityUser, Action: redis.ActionCreate, Data: userPayload, Target: redis.TargetAll},
			{ID: sessionID, PartitionKey: userID, Entity: redis.EntitySession, Action: redis.ActionCreate, Data: sessionPayload, Target: redis.TargetAll},
			{ID: settingsID, PartitionKey: userID, Entity: redis.EntityUserSettings, Action: redis.ActionCreate, Data: settingsPayload, Target: redis.TargetAll},
		},
	})

	require.NoError(t, commitRes.ErrUserAuth)
	require.NoError(t, commitRes.ErrTimeline)
	require.NoError(t, commitRes.ErrTimelineTTL)
	require.NoError(t, commitRes.ErrSession)
	require.NoError(t, commitRes.ErrLex)
	require.NoError(t, commitRes.ErrUserLite)
	require.NoError(t, commitRes.ErrUserLang)
	require.NoError(t, commitRes.ErrUserSettings)
	require.NoError(t, commitRes.ErrEnqueue)

	var gotAuth auth_models.UserPayload
	require.NoError(t, redis.UsersAuth.GetObjectInt64(ctx, userID, &gotAuth))
	assert.Equal(t, "PipeUser", gotAuth.Username)

	var gotSess auth_models.SessionsPayload
	require.NoError(t, redis.Sessions.GetObjectInt64(ctx, sessionID, &gotSess))
	assert.Equal(t, "fb-pipe-1", gotSess.FirebaseInstallationID)

	gotIdxID, err := redis.SessionIndexes.GetInt64(ctx, "900101:fb-pipe-1")
	require.NoError(t, err)
	assert.Equal(t, sessionID, gotIdxID)

	var gotLite lite_models.UserLiteRequest
	require.NoError(t, redis.UsersLite.GetObjectInt64(ctx, userID, &gotLite))
	assert.Equal(t, "PipeUser", gotLite.Username)

	var gotSettings user_settings_models.UserSettingsPayload
	require.NoError(t, redis.UserSettings.GetObjectInt64(ctx, userID, &gotSettings))
	assert.Equal(t, settingsID, gotSettings.ID)

	lexEntries, err := redis.UsersLex.ZRangeByLex(ctx, variables.LexicographicGlobalKey, "pipeuser", 0, 5)
	require.NoError(t, err)
	assert.Contains(t, lexEntries, "pipeuser:900101")

	isLangMember, err := redis.UsersLang.SIsMember(ctx, 1, userID)
	require.NoError(t, err)
	assert.True(t, isLangMember)

	tlExists, tlMembers, err := redis.UserTimeline.ZRevRangeInt64WithExists(ctx, userID, 0, 5)
	require.NoError(t, err)
	assert.True(t, tlExists)
	assert.Equal(t, []string{variables.UserTimelineEmptyMarker}, tlMembers)

	depth, err := redis.TotalQueueDepth(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(3), depth)
}

func TestPushFluxBatch(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	err := redis.CuckooSync.PushFluxBatch(ctx, [][]byte{
		[]byte(`{"Action":"ADD","Key":"username:a"}`),
		[]byte(`{"Action":"ADD","Key":"email:a@b.c"}`),
		[]byte(`{"Action":"ADD","Key":"phone:+33600000001"}`),
	})
	require.NoError(t, err)
}
