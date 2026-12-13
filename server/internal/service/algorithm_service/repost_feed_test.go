package algorithm_service

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseMailboxMemberFull_Formats(t *testing.T) {
	pid, aid, rid, isRep, ok := parseMailboxMemberFull("1001:r:9001:55")
	assert.True(t, ok)
	assert.True(t, isRep)
	assert.Equal(t, int64(1001), pid)
	assert.Equal(t, int64(9001), rid)
	assert.Equal(t, int64(55), aid)

	pid, aid, rid, isRep, ok = parseMailboxMemberFull("1001:42")
	assert.True(t, ok)
	assert.False(t, isRep)
	assert.Equal(t, int64(1001), pid)
	assert.Equal(t, int64(42), aid)
	assert.Equal(t, int64(0), rid)

	pid, aid, rid, isRep, ok = parseMailboxMemberFull("1001")
	assert.True(t, ok)
	assert.False(t, isRep)
	assert.Equal(t, int64(1001), pid)
	assert.Equal(t, int64(0), aid)
	assert.Equal(t, int64(0), rid)

	_, _, _, _, ok = parseMailboxMemberFull("invalid:r:abc:1")
	assert.False(t, ok)
}

func TestLoadSocialMailbox_DeduplicatesAndAggregatesMultiActorReposts(t *testing.T) {
	test.SetupTestRedis(t)
	ctx := context.Background()

	const (
		viewerID int64 = 500
		postA    int64 = 1000
		actorB1  int64 = 201
		actorB2  int64 = 202
		repost1  int64 = 9001
		repost2  int64 = 9002
	)

	t1 := domain.NowMillis() - 5000
	t2 := domain.NowMillis()

	// Deux abonnements (B1 et B2) ont republié le même post A
	require.NoError(t, redis.FeedsMailbox.ZAdd(ctx, viewerID, float64(t1), "1000:r:9001:201"))
	require.NoError(t, redis.FeedsMailbox.ZAdd(ctx, viewerID, float64(t2), "1000:r:9002:202"))

	basketA := newCandidateBasket(50, 42)
	added, err := loadSocialMailboxIntoBaskets(ctx, viewerID, 20, basketA)
	require.NoError(t, err)

	// Déduplication stricte sur post_id : postA apparaît exactement une seule fois
	assert.Equal(t, 1, added)
	require.Len(t, basketA.Items, 1)
	assert.Equal(t, postA, basketA.Items[0].PostID)

	// Agrégation multi-acteurs dans repost_context.reposted_by_user_ids
	rc, exists := basketA.RepostContexts[postA]
	require.True(t, exists)
	require.NotNil(t, rc)
	assert.ElementsMatch(t, []int64{actorB1, actorB2}, rc.RepostedByUserIDs)
	assert.Equal(t, repost2, rc.RepostID)
	assert.Equal(t, t2, rc.RepostedAt)
}

func TestBuildTagCloud_InjectsVIPRepostTag(t *testing.T) {
	test.SetupTestRedis(t)
	ctx := context.Background()

	const (
		viewerID int64 = 600
		vipID    int64 = 601
	)
	require.NoError(t, cache_service.UpdateRelationState(ctx, vipID, viewerID, variables.RelationStateFollow, domain.NowMillis()))

	cloud := buildTagCloud(ctx, viewerID, variables.DefaultContentLanguage)
	assert.GreaterOrEqual(t, cloud["user_601"], 1.0)
	assert.GreaterOrEqual(t, cloud["user:601"], 1.0)
}
