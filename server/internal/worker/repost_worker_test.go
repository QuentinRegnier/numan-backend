package worker

import (
	"context"
	"database/sql/driver"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/like_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/repost_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRepostFanOut_ClassicVsVIP(t *testing.T) {
	test.SetupTestRedis(t)
	ctx := context.Background()

	origThreshold := variables.FanOutVIPThreshold
	variables.FanOutVIPThreshold = 3
	t.Cleanup(func() { variables.FanOutVIPThreshold = origThreshold })

	const (
		postID       int64 = 10001
		classicActor int64 = 20001
		vipActor     int64 = 20002
		follower1    int64 = 30001
		follower2    int64 = 30002
		follower3    int64 = 30003
	)

	now := domain.NowMillis()
	post := post_models.PostPayload{
		ID:         postID,
		UserID:     999,
		Content:    "Viral post",
		Visibility: variables.PostVisibilityAll,
		Lang:       variables.DefaultContentLanguage,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post))

	// Classic actor : 2 abonnés (< FanOutVIPThreshold = 3)
	require.NoError(t, cache_service.UpdateRelationState(ctx, classicActor, follower1, variables.RelationStateFollow, now))
	require.NoError(t, cache_service.UpdateRelationState(ctx, classicActor, follower2, variables.RelationStateFollow, now))

	classicEvt := redis.AsyncEvent{
		ID:     50001,
		Type:   redis.EntityRepost,
		Action: redis.ActionCreate,
		Payload: repost_models.RepostPayload{
			ID:             50001,
			UserID:         classicActor,
			OriginalPostID: postID,
			CreatedAt:      now,
		},
	}
	handleSocialFanOut(ctx, []redis.AsyncEvent{classicEvt})

	// Vérifier que les abonnés du compte classique reçoivent l'entrée dans FeedsMailbox
	mb1, err := redis.FeedsMailbox.ZRevRange(ctx, follower1, 0, -1)
	require.NoError(t, err)
	assert.Contains(t, mb1, formatMailboxRepostMember(postID, 50001, classicActor))

	// Vérifier qu'aucun tag VIP n'a été injecté pour le compte classique
	vipMembersClassic, _ := redis.PostVIPRepostTags.SMembers(ctx, postID)
	assert.Empty(t, vipMembersClassic)

	// VIP actor : 3 abonnés (>= FanOutVIPThreshold = 3)
	require.NoError(t, cache_service.UpdateRelationState(ctx, vipActor, follower1, variables.RelationStateFollow, now))
	require.NoError(t, cache_service.UpdateRelationState(ctx, vipActor, follower2, variables.RelationStateFollow, now))
	require.NoError(t, cache_service.UpdateRelationState(ctx, vipActor, follower3, variables.RelationStateFollow, now))

	vipEvt := redis.AsyncEvent{
		ID:     50002,
		Type:   redis.EntityRepost,
		Action: redis.ActionCreate,
		Payload: repost_models.RepostPayload{
			ID:             50002,
			UserID:         vipActor,
			OriginalPostID: postID,
			CreatedAt:      now,
		},
	}
	handleSocialFanOut(ctx, []redis.AsyncEvent{vipEvt})

	// VIP : ne doit PAS écrire dans FeedsMailbox de follower3
	mb3, err := redis.FeedsMailbox.ZRevRange(ctx, follower3, 0, -1)
	require.NoError(t, err)
	assert.NotContains(t, mb3, formatMailboxRepostMember(postID, 50002, vipActor))

	// VIP : DOIT injecter le tag technique `user:<vipActor>` dans TagPosts et PostVIPRepostTags
	vipTag := cache_service.FormatVIPRepostTag(vipActor)
	assert.Equal(t, "user:20002", vipTag)
	tagKey := variables.TagIndexSubKey(variables.NormalizeLangForCache(post.Lang), vipTag)
	tagMembers, err := redis.TagPosts.ZRevRange(ctx, tagKey, 0, -1)
	require.NoError(t, err)
	assert.Contains(t, tagMembers, "10001")

	// Annulation du repost VIP -> retrait propre du tag `user:<vipActor>`
	vipDelEvt := redis.AsyncEvent{
		ID:     50002,
		Type:   redis.EntityRepost,
		Action: redis.ActionDelete,
		Payload: repost_models.RepostPayload{
			ID:             50002,
			UserID:         vipActor,
			OriginalPostID: postID,
		},
	}
	handleSocialFanOut(ctx, []redis.AsyncEvent{vipDelEvt})

	tagMembersAfterDel, err := redis.TagPosts.ZRevRange(ctx, tagKey, 0, -1)
	require.NoError(t, err)
	assert.NotContains(t, tagMembersAfterDel, "10001")
}

func TestProcessRepostCleanup_PurgesOrphansAndVIPTags(t *testing.T) {
	test.SetupTestRedis(t)
	ctx := context.Background()

	const (
		repostID int64 = 77001
		userID   int64 = 77002
		postID   int64 = 77003
	)
	now := domain.NowMillis()
	post := post_models.PostPayload{
		ID:         postID,
		UserID:     999,
		Visibility: variables.PostVisibilityAll,
		Lang:       variables.DefaultContentLanguage,
		CreatedAt:  now,
	}
	require.NoError(t, cache_service.SetRepostInObjectCache(ctx, repost_models.RepostPayload{
		ID: repostID, UserID: userID, OriginalPostID: postID, CreatedAt: now,
	}))
	require.NoError(t, cache_service.AddRepostToUserIndex(ctx, userID, repostID, postID, now))
	require.NoError(t, cache_service.InjectVIPRepostTag(ctx, post, userID, now))
	require.True(t, cache_service.TryAddRepostIdempotency(ctx, postID, userID))

	_, cleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows(
			[]string{"repost_id", "user_id", "original_post_id"},
			[][]driver.Value{{repostID, userID, postID}},
		), nil
	}, nil)
	defer cleanup()

	processRepostCleanup(ctx)

	// Repost object supprimé de L1
	_, errObj := cache_service.GetRepostFromObjectCache(ctx, repostID)
	assert.Error(t, errObj)

	// user_reposts_index vidé pour cet utilisateur
	entries, errIdx := cache_service.GetUserRepostsCascade(ctx, userID, 0, 10, false)
	require.NoError(t, errIdx)
	assert.Empty(t, entries)

	// Tag VIP retiré
	vipTag := cache_service.FormatVIPRepostTag(userID)
	tagMembers, _ := redis.TagPosts.ZRevRange(ctx, variables.TagIndexSubKey(variables.NormalizeLangForCache(post.Lang), vipTag), 0, -1)
	assert.NotContains(t, tagMembers, "77003")
}

func TestRepostAndInteractionMappers_ViaRepostIDPropagation(t *testing.T) {
	viaID := int64(88888)

	// RepostMapper
	rm := getMapper(redis.EntityRepost)
	require.NotNil(t, rm)
	assert.Equal(t, "content.reposts", rm.TableName())
	assert.Len(t, rm.Columns(), 5)
	row, err := rm.ToRow(repost_models.RepostPayload{ID: 1, UserID: 2, OriginalPostID: 3, CreatedAt: 1000})
	require.NoError(t, err)
	require.Len(t, row, 5)
	assert.Nil(t, row[4])

	// LikeMapper avec via_repost_id
	lm := getMapper(redis.EntityLike)
	require.NotNil(t, lm)
	likeRow, err := lm.ToRow(like_models.LikePayload{ID: 10, TargetType: 0, TargetID: 3, UserID: 2, ViaRepostID: &viaID, CreatedAt: "2026-01-01T00:00:00Z"})
	require.NoError(t, err)
	require.Len(t, likeRow, 6)
	assert.Equal(t, viaID, likeRow[4])

	// CommentMapper avec via_repost_id
	cm := getMapper(redis.EntityComment)
	require.NotNil(t, cm)
	commentRow, err := cm.ToRow(comment_models.CommentPayload{ID: 11, PostID: 3, UserID: 2, Content: "hello", ViaRepostID: &viaID})
	require.NoError(t, err)
	require.Len(t, commentRow, 10)
	assert.Equal(t, viaID, commentRow[7])
}
