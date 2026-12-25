package media_service_test

import (
	"context"
	"math"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	infraMinio "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/minio"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMediaServices_ValidationAndIAScorePersistence(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))

	ctx := context.Background()

	// Invalid RegisterUploadedMediaInput never touches Redis
	err := media_service.RegisterUploadedMediaFromServerless(ctx, media_service.RegisterUploadedMediaInput{
		OwnerID: 0, MediaID: 100, InitialVisibility: variables.MediaVisibilityPending, IAScore: 0.1,
	})
	var appErr *numan_error.AppError
	require.ErrorAs(t, err, &appErr)
	assert.Equal(t, http.StatusUnauthorized, appErr.HTTPStatus)

	err = media_service.RegisterUploadedMediaFromServerless(ctx, media_service.RegisterUploadedMediaInput{
		OwnerID: 10, MediaID: 0, InitialVisibility: variables.MediaVisibilityPending, IAScore: 0.1,
	})
	require.ErrorAs(t, err, &appErr)
	assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)

	err = media_service.RegisterUploadedMediaFromServerless(ctx, media_service.RegisterUploadedMediaInput{
		OwnerID: 10, MediaID: 100, InitialVisibility: 999, IAScore: 0.1,
	})
	require.ErrorAs(t, err, &appErr)
	assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)

	err = media_service.RegisterUploadedMediaFromServerless(ctx, media_service.RegisterUploadedMediaInput{
		OwnerID: 10, MediaID: 100, InitialVisibility: variables.MediaVisibilityPending, IAScore: math.NaN(),
	})
	require.ErrorAs(t, err, &appErr)
	assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)

	keys, errKeys := repoRedis.ScanKeys(ctx, "*", 200)
	require.NoError(t, errKeys)
	assert.Empty(t, keys)

	// Invalid SignMediaInput never touches Redis
	_, errSign := media_service.GetSignedURLForClient(ctx, 10, media_models.SignMediaInput{
		MediaID:        100,
		PostID:         1,
		ConversationID: 2,
	})
	require.ErrorAs(t, errSign, &appErr)
	assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
	assert.Equal(t, "AMBIGUOUS_CONTEXT", appErr.Code)

	_, errSign = media_service.GetSignedURLForClient(ctx, 10, media_models.SignMediaInput{MediaID: 0})
	require.ErrorAs(t, errSign, &appErr)
	assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)

	// Valid registration persists IAScore into L1 MediaPayload
	sha := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	require.NoError(t, media_service.RegisterUploadedMediaFromServerless(ctx, media_service.RegisterUploadedMediaInput{
		OwnerID: 55, MediaID: 777, SHA256: sha, StoragePath: "blobs/v1/aa/aa/" + sha + ".avif",
		SizeBytes: 128, Format: "avif", Width: 8, Height: 8, InitialVisibility: variables.MediaVisibilityPending, IAScore: 0.42,
	}))
	cached, errGet := object_cache_service.GetMediaFromObjectCache(ctx, 777)
	require.NoError(t, errGet)
	assert.InDelta(t, 0.42, cached.IAScore, 0.0001)
}

func TestMediaServices_ErrorPropagationNoDoubleWrap(t *testing.T) {
	fakeRedis := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))

	ctx := context.Background()

	// 1. RegisterUploadedMediaFromServerless: EnqueueDB failure propagates AppError without double-wrapping
	sha := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	fakeRedis.SetFailCmd("RPUSH", numan_error.New("queue down"))
	errUpload := media_service.RegisterUploadedMediaFromServerless(ctx, media_service.RegisterUploadedMediaInput{
		OwnerID: 55, MediaID: 888, SHA256: sha, StoragePath: "blobs/v1/bb/bb/" + sha + ".avif",
		SizeBytes: 128, Format: "avif", Width: 8, Height: 8, InitialVisibility: variables.MediaVisibilityPending, IAScore: 0.2,
	})
	fakeRedis.SetFailCmd("RPUSH", nil)
	require.Error(t, errUpload)
	uploadAppErr, ok := numan_error.AsAppError(errUpload)
	require.True(t, ok)
	_, nestedUpload := numan_error.AsAppError(uploadAppErr.Unwrap())
	assert.False(t, nestedUpload, "EnqueueDB AppError must not be double-wrapped")

	// 2. ActivateMediaBatch: EnqueueDB failure propagates AppError without double-wrapping
	now := domain.NowMillis()
	require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
		ID:          9901,
		OwnerID:     55,
		StoragePath: "users/55/media/9901.avif",
		Visibility:  variables.MediaVisibilityPending,
		CreatedAt:   now,
		UpdatedAt:   now,
	}))
	fakeRedis.SetFailCmd("RPUSH", numan_error.New("queue down"))
	errAct := media_service.ActivateMediaBatch(ctx, []int64{9901}, 55)
	fakeRedis.SetFailCmd("RPUSH", nil)
	require.Error(t, errAct)
	actAppErr, ok := numan_error.AsAppError(errAct)
	require.True(t, ok)
	_, nestedAct := numan_error.AsAppError(actAppErr.Unwrap())
	assert.False(t, nestedAct, "ActivateMediaBatch must not double-wrap EnqueueDB AppError")

	// 3. GetSignedURLForClient & GenerateMediaViewCascade: L3 404 propagates without double-wrapping
	_, cleanupDB := test.SetupMockDB(t, nil, nil)
	defer cleanupDB()

	_, errSignMissing := media_service.GetSignedURLForClient(ctx, 55, media_models.SignMediaInput{MediaID: 77777})
	require.Error(t, errSignMissing)
	signAppErr, ok := numan_error.AsAppError(errSignMissing)
	require.True(t, ok)
	assert.Equal(t, http.StatusNotFound, signAppErr.HTTPStatus)
	_, nestedSign := numan_error.AsAppError(signAppErr.Unwrap())
	assert.False(t, nestedSign, "GetSignedURLForClient must not double-wrap getMediaCascade AppError")

	_, errViewMissing := media_service.GenerateMediaViewCascade(ctx, 77778, 55, 0, 55)
	require.Error(t, errViewMissing)
	viewAppErr, ok := numan_error.AsAppError(errViewMissing)
	require.True(t, ok)
	assert.Equal(t, http.StatusNotFound, viewAppErr.HTTPStatus)
	_, nestedView := numan_error.AsAppError(viewAppErr.Unwrap())
	assert.False(t, nestedView, "GenerateMediaViewCascade must not double-wrap getMediaCascade AppError")

	// 4. RemovePhysicalMedia with nil MinioClient returns typed AppError with cause
	infraMinio.MinioClient = nil
	errRm := media_service.RemovePhysicalMedia(ctx, "users/55/media/missing.avif")
	require.Error(t, errRm)
	rmAppErr, ok := numan_error.AsAppError(errRm)
	require.True(t, ok)
	assert.Equal(t, http.StatusInternalServerError, rmAppErr.HTTPStatus)
	assert.NotNil(t, rmAppErr.Unwrap())
}
