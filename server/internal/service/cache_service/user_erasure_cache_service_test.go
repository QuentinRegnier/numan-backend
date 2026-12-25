package cache_service_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPurgeAllUserDataFromL1_ExhaustiveEviction(t *testing.T) {
	ctx := context.Background()
	_ = test.SetupTestRedis(t)

	userID := int64(4201)
	username := "AliceTest"
	sessionID := int64(8801)
	firebaseID := "fb-device-99"
	convID := int64(7701)
	postID := int64(9901)

	// Seed representative keys across Identity, Autocomplete, Auth, Social, Messaging, Algo & MOST
	require.NoError(t, repoRedis.UsersAuth.SetPrimitive(ctx, userID, "user-auth-blob"))
	require.NoError(t, repoRedis.Users.SetPrimitive(ctx, userID, "user-blob"))
	require.NoError(t, repoRedis.UsersLite.SetPrimitive(ctx, userID, "lite-blob"))
	require.NoError(t, repoRedis.UserSettings.SetPrimitive(ctx, userID, "settings-blob"))
	require.NoError(t, repoRedis.Presence.SetPrimitive(ctx, userID, "online"))
	require.NoError(t, repoRedis.UsersLex.ZAdd(ctx, variables.LexicographicGlobalKey, 0, fmt.Sprintf("alicetest:%d", userID)))
	require.NoError(t, repoRedis.Sessions.SetPrimitive(ctx, sessionID, "sess-blob"))
	require.NoError(t, repoRedis.SessionIndexes.SetPrimitive(ctx, fmt.Sprintf("%d:%s", userID, firebaseID), "idx"))
	require.NoError(t, repoRedis.UserTimeline.SetPrimitive(ctx, userID, "timeline"))
	require.NoError(t, repoRedis.UserInbox.SetPrimitive(ctx, userID, "inbox"))
	require.NoError(t, repoRedis.ConvParticipants.SAdd(ctx, convID, fmt.Sprintf("%d", userID)))
	require.NoError(t, repoRedis.ConvMeta.SetPrimitive(ctx, convID, "conv-meta"))
	require.NoError(t, repoRedis.FeedsPersonalized.SetPrimitive(ctx, userID, "feed-blob"))
	require.NoError(t, repoRedis.TelemetryProfiles.SetPrimitive(ctx, userID, "telemetry"))
	require.NoError(t, repoRedis.Posts.SetPrimitive(ctx, postID, "post-blob"))
	require.NoError(t, repoRedis.RankedPosts.ZAdd(ctx, "likes", 100, fmt.Sprintf("%d", postID)))
	require.NoError(t, repoRedis.UsersLang.SAdd(ctx, 1, fmt.Sprintf("%d", userID)))

	err := cache_service.PurgeAllUserDataFromL1(ctx, userID, username, cache_service.UserL1PurgeOptions{
		SessionIDs:      []int64{sessionID},
		FirebaseIDs:     []string{firebaseID},
		ConversationIDs: []int64{convID},
		PostIDs:         []int64{postID},
		LanguageCodes:   []int{1},
		NotifyWebSocket: true,
		WebSocketReason: "account_erasure_completed",
	})
	require.NoError(t, err)

	// Verify all seeded keys/members were evicted
	for name, fn := range map[string]func() (bool, error){
		"UsersAuth":    func() (bool, error) { _, err := repoRedis.UsersAuth.GetBytes(ctx, userID); return err == nil, nil },
		"Users":        func() (bool, error) { _, err := repoRedis.Users.GetBytes(ctx, userID); return err == nil, nil },
		"UsersLite":    func() (bool, error) { _, err := repoRedis.UsersLite.GetBytes(ctx, userID); return err == nil, nil },
		"UserSettings": func() (bool, error) { _, err := repoRedis.UserSettings.GetBytes(ctx, userID); return err == nil, nil },
		"Presence":     func() (bool, error) { _, err := repoRedis.Presence.GetBytes(ctx, userID); return err == nil, nil },
		"Sessions":     func() (bool, error) { _, err := repoRedis.Sessions.GetBytes(ctx, sessionID); return err == nil, nil },
		"SessionIndexes": func() (bool, error) {
			_, err := repoRedis.SessionIndexes.GetBytes(ctx, fmt.Sprintf("%d:%s", userID, firebaseID))
			return err == nil, nil
		},
		"UserTimeline": func() (bool, error) { _, err := repoRedis.UserTimeline.GetBytes(ctx, userID); return err == nil, nil },
		"UserInbox":    func() (bool, error) { _, err := repoRedis.UserInbox.GetBytes(ctx, userID); return err == nil, nil },
		"ConvMeta":     func() (bool, error) { _, err := repoRedis.ConvMeta.GetBytes(ctx, convID); return err == nil, nil },
		"FeedsPersonalized": func() (bool, error) {
			_, err := repoRedis.FeedsPersonalized.GetBytes(ctx, userID)
			return err == nil, nil
		},
		"TelemetryProfiles": func() (bool, error) {
			_, err := repoRedis.TelemetryProfiles.GetBytes(ctx, userID)
			return err == nil, nil
		},
		"Posts": func() (bool, error) { _, err := repoRedis.Posts.GetBytes(ctx, postID); return err == nil, nil },
	} {
		exists, _ := fn()
		assert.False(t, exists, "expected L1 key %s to be evicted", name)
	}

	// Verify ZSET/SET removals
	members, _ := repoRedis.UsersLex.ZRange(ctx, variables.LexicographicGlobalKey, 0, -1)
	assert.Empty(t, members)

	convMembers, _ := repoRedis.ConvParticipants.SMembers(ctx, convID)
	assert.Empty(t, convMembers)

	ranked, _ := repoRedis.RankedPosts.ZRange(ctx, "likes", 0, -1)
	assert.Empty(t, ranked)

	langMembers, _ := repoRedis.UsersLang.SMembers(ctx, 1)
	assert.Empty(t, langMembers)
}
