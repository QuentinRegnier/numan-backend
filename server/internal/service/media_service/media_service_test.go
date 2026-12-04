package media_service_test

import (
	"context"
	"database/sql/driver"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

func TestActivateMediaBatch_OnboardingQuarantineVsEstablished(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	newUser := int64(101)
	establishedUser := int64(202)
	now := domain.NowMillis()

	// 1. Nouvel utilisateur (T = 0.20 < 0.40)
	require.NoError(t, redis.UsersLite.SetObject(ctx, newUser, lite_models.UserLiteRequest{
		ID:         newUser,
		Username:   "new_user",
		TrustScore: 0.20,
	}))

	// 2. Utilisateur établi (T = 0.85 >= 0.40)
	require.NoError(t, redis.UsersLite.SetObject(ctx, establishedUser, lite_models.UserLiteRequest{
		ID:         establishedUser,
		Username:   "established_user",
		TrustScore: 0.85,
	}))

	mediaNewUser := media_models.MediaPayload{
		ID:          1001,
		OwnerID:     newUser,
		StoragePath: "users/101/media/1001.avif",
		Visibility:  variables.MediaVisibilityPending,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, mediaNewUser))

	mediaEstablished := media_models.MediaPayload{
		ID:          2001,
		OwnerID:     establishedUser,
		StoragePath: "users/202/media/2001.avif",
		Visibility:  variables.MediaVisibilityPending,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, mediaEstablished))

	// Activation média pour nouvel utilisateur -> doit être placé en Quarantaine (Visibility = 2)
	errNew := media_service.ActivateMediaBatch(ctx, []int64{mediaNewUser.ID}, newUser)
	require.NoError(t, errNew)

	activatedNew, errGetNew := object_cache_service.GetMediaFromObjectCache(ctx, mediaNewUser.ID)
	require.NoError(t, errGetNew)
	assert.Equal(t, variables.MediaVisibilityQuarantine, int(activatedNew.Visibility),
		"Le média d'un nouvel utilisateur (T < 0.40) doit être placé en Quarantaine (Visibility = 2)")

	// Activation média pour utilisateur établi -> doit être activé en Public (Visibility = 1)
	errEst := media_service.ActivateMediaBatch(ctx, []int64{mediaEstablished.ID}, establishedUser)
	require.NoError(t, errEst)

	activatedEst, errGetEst := object_cache_service.GetMediaFromObjectCache(ctx, mediaEstablished.ID)
	require.NoError(t, errGetEst)
	assert.Equal(t, variables.MediaVisibilityPublic, int(activatedEst.Visibility),
		"Le média d'un utilisateur établi (T >= 0.40) doit être activé en Public (Visibility = 1)")

	// Zero-Trust : Tentative d'activation par un utilisateur non-propriétaire -> 403 Forbidden
	errForbidden := media_service.ActivateMediaBatch(ctx, []int64{mediaEstablished.ID}, newUser)
	require.Error(t, errForbidden)
	var appErr *numan_error.AppError
	require.ErrorAs(t, errForbidden, &appErr)
	assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)
}

func TestGenerateMediaViewCascade_AccessControl(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	now := domain.NowMillis()

	// 1. Média en quarantaine (Visibility = 2)
	quarantineMedia := media_models.MediaPayload{
		ID:          3001,
		OwnerID:     500,
		StoragePath: "users/500/media/quarantine.avif",
		Visibility:  variables.MediaVisibilityQuarantine,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, quarantineMedia))

	// 2. Média rejeté par la modération (Visibility = -2)
	rejectedMedia := media_models.MediaPayload{
		ID:          3002,
		OwnerID:     500,
		StoragePath: "users/500/media/rejected.avif",
		Visibility:  variables.MediaVisibilityRejected,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, rejectedMedia))

	// 3. Média public (Visibility = 1)
	publicMedia := media_models.MediaPayload{
		ID:          3003,
		OwnerID:     500,
		StoragePath: "users/500/media/public.avif",
		Visibility:  variables.MediaVisibilityPublic,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, publicMedia))

	// Test Quarantined Media -> 403 CodeMediaUnderReview
	_, errQ := media_service.GenerateMediaViewCascade(ctx, quarantineMedia.ID, 500, 10, 999)
	require.Error(t, errQ)
	var appErrQ *numan_error.AppError
	require.ErrorAs(t, errQ, &appErrQ)
	assert.Equal(t, http.StatusForbidden, appErrQ.HTTPStatus)
	assert.Equal(t, numan_error.CodeMediaUnderReview, appErrQ.Code)

	// Test Rejected Media -> 403 CodeMediaRejected
	_, errR := media_service.GenerateMediaViewCascade(ctx, rejectedMedia.ID, 500, 10, 999)
	require.Error(t, errR)
	var appErrR *numan_error.AppError
	require.ErrorAs(t, errR, &appErrR)
	assert.Equal(t, http.StatusForbidden, appErrR.HTTPStatus)
	assert.Equal(t, numan_error.CodeMediaRejected, appErrR.Code)

	// Test Public Media -> 200 OK avec signed URL
	view, errP := media_service.GenerateMediaViewCascade(ctx, publicMedia.ID, 500, 10, 999)
	require.NoError(t, errP)
	assert.Equal(t, publicMedia.ID, view.MediaID)
	assert.NotEmpty(t, view.URL)
}

func TestGetSignedURLForClient_QuarantinedMediaDenial(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	now := domain.NowMillis()

	quarantinedID := int64(4001)
	require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
		ID:          quarantinedID,
		OwnerID:     600,
		StoragePath: "users/600/media/q.avif",
		Visibility:  variables.MediaVisibilityQuarantine,
		CreatedAt:   now,
		UpdatedAt:   now,
	}))

	// Tentative de signature d'URL pour le média en quarantaine -> refusé avec 403 CodeMediaUnderReview
	_, errSign := media_service.GetSignedURLForClient(ctx, 999, media_models.SignMediaInput{
		MediaID: quarantinedID,
		PostID:  1234,
	})
	require.Error(t, errSign)
	var appErr *numan_error.AppError
	require.ErrorAs(t, errSign, &appErr)
	assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeMediaUnderReview, appErr.Code)
}

func TestDecodeMediaVisibility_BackwardCompatibility(t *testing.T) {
	// JSON
	vTrue, err := media_service.DecodeMediaVisibilityJSON([]byte("true"))
	require.NoError(t, err)
	assert.Equal(t, variables.MediaVisibilityPublic, vTrue)

	vFalse, err := media_service.DecodeMediaVisibilityJSON([]byte("false"))
	require.NoError(t, err)
	assert.Equal(t, variables.MediaVisibilityPending, vFalse)

	vInt, err := media_service.DecodeMediaVisibilityJSON([]byte("2"))
	require.NoError(t, err)
	assert.Equal(t, variables.MediaVisibilityQuarantine, vInt)

	_, errInvalid := media_service.DecodeMediaVisibilityJSON([]byte("invalid"))
	require.Error(t, errInvalid)

	// BSON
	bTrue := bson.RawValue{Type: bson.TypeBoolean, Value: []byte{0x01}}
	vBTrue, err := media_service.DecodeMediaVisibilityBSON(bTrue)
	require.NoError(t, err)
	assert.Equal(t, variables.MediaVisibilityPublic, vBTrue)

	bFalse := bson.RawValue{Type: bson.TypeBoolean, Value: []byte{0x00}}
	vBFalse, err := media_service.DecodeMediaVisibilityBSON(bFalse)
	require.NoError(t, err)
	assert.Equal(t, variables.MediaVisibilityPending, vBFalse)
}

func TestActivateMediaBatchWithMaxIAScore(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	ownerID := int64(8001)
	m1 := media_models.MediaPayload{ID: 101, OwnerID: ownerID, StoragePath: "users/8001/media/101.avif", Visibility: variables.MediaVisibilityPending, IAScore: 0.12}
	m2 := media_models.MediaPayload{ID: 102, OwnerID: ownerID, StoragePath: "users/8001/media/102.avif", Visibility: variables.MediaVisibilityPending, IAScore: 0.78}
	require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, m1))
	require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, m2))

	maxScore, err := media_service.ActivateMediaBatchWithMaxIAScore(ctx, []int64{101, 102}, ownerID)
	require.NoError(t, err)
	assert.Equal(t, 0.78, maxScore)
}

func TestGetSignedURLForClient_AntiIDOR(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()
	now := domain.NowMillis()

	const (
		ownerID      = int64(5001)
		readerID     = int64(5002)
		avatarMedia  = int64(6001)
		privateMedia = int64(6002)
		convAvatar   = int64(6003)
		msgMedia     = int64(6004)
		convID       = int64(7001)
		msgID        = int64(8001)
	)

	// Owner profile points strictly to avatarMedia (NOT privateMedia).
	require.NoError(t, redis.UsersLite.SetObject(ctx, ownerID, lite_models.UserLiteRequest{
		ID:               ownerID,
		Username:         "alice",
		ProfilePictureID: avatarMedia,
	}))

	for _, m := range []media_models.MediaPayload{
		{ID: avatarMedia, OwnerID: ownerID, StoragePath: "users/5001/media/avatar.avif", Visibility: variables.MediaVisibilityPublic, CreatedAt: now, UpdatedAt: now},
		{ID: privateMedia, OwnerID: ownerID, StoragePath: "users/5001/media/private.avif", Visibility: variables.MediaVisibilityPublic, CreatedAt: now, UpdatedAt: now},
		{ID: convAvatar, OwnerID: ownerID, StoragePath: "users/5001/media/conv_avatar.avif", Visibility: variables.MediaVisibilityPublic, CreatedAt: now, UpdatedAt: now},
		{ID: msgMedia, OwnerID: ownerID, StoragePath: "users/5001/media/dm.avif", Visibility: variables.MediaVisibilityPublic, CreatedAt: now, UpdatedAt: now},
	} {
		require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, m))
	}

	// Reader is an active member of convID.
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID:             1,
		ConversationID: convID,
		UserID:         readerID,
		Role:           variables.MemberRoleNormal,
	}))
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conversation_models.ConversationPayload{
		ID:       convID,
		AvatarID: convAvatar,
		State:    variables.ConversationStateActive,
	}))
	require.NoError(t, object_cache_service.SetMessageInObjectCache(ctx, message_models.MessagePayload{
		ID:             msgID,
		ConversationID: convID,
		SenderID:       ownerID,
		Visibility:     true,
		Attachments:    map[string]any{"media_id": msgMedia},
	}))

	// 1. Avatar IDOR: privateMedia requested with empty context -> 403 Forbidden.
	_, err := media_service.GetSignedURLForClient(ctx, readerID, media_models.SignMediaInput{
		MediaID: privateMedia,
	})
	require.Error(t, err)
	var appErr *numan_error.AppError
	require.ErrorAs(t, err, &appErr)
	assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)

	// 2. Valid Avatar: owner's actual ProfilePictureID -> 200 OK.
	outAvatar, err := media_service.GetSignedURLForClient(ctx, readerID, media_models.SignMediaInput{
		MediaID: avatarMedia,
	})
	require.NoError(t, err)
	assert.Equal(t, avatarMedia, outAvatar.MediaID)
	assert.Contains(t, outAvatar.URL, "/process?cap=")

	// 3. Conversation IDOR: privateMedia does not belong to convID -> 403 Forbidden.
	test.SetupMockDB(t, func(query string, _ []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"exists"}, [][]driver.Value{{false}}), nil
	}, nil)
	_, err = media_service.GetSignedURLForClient(ctx, readerID, media_models.SignMediaInput{
		MediaID:        privateMedia,
		ConversationID: convID,
	})
	require.Error(t, err)
	require.ErrorAs(t, err, &appErr)
	assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)

	// 4. Valid Conversation avatar -> 200 OK.
	outConvAvatar, err := media_service.GetSignedURLForClient(ctx, readerID, media_models.SignMediaInput{
		MediaID:        convAvatar,
		ConversationID: convID,
	})
	require.NoError(t, err)
	assert.Equal(t, convAvatar, outConvAvatar.MediaID)

	// 5. Valid Conversation message media via explicit MessageID -> 200 OK.
	outMsg, err := media_service.GetSignedURLForClient(ctx, readerID, media_models.SignMediaInput{
		MediaID:        msgMedia,
		ConversationID: convID,
		MessageID:      msgID,
	})
	require.NoError(t, err)
	assert.Equal(t, msgMedia, outMsg.MediaID)

	// 6. Valid Conversation message media via L1 MessagesIndex (Write-Behind) without MessageID -> 200 OK.
	require.NoError(t, redis.MessagesIndex.ZAdd(ctx, convID, float64(msgID), "8001"))
	outMsgIdx, err := media_service.GetSignedURLForClient(ctx, readerID, media_models.SignMediaInput{
		MediaID:        msgMedia,
		ConversationID: convID,
	})
	require.NoError(t, err)
	assert.Equal(t, msgMedia, outMsgIdx.MediaID)
}
