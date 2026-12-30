package notification_service_test

import (
	"context"
	"strconv"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/notification_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoMongo "github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/notification_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestGetNotifications_HydratesActorIdentityAndAvatars(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()
	now := domain.NowMillis()

	require.NoError(t, repoRedis.UsersLite.SetObjectInt64(ctx, int64(2001), lite_models.UserLiteRequest{
		ID:               2001,
		Username:         "alice",
		ProfilePictureID: 5001,
	}))
	require.NoError(t, repoRedis.UsersLite.SetObjectInt64(ctx, int64(2002), lite_models.UserLiteRequest{
		ID:               2002,
		Username:         "bob",
		ProfilePictureID: 5002,
	}))
	require.NoError(t, repoRedis.Media.SetObjectInt64(ctx, int64(5001), media_models.MediaPayload{
		ID: 5001, OwnerID: 2001, StoragePath: "avatars/2001.avif", Visibility: variables.MediaVisibilityPublic, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, repoRedis.Media.SetObjectInt64(ctx, int64(5002), media_models.MediaPayload{
		ID: 5002, OwnerID: 2002, StoragePath: "avatars/2002.avif", Visibility: variables.MediaVisibilityPublic, CreatedAt: now, UpdatedAt: now,
	}))

	notifs := []notification_models.NotificationPayload{
		{ID: 9001, UserID: 1001, ActorID: 2001, Type: "post_like", TargetID: 10, CreatedAt: now + 100},
		{ID: 9002, UserID: 1001, ActorID: 2002, Type: "new_comment", TargetID: 11, CreatedAt: now + 200},
		{ID: 9003, UserID: 1001, ActorID: 2001, Type: "repost", TargetID: 12, CreatedAt: now + 300},
	}
	for _, n := range notifs {
		require.NoError(t, object_cache_service.SetNotificationInObjectCache(ctx, n))
		require.NoError(t, repoRedis.NotificationsZSet.ZAdd(ctx, int64(1001), float64(n.CreatedAt), strconv.FormatInt(n.ID, 10)))
	}

	views, err := notification_service.GetNotifications(ctx, 1001, notification_models.GetNotificationsInput{Limit: 10, Offset: 0})
	require.NoError(t, err)
	require.Len(t, views, 3)

	assert.Equal(t, int64(9003), views[0].ID)
	assert.Equal(t, "alice", views[0].ActorUsername)
	assert.Equal(t, int64(5001), views[0].ActorAvatar.MediaID)
	assert.NotEmpty(t, views[0].ActorAvatar.URL)

	assert.Equal(t, int64(9002), views[1].ID)
	assert.Equal(t, "bob", views[1].ActorUsername)
	assert.Equal(t, int64(5002), views[1].ActorAvatar.MediaID)
	assert.NotEmpty(t, views[1].ActorAvatar.URL)

	assert.Equal(t, int64(9001), views[2].ID)
	assert.Equal(t, "alice", views[2].ActorUsername)
	assert.Equal(t, int64(5001), views[2].ActorAvatar.MediaID)
}

func TestGetNotificationsSince_SlicesBeforeHydration(t *testing.T) {
	ctx := context.Background()

	t.Run("invalid caller or limit", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		_, _, err := notification_service.GetNotificationsSince(ctx, 0, 20, 0, 0)
		assertNotifServiceBadRequest(t, err)

		_, _, err = notification_service.GetNotificationsSince(ctx, 1001, 101, 0, 0)
		assertNotifServiceBadRequest(t, err)
	})

	t.Run("empty mailbox returns latestCreatedAt=0", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
		mt.Run("empty", func(mt *mtest.T) {
			restore := test.ResetCollections()
			defer restore()
			repoMongo.Notifications = test.NewMockCollection(mt, "notifications", nil)
			mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.notifications", mtest.FirstBatch))

			views, latestTs, err := notification_service.GetNotificationsSince(ctx, 1001, 20, 0, 0)
			require.NoError(mt, err)
			assert.Empty(mt, views)
			assert.Equal(mt, int64(0), latestTs)
		})
	})

	t.Run("returns only notifications newer than cursor and preserves latestCreatedAt", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		baseTs := int64(1700000000000)

		// Only seed actor 2003/2004 (the two newest notifications).
		// Older actors 2001/2002 are intentionally NOT seeded in L1.
		require.NoError(t, repoRedis.UsersLite.SetObjectInt64(ctx, int64(2003), lite_models.UserLiteRequest{ID: 2003, Username: "carol"}))
		require.NoError(t, repoRedis.UsersLite.SetObjectInt64(ctx, int64(2004), lite_models.UserLiteRequest{ID: 2004, Username: "dave"}))

		notifs := []notification_models.NotificationPayload{
			{ID: 9001, UserID: 1001, ActorID: 2001, Type: "post_like", CreatedAt: baseTs + 1000},
			{ID: 9002, UserID: 1001, ActorID: 2002, Type: "post_like", CreatedAt: baseTs + 2000},
			{ID: 9003, UserID: 1001, ActorID: 2003, Type: "new_follower", CreatedAt: baseTs + 3000},
			{ID: 9004, UserID: 1001, ActorID: 2004, Type: "new_message", CreatedAt: baseTs + 4000},
		}
		for _, n := range notifs {
			require.NoError(t, object_cache_service.SetNotificationInObjectCache(ctx, n))
			require.NoError(t, repoRedis.NotificationsZSet.ZAdd(ctx, int64(1001), float64(n.CreatedAt), strconv.FormatInt(n.ID, 10)))
		}

		// Cursor covers 9001 & 9002 -> must return only 9004 and 9003
		views, latestTs, err := notification_service.GetNotificationsSince(ctx, 1001, 50, baseTs+2000, 9002)
		require.NoError(t, err)
		assert.Equal(t, baseTs+4000, latestTs)
		require.Len(t, views, 2)
		assert.Equal(t, int64(9004), views[0].ID)
		assert.Equal(t, "dave", views[0].ActorUsername)
		assert.Equal(t, int64(9003), views[1].ID)
		assert.Equal(t, "carol", views[1].ActorUsername)

		// Cursor covers latest -> empty views, latestTs preserved
		viewsUpToDate, latestTs2, err := notification_service.GetNotificationsSince(ctx, 1001, 50, baseTs+4000, 9004)
		require.NoError(t, err)
		assert.Equal(t, baseTs+4000, latestTs2)
		assert.Empty(t, viewsUpToDate)
	})
}
