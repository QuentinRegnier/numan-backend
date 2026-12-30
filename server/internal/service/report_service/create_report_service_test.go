package report_service

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/report_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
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

func TestSubmitReport_Batch20DistinctAuthorsMediaAndShadowban(t *testing.T) {
	mr := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	// VIP reporter (0.95)
	require.NoError(t, redis.UsersLite.SetObjectInt64(ctx, 1001, lite_models.UserLiteRequest{
		ID: 1001, Username: "vip_caller", TrustScore: 0.95, Grade: 2,
	}))

	targetIDs := make([]int64, 0, 20)
	for i := 0; i < 20; i++ {
		authorID := int64(2000 + i)
		postID := int64(50000 + i)
		mediaID := int64(60000 + i)

		require.NoError(t, redis.UsersLite.SetObjectInt64(ctx, authorID, lite_models.UserLiteRequest{
			ID: authorID, Username: "author", TrustScore: 0.20,
		}))
		require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
			ID:         postID,
			UserID:     authorID,
			Content:    "batch post",
			MediaIDs:   []int64{mediaID},
			Visibility: variables.PostVisibilityAll,
			IAScoreMax: 0,
		}))
		if i == 5 {
			require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
				ID:          mediaID,
				OwnerID:     authorID,
				StoragePath: "posts/5.avif",
				Visibility:  variables.MediaVisibilityPublic,
				IAScore:     0.88,
			}))
		}
		targetIDs = append(targetIDs, postID)
	}

	err := SubmitReport(ctx, 1001, report_models.CreateReportInput{
		TargetType: variables.ReportTargetPost,
		TargetIDs:  targetIDs,
		Category:   variables.ReportCatSpam,
		Reason:     "spam wave",
	})
	require.NoError(t, err)

	// All 20 posts must be shadowbanned in L1
	for _, pid := range targetIDs {
		p, errP := object_cache_service.GetPostFromObjectCache(ctx, pid)
		require.NoError(t, errP)
		assert.Equal(t, variables.PostVisibilityQuarantine, p.Visibility)
	}

	// Media 60005 loaded from L1 must also be quarantined in L1
	med, errM := object_cache_service.GetMediaFromObjectCache(ctx, 60005)
	require.NoError(t, errM)
	assert.Equal(t, variables.MediaVisibilityQuarantine, med.Visibility)

	// Verify report payload enqueued has max IA score 0.88 from batch media lookup
	events := test.ReadWriteBehindEvents(t, mr)
	var foundReport bool
	for _, evt := range events {
		if evt.Type == redis.EntityReport && evt.Action == redis.ActionCreate {
			foundReport = true
			payloadMap, ok := evt.Payload.(map[string]any)
			require.True(t, ok)
			iaNum, okIA := payloadMap["ia_score_max"].(json.Number)
			require.True(t, okIA)
			iaVal, errIA := iaNum.Float64()
			require.NoError(t, errIA)
			assert.InDelta(t, 0.88, iaVal, 1e-6)

			ownerNum, okOwner := payloadMap["target_owner_id"].(json.Number)
			require.True(t, okOwner)
			ownerVal, errOwner := ownerNum.Int64()
			require.NoError(t, errOwner)
			assert.Equal(t, int64(2000), ownerVal)
		}
	}
	assert.True(t, foundReport, "expected EntityReport create event in write-behind queue")
}

func TestGetUsersTrustAndGradeSlice_EndToEndCascade(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	require.NoError(t, redis.UsersLite.SetObjectInt64(ctx, 1, lite_models.UserLiteRequest{
		ID: 1, Username: "u1", TrustScore: 0.91, Grade: 2,
	}))
	require.NoError(t, redis.UsersAuth.SetObjectInt64(ctx, 2, auth_models.UserPayload{
		ID: 2, Username: "u2", TrustScore: 0.64, Grade: 1,
	}))

	_, cleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows(
			[]string{"id", "trust_score", "grade", "banned"},
			[][]driver.Value{
				{int64(3), float64(0.35), int64(0), false},
			},
		), nil
	}, nil)
	defer cleanup()

	users, okFlags := cache_service.GetUsersTrustAndGradeSlice(ctx, []int64{1, 2, 3, 4})
	require.Equal(t, []bool{true, true, true, false}, okFlags)
	assert.InDelta(t, 0.91, users[0].TrustScore, 1e-9)
	assert.Equal(t, 2, users[0].Grade)
	assert.InDelta(t, 0.64, users[1].TrustScore, 1e-9)
	assert.Equal(t, 1, users[1].Grade)
	assert.InDelta(t, 0.35, users[2].TrustScore, 1e-9)
	assert.Equal(t, 0, users[2].Grade)
}
