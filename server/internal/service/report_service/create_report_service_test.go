package report_service

import (
	"context"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/report_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSubmitReport_WeightedImpactAndPreventiveShadowban(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	// Seed VIP (0.90) and Newbie (0.20)
	vip := lite_models.UserLiteRequest{ID: 1, Username: "vip", TrustScore: 0.90}
	newbie := lite_models.UserLiteRequest{ID: 2, Username: "newbie", TrustScore: 0.20}
	require.NoError(t, redis.UsersLite.SetObject(ctx, vip.ID, vip))
	require.NoError(t, redis.UsersLite.SetObject(ctx, newbie.ID, newbie))

	// Seed a public post (Visibility = 0) authored by Newbie
	post := post_models.PostPayload{
		ID:         500,
		UserID:     newbie.ID,
		Content:    "Suspect post",
		Visibility: variables.PostVisibilityAll,
	}
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post))

	// VIP signals Newbie's post -> Impact = 0.90 - 0.20 = 0.70 (> 0.40) -> Immediate Shadowban (Visibility = 3)
	err := SubmitReport(ctx, vip.ID, report_models.CreateReportInput{
		TargetType: variables.ReportTargetPost,
		TargetIDs:  []int64{500},
		Category:   variables.ReportCatIllegalContent,
		Reason:     "Contenu interdit",
	})
	require.NoError(t, err)

	updatedPost, errCache := object_cache_service.GetPostFromObjectCache(ctx, 500)
	require.NoError(t, errCache)
	assert.Equal(t, variables.PostVisibilityQuarantine, updatedPost.Visibility)
}

func TestSubmitReport_PropagatesEnqueueDBErrorWithoutDoubleWrapping(t *testing.T) {
	mr := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	// Force RPUSH failure so EnqueueDB returns an *AppError.
	mr.SetFailCmd("RPUSH", numan_error.New("redis rpush unavailable"))

	err := SubmitReport(ctx, 1, report_models.CreateReportInput{
		TargetType: variables.ReportTargetPost,
		TargetIDs:  []int64{500},
		Category:   variables.ReportCatSpam,
		Reason:     "Spam",
	})
	require.Error(t, err)

	appErr, ok := numan_error.AsAppError(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusInternalServerError, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeInternalError, appErr.Code)
	assert.NotNil(t, appErr.Unwrap())
	nestedErr, nested := numan_error.AsAppError(appErr.Unwrap())
	assert.False(t, nested, "EnqueueDB AppError must not be double-wrapped")
	assert.Nil(t, nestedErr)
}

func TestSubmitReport_ThreeStandardReportsTriggerPreventiveShadowbanAndCrowdAccumulation(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	// Seed standard author (0.55) and 3 standard reporters (0.50) -> neutral impact (-0.05)
	author := lite_models.UserLiteRequest{ID: 10, Username: "author", TrustScore: 0.55}
	require.NoError(t, redis.UsersLite.SetObject(ctx, author.ID, author))
	for _, rID := range []int64{11, 12, 13} {
		require.NoError(t, redis.UsersLite.SetObject(ctx, rID, lite_models.UserLiteRequest{
			ID:         rID,
			Username:   "std_reporter",
			TrustScore: 0.50,
		}))
	}

	post := post_models.PostPayload{
		ID:         600,
		UserID:     author.ID,
		Content:    "Borderline post",
		Visibility: variables.PostVisibilityAll,
	}
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post))

	// Reports 1 & 2: post must remain public (neutral impact, < 3 reports)
	for _, rID := range []int64{11, 12} {
		require.NoError(t, SubmitReport(ctx, rID, report_models.CreateReportInput{
			TargetType: variables.ReportTargetPost,
			TargetIDs:  []int64{600},
			Category:   variables.ReportCatSpam,
			Reason:     "Spam",
		}))
		p, errCache := object_cache_service.GetPostFromObjectCache(ctx, 600)
		require.NoError(t, errCache)
		assert.Equal(t, variables.PostVisibilityAll, p.Visibility, "post should remain visible before 3rd standard report")
	}

	// Report 3: triggers preventive shadowban (Visibility = Quarantine)
	require.NoError(t, SubmitReport(ctx, 13, report_models.CreateReportInput{
		TargetType: variables.ReportTargetPost,
		TargetIDs:  []int64{600},
		Category:   variables.ReportCatSpam,
		Reason:     "Spam",
	}))
	updatedPost, errCache := object_cache_service.GetPostFromObjectCache(ctx, 600)
	require.NoError(t, errCache)
	assert.Equal(t, variables.PostVisibilityQuarantine, updatedPost.Visibility)

	// Verify queue scores reflect monotonic crowd accumulation across the 3 tickets
	zItems, errZ := redis.ModerationQueues.ZRevRangeWithScores(ctx, variables.ModerationQueueActive, 0, -1)
	require.NoError(t, errZ)
	require.Len(t, zItems, 3)
	assert.Greater(t, zItems[0].Score, zItems[1].Score, "3rd report crowd score must exceed 2nd")
	assert.Greater(t, zItems[1].Score, zItems[2].Score, "2nd report crowd score must exceed 1st")
}

func TestSubmitReport_ThreeQuarantinedTrollsDoNotShadowbanVIP(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	vip := lite_models.UserLiteRequest{ID: 20, Username: "vip_author", TrustScore: 0.90}
	require.NoError(t, redis.UsersLite.SetObject(ctx, vip.ID, vip))
	for _, rID := range []int64{21, 22, 23} {
		require.NoError(t, redis.UsersLite.SetObject(ctx, rID, lite_models.UserLiteRequest{
			ID:         rID,
			Username:   "troll",
			TrustScore: 0.20,
		}))
	}

	post := post_models.PostPayload{
		ID:         700,
		UserID:     vip.ID,
		Content:    "VIP post",
		Visibility: variables.PostVisibilityAll,
	}
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post))

	for _, rID := range []int64{21, 22, 23} {
		require.NoError(t, SubmitReport(ctx, rID, report_models.CreateReportInput{
			TargetType: variables.ReportTargetPost,
			TargetIDs:  []int64{700},
			Category:   variables.ReportCatSpam,
			Reason:     "Troll report",
		}))
	}

	p, errCache := object_cache_service.GetPostFromObjectCache(ctx, 700)
	require.NoError(t, errCache)
	assert.Equal(t, variables.PostVisibilityAll, p.Visibility, "quarantined trolls must not trigger preventive shadowban on VIP")
}
