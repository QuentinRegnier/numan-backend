package redis_test

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func seedAutocompleteFixture(t *testing.T, ctx context.Context) {
	t.Helper()

	// Users (including a 64-bit Snowflake ID > 15 digits, a stale lex entry, and malformed lex entries)
	u1 := lite_models.UserLiteRequest{ID: 101, Username: "alice_alpha", Grade: variables.UserGradeUser, TrustScore: 0.9}
	u2 := lite_models.UserLiteRequest{ID: 1923456789012345678, Username: "alice_beta", Grade: variables.UserGradeCertified, TrustScore: 0.95}
	u3 := lite_models.UserLiteRequest{ID: 103, Username: "alice_gamma", Grade: variables.UserGradeUser, TrustScore: 0.8}

	require.NoError(t, repoRedis.UsersLex.ZAdd(ctx, variables.LexicographicGlobalKey, 0, "alice_alpha:101"))
	require.NoError(t, repoRedis.UsersLex.ZAdd(ctx, variables.LexicographicGlobalKey, 0, "alice_beta:1923456789012345678"))
	require.NoError(t, repoRedis.UsersLex.ZAdd(ctx, variables.LexicographicGlobalKey, 0, "alice_gamma:103"))
	require.NoError(t, repoRedis.UsersLex.ZAdd(ctx, variables.LexicographicGlobalKey, 0, "alice_missing:999"))
	require.NoError(t, repoRedis.UsersLex.ZAdd(ctx, variables.LexicographicGlobalKey, 0, "alice_bad_zero:0"))
	require.NoError(t, repoRedis.UsersLex.ZAdd(ctx, variables.LexicographicGlobalKey, 0, "alice_bad_colons:1:2"))
	require.NoError(t, repoRedis.UsersLex.ZAdd(ctx, variables.LexicographicGlobalKey, 0, "alice_bad_nan:abc"))

	require.NoError(t, repoRedis.UsersLite.SetObjectInt64(ctx, u1.ID, u1))
	require.NoError(t, repoRedis.UsersLite.SetObjectInt64(ctx, u2.ID, u2))
	require.NoError(t, repoRedis.UsersLite.SetObjectInt64(ctx, u3.ID, u3))

	// Online status: u1 offline, u2 online, u3 online
	require.NoError(t, repoRedis.Presence.SetPrimitive(ctx, u2.ID, "1"))
	require.NoError(t, repoRedis.Presence.SetPrimitive(ctx, u3.ID, "1"))

	// Communities
	c1 := lite_models.CommunityLiteRequest{ID: 201, Name: "alice_club", Description: "Club 1", MemberCount: 42}
	c2 := lite_models.CommunityLiteRequest{ID: 202, Name: "alice_devs", Description: "Club 2", MemberCount: 99}
	require.NoError(t, repoRedis.CommunitiesLex.ZAdd(ctx, variables.LexicographicGlobalKey, 0, "alice_club:201"))
	require.NoError(t, repoRedis.CommunitiesLex.ZAdd(ctx, variables.LexicographicGlobalKey, 0, "alice_devs:202"))
	require.NoError(t, repoRedis.CommunitiesLex.ZAdd(ctx, variables.LexicographicGlobalKey, 0, "alice_stale:9999"))
	require.NoError(t, repoRedis.SpeedCommunity.SetObjectInt64(ctx, c1.ID, c1))
	require.NoError(t, repoRedis.SpeedCommunity.SetObjectInt64(ctx, c2.ID, c2))
}

func assertAutocompleteFixtureResult(t *testing.T, res repoRedis.AutocompleteTextL1Result) {
	t.Helper()
	require.NoError(t, res.UsersErr)
	require.NoError(t, res.CommErr)

	require.Equal(t, []int64{101, 1923456789012345678, 103}, res.UserIDs)
	require.Len(t, res.UserRaws, 3)
	require.Equal(t, []bool{false, true, true}, res.UserOnline)

	var decodedUser lite_models.UserLiteRequest
	require.NoError(t, repoRedis.UnmarshalMsgPackString(res.UserRaws[1], &decodedUser))
	assert.Equal(t, int64(1923456789012345678), decodedUser.ID)
	assert.Equal(t, "alice_beta", decodedUser.Username)

	require.Equal(t, []int64{201, 202}, res.CommunityIDs)
	require.Len(t, res.CommunityRaws, 2)

	var decodedComm lite_models.CommunityLiteRequest
	require.NoError(t, repoRedis.UnmarshalMsgPackString(res.CommunityRaws[0], &decodedComm))
	assert.Equal(t, int64(201), decodedComm.ID)
	assert.Equal(t, "alice_club", decodedComm.Name)
}

func TestAutocompleteTextL1_StandaloneLuaFastPath(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()
	seedAutocompleteFixture(t, ctx)

	res := repoRedis.AutocompleteTextL1(ctx, variables.LexicographicGlobalKey, "alice", 0, 20)
	assertAutocompleteFixtureResult(t, res)

	// Empty prefix returns empty cleanly
	empty := repoRedis.AutocompleteTextL1(ctx, variables.LexicographicGlobalKey, "", 0, 10)
	require.NoError(t, empty.UsersErr)
	require.NoError(t, empty.CommErr)
	assert.Empty(t, empty.UserIDs)
	assert.Empty(t, empty.CommunityIDs)

	// Non-matching prefix returns empty cleanly
	miss := repoRedis.AutocompleteTextL1(ctx, variables.LexicographicGlobalKey, "zzzz", 0, 10)
	require.NoError(t, miss.UsersErr)
	require.NoError(t, miss.CommErr)
	assert.Empty(t, miss.UserIDs)
	assert.Empty(t, miss.CommunityIDs)
}

func TestAutocompleteTextL1_MultiTierIsolation(t *testing.T) {
	_, _, _ = test.SetupTestRedisMultiTier(t)
	ctx := context.Background()
	seedAutocompleteFixture(t, ctx)

	res := repoRedis.AutocompleteTextL1(ctx, variables.LexicographicGlobalKey, "alice", 0, 20)
	assertAutocompleteFixtureResult(t, res)
}

func TestAutocompleteTextL1_ClusterFallback(t *testing.T) {
	_ = test.SetupTestRedisCluster(t)
	ctx := context.Background()
	seedAutocompleteFixture(t, ctx)

	res := repoRedis.AutocompleteTextL1(ctx, variables.LexicographicGlobalKey, "alice", 0, 20)
	assertAutocompleteFixtureResult(t, res)
}
