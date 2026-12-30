package redis_test

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReportPipeline_Wave1AndPersistAndShadowban(t *testing.T) {
	mr := test.SetupTestRedis(t)
	ctx := context.Background()

	// Seed caller & target user in UsersLite and one aggregator
	require.NoError(t, repoRedis.UsersLite.SetObjectInt64(ctx, 10, lite_models.UserLiteRequest{
		ID: 10, Username: "caller", TrustScore: 0.85, Grade: 1,
	}))
	require.NoError(t, repoRedis.UsersLite.SetObjectInt64(ctx, 20, lite_models.UserLiteRequest{
		ID: 20, Username: "target", TrustScore: 0.40, Grade: 2,
	}))

	type sampleAgg struct {
		ReportID int64 `msgpack:"report_id"`
		Count    int   `msgpack:"report_count"`
	}
	require.NoError(t, repoRedis.ReportAggregators.SetManyCompositeInt64Slice(ctx, 5, []repoRedis.CompositeInt64Item{
		{ID: 20, Data: sampleAgg{ReportID: 555, Count: 2}},
	}))

	wave1, ok := repoRedis.ReadReportWave1Core(ctx, 10, 5, []int64{20, 21}, true)
	require.True(t, ok)
	assert.True(t, wave1.CallerFound)
	assert.Equal(t, []bool{true, false}, wave1.TargetUsersFound)
	assert.Equal(t, []bool{true, false}, wave1.AggsFound)

	var decodedAgg sampleAgg
	require.NoError(t, repoRedis.UnmarshalMsgPackString(wave1.AggsRaw[0], &decodedAgg))
	assert.Equal(t, int64(555), decodedAgg.ReportID)
	assert.Equal(t, 2, decodedAgg.Count)

	// PersistReportWithAggregatorsAndEnqueue writes aggregators, ticket, ZSET queue, and Write-Behind event in 1 pipeline
	ticket := &moderation_models.ModerationTicketRecord{
		ReportID:      7001,
		TargetType:    variables.ReportTargetPost,
		TargetID:      9001,
		Category:      variables.ReportCatSpam,
		State:         variables.ReportStatePending,
		PriorityScore: 4.5,
		ReporterIDs:   []int64{10},
	}
	aggErr, ticketErr, queueErr, enqueueErr := repoRedis.PersistReportWithAggregatorsAndEnqueue(
		ctx,
		0,
		[]repoRedis.CompositeInt64Item{{ID: 9001, Data: sampleAgg{ReportID: 7001, Count: 1}}},
		7001,
		ticket,
		variables.ModerationQueueActive,
		4.5,
		0,
		repoRedis.EntityReport,
		repoRedis.ActionCreate,
		map[string]any{"id": int64(7001)},
		repoRedis.TargetPostgres,
	)
	require.NoError(t, aggErr)
	require.NoError(t, ticketErr)
	require.NoError(t, queueErr)
	require.NoError(t, enqueueErr)

	var storedAgg sampleAgg
	require.NoError(t, repoRedis.ReportAggregators.GetObjectCompositeInt64(ctx, 0, 9001, &storedAgg))
	assert.Equal(t, int64(7001), storedAgg.ReportID)

	var storedTicket moderation_models.ModerationTicketRecord
	require.NoError(t, repoRedis.ModerationTickets.GetObjectInt64(ctx, 7001, &storedTicket))
	assert.Equal(t, int64(7001), storedTicket.ReportID)

	zItems, errZ := repoRedis.ModerationQueues.ZRevRangeWithScores(ctx, variables.ModerationQueueActive, 0, -1)
	require.NoError(t, errZ)
	require.Len(t, zItems, 1)
	assert.Equal(t, "7001", zItems[0].Member)

	events := test.ReadWriteBehindEvents(t, mr)
	require.NotEmpty(t, events)

	// ShadowbanObjectCachePipeline updates posts, removes from timeline, and updates media in 1 pipeline
	require.NoError(t, repoRedis.UserTimeline.ZAdd(ctx, int64(30), 1000, "9001"))
	postErr, timelineErr, mediaErr := repoRedis.ShadowbanObjectCachePipeline(
		ctx,
		[]repoRedis.ShadowbanPostWrite{{
			PostID: 9001,
			UserID: 30,
			Post:   post_models.PostPayload{ID: 9001, UserID: 30, Visibility: variables.PostVisibilityQuarantine},
		}},
		[]repoRedis.ShadowbanMediaWrite{{
			MediaID: 8001,
			Media:   media_models.MediaPayload{ID: 8001, OwnerID: 30, Visibility: variables.MediaVisibilityQuarantine},
		}},
	)
	require.NoError(t, postErr)
	require.NoError(t, timelineErr)
	require.NoError(t, mediaErr)

	var updatedPost post_models.PostPayload
	require.NoError(t, repoRedis.Posts.GetObjectInt64(ctx, 9001, &updatedPost))
	assert.Equal(t, variables.PostVisibilityQuarantine, updatedPost.Visibility)

	var updatedMedia media_models.MediaPayload
	require.NoError(t, repoRedis.Media.GetObjectInt64(ctx, 8001, &updatedMedia))
	assert.Equal(t, variables.MediaVisibilityQuarantine, updatedMedia.Visibility)

	tl, errTL := repoRedis.UserTimeline.ZRevRange(ctx, int64(30), 0, -1)
	require.NoError(t, errTL)
	assert.Empty(t, tl)
}
