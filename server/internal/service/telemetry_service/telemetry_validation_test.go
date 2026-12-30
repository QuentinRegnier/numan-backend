package telemetry_service_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	json "github.com/goccy/go-json"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/telemetry_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/telemetry_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProcessSyncTelemetry_ValidationAndSideEffectGuard(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	var validInput telemetry_models.SyncTelemetryInput
	validInput.Payload.SchemaVersion = 1
	validInput.Payload.Vector.Dims = variables.VectorDimTotal
	validInput.Payload.Vector.Values = make([]float32, variables.VectorDimTotal)
	validInput.Payload.Meta.ConfidenceScore = 0.2
	validInput.Payload.Meta.ClientUpdatedAt = 1700000000000
	validInput.Payload.TopTags = []string{"go"}
	validInput.Payload.Telemetry = []telemetry_models.TelemetryEvent{
		{PostID: 1001, DwellTimeMs: 2500, IsClicked: true},
	}

	// Unauthenticated callerID <= 0
	_, err := telemetry_service.ProcessSyncTelemetry(ctx, 0, validInput)
	var appErr *numan_error.AppError
	require.ErrorAs(t, err, &appErr)
	assert.Equal(t, http.StatusUnauthorized, appErr.HTTPStatus)

	// Invalid vector dimensions
	badVec := validInput
	badVec.Payload.Vector.Values = []float32{0.1, 0.2}
	_, err = telemetry_service.ProcessSyncTelemetry(ctx, 10, badVec)
	require.ErrorAs(t, err, &appErr)
	assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)

	// Invalid telemetry event (negative dwell time)
	badEvent := validInput
	badEvent.Payload.Telemetry = []telemetry_models.TelemetryEvent{{PostID: 1001, DwellTimeMs: -50}}
	_, err = telemetry_service.ProcessSyncTelemetry(ctx, 10, badEvent)
	require.ErrorAs(t, err, &appErr)
	assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)

	keys, errKeys := repoRedis.ScanKeys(ctx, "*", 200)
	require.NoError(t, errKeys)
	assert.Empty(t, keys)

	// Valid request succeeds and writes telemetry profile & queue entry
	out, errValid := telemetry_service.ProcessSyncTelemetry(ctx, 10, validInput)
	require.NoError(t, errValid)
	assert.Equal(t, "accepted", out.Status)

	keysAfter, errKeysAfter := repoRedis.ScanKeys(ctx, "*", 200)
	require.NoError(t, errKeysAfter)
	assert.NotEmpty(t, keysAfter)
}

func TestProcessSyncTelemetry_ServerNewerAndEnqueueError(t *testing.T) {
	srv := test.SetupTestRedis(t)
	ctx := context.Background()

	var newerInput telemetry_models.SyncTelemetryInput
	newerInput.Payload.SchemaVersion = 1
	newerInput.Payload.Vector.Dims = variables.VectorDimTotal
	newerInput.Payload.Vector.Values = make([]float32, variables.VectorDimTotal)
	newerInput.Payload.Meta.ConfidenceScore = variables.TrustScoreInitial
	newerInput.Payload.Meta.ClientUpdatedAt = 1700000005000
	newerInput.Payload.TopTags = []string{"go"}
	newerInput.Payload.Telemetry = []telemetry_models.TelemetryEvent{
		{PostID: 2001, DwellTimeMs: 2500, IsClicked: true},
	}

	out, err := telemetry_service.ProcessSyncTelemetry(ctx, 42, newerInput)
	require.NoError(t, err)
	assert.Equal(t, "accepted", out.Status)

	// Older client timestamp -> server_newer conflict resolution
	olderInput := newerInput
	olderInput.Payload.Meta.ClientUpdatedAt = 1700000001000
	olderInput.Payload.Telemetry = nil
	outOlder, errOlder := telemetry_service.ProcessSyncTelemetry(ctx, 42, olderInput)
	require.NoError(t, errOlder)
	assert.Equal(t, "server_newer", outOlder.Status)
	assert.True(t, outOlder.NeedUpdate)
	assert.Equal(t, int64(1700000005000), outOlder.ServerUpdated)

	// Redis EnqueueDB failure -> returns single-wrapped AppError without losing underlying error
	srv.SetFailCmd("RPUSH", numan_error.New("simulated redis rpush error"))
	_, errQueue := telemetry_service.ProcessSyncTelemetry(ctx, 42, newerInput)
	var appErr *numan_error.AppError
	require.ErrorAs(t, errQueue, &appErr)
	assert.Equal(t, http.StatusInternalServerError, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeInternalError, appErr.Code)
	require.NotNil(t, appErr.Unwrap())
	inner, innerIsAppErr := numan_error.AsAppError(appErr.Unwrap())
	assert.False(t, innerIsAppErr, "AppError must not double-wrap another AppError: %v", inner)
}

func TestProcessSyncTelemetry_BatchPipelineViewsTagsAndFeedInvalidation(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()
	nowMs := domain.NowMillis()
	const callerID int64 = 77

	oldVec := make([]float32, variables.VectorDimTotal)
	oldVec[0] = 0.1
	newVec := make([]float32, variables.VectorDimTotal)
	newVec[0] = 0.9 // Euclidean delta = 0.8 > TDDDeltaInvalid (0.15) -> must invalidate FeedsPersonalized

	require.NoError(t, repoRedis.UsersLite.SetObjectInt64(ctx, callerID, lite_models.UserLiteRequest{
		ID: callerID, Username: "bob", TrustScore: 0.8,
	}))
	require.NoError(t, cache_service.SetTelemetryProfile(ctx, callerID, lite_models.TelemetryProfileLite{
		Vector:          oldVec,
		TopTags:         []string{"go"},
		ConfidenceScore: 0.8,
		TimestampMs:     nowMs - 5000,
		LangWeights:     user_settings_models.DefaultLangWeights(variables.LangFR),
	}))
	require.NoError(t, object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{
		ID:                   7701,
		UserID:               callerID,
		DisplayAndContent:    user_settings_models.DisplayAndContentSettings{Language: variables.LangFR},
		TelemetryVector:      oldVec,
		TelemetryTimestamp:   nowMs - 5000,
		TelemetryLangWeights: user_settings_models.DefaultLangWeights(variables.LangFR),
	}))
	require.NoError(t, repoRedis.FeedsPersonalized.SetPrimitive(ctx, callerID, "cached_feed"))

	postVec := make([]float32, variables.VectorDimTotal)
	postVec[3] = 0.42
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID:               9001,
		UserID:           201,
		Content:          "Post cognitif avec hashtags",
		Hashtags:         []string{"#Golng", "Café"},
		IndirectHashtags: []string{"systems"},
		Visibility:       variables.PostVisibilityAll,
		ViewCount:        10,
		LikeCount:        5,
		Vector:           postVec,
		Lang:             variables.LangEN,
		CreatedAt:        nowMs - 2000,
	}))
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID:         9002,
		UserID:     202,
		Content:    "Post ghost scroll",
		Visibility: variables.PostVisibilityAll,
		ViewCount:  4,
		Lang:       variables.LangES,
		CreatedAt:  nowMs - 2000,
	}))
	require.NoError(t, repoRedis.HashtagCanon.HSet(ctx, variables.HashtagCanonSubKey(variables.LangEN), "golng", "golang"))

	var input telemetry_models.SyncTelemetryInput
	input.Payload.SchemaVersion = 1
	input.Payload.Vector.Dims = variables.VectorDimTotal
	input.Payload.Vector.Values = newVec
	input.Payload.Meta.ConfidenceScore = 0.8
	input.Payload.Meta.ClientUpdatedAt = nowMs
	input.Payload.TopTags = []string{"golang", "perf"}
	input.Payload.Telemetry = []telemetry_models.TelemetryEvent{
		{PostID: 9001, DwellTimeMs: 2500, IsClicked: true},
		{PostID: 9001, DwellTimeMs: 3000, DeepScroll: true}, // duplicate post_id -> ViewCount +2
		{PostID: 9002, DwellTimeMs: 150},                    // ghost scroll -> ViewCount unchanged
	}

	out, err := telemetry_service.ProcessSyncTelemetry(ctx, callerID, input)
	require.NoError(t, err)
	assert.Equal(t, "accepted", out.Status)
	assert.False(t, out.NeedUpdate)

	// 1. FeedsPersonalized invalidated synchronously because delta 0.8 > 0.15
	feedExists, err := repoRedis.FeedsPersonalized.ExistsInt64(ctx, callerID)
	require.NoError(t, err)
	assert.False(t, feedExists, "FeedsPersonalized must be invalidated when vector delta exceeds threshold")

	// 1b. NL-5: HTTP path offloads view evaluation onto persistent WorkerQueueTelemetryViews
	rawJob, errPop := repoRedis.WorkerQueue.BLPop(ctx, variables.WorkerQueueTelemetryViews, time.Second)
	require.NoError(t, errPop, "ProcessSyncTelemetry must enqueue a persistent view job onto WorkerQueueTelemetryViews")
	var job telemetry_models.TelemetryViewJobPayload
	require.NoError(t, json.Unmarshal([]byte(rawJob), &job))
	assert.Equal(t, callerID, job.CallerID)
	assert.Len(t, job.Events, 3)

	// Execute the worker job processor and verify full lossless analytics + MOST re-evaluation
	require.NoError(t, telemetry_service.ProcessTelemetryViewJob(ctx, job))

	// 2. Cognitive post ViewCount incremented by +2 while preserving Vector & Content intact
	p1, err := object_cache_service.GetPostFromObjectCache(ctx, 9001)
	require.NoError(t, err)
	assert.Equal(t, 12, p1.ViewCount)
	assert.Equal(t, "Post cognitif avec hashtags", p1.Content)
	assert.Equal(t, postVec, p1.Vector)

	// 3. Ghost scroll post ViewCount untouched
	p2, err := object_cache_service.GetPostFromObjectCache(ctx, 9002)
	require.NoError(t, err)
	assert.Equal(t, 4, p2.ViewCount)

	// 4. Canonicalized tag ("golng" -> "golang") and transliterated tag ("Café" -> "cafe") indexed in TagPosts
	scCanon, err := repoRedis.TagPosts.ZScore(ctx, variables.TagIndexSubKey(variables.LangEN, "golang"), "9001")
	require.NoError(t, err)
	assert.Greater(t, scCanon, 0.0)
	scAscii, err := repoRedis.TagPosts.ZScore(ctx, variables.TagIndexSubKey(variables.LangEN, "cafe"), "9001")
	require.NoError(t, err)
	assert.Greater(t, scAscii, 0.0)

	// 5. LangWeights updated on profile (EN boosted by cognitive reads, ES penalized by ghost scroll)
	prof, err := cache_service.GetTelemetryProfile(ctx, callerID)
	require.NoError(t, err)
	defaultWeights := user_settings_models.DefaultLangWeights(variables.LangFR)
	assert.Greater(t, prof.LangWeights[variables.LangEN], defaultWeights[variables.LangEN])
	assert.Less(t, prof.LangWeights[variables.LangES], defaultWeights[variables.LangES])
}
