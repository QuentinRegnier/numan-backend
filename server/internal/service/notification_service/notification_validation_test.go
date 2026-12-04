package notification_service_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/notification_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/notification_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertNotifServiceBadRequest(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	var appErr *numan_error.AppError
	require.ErrorAs(t, err, &appErr)
	assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
}

func TestNotificationServices_InvalidPayloads_NoRedisSideEffects(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	initialKeys, err := repoRedis.ScanKeys(ctx, "*", 200)
	require.NoError(t, err)

	_, err = notification_service.GetNotifications(ctx, 1, notification_models.GetNotificationsInput{Limit: 101})
	assertNotifServiceBadRequest(t, err)

	_, err = notification_service.GetNotifications(ctx, 0, notification_models.GetNotificationsInput{Limit: 10})
	assertNotifServiceBadRequest(t, err)

	_, err = notification_service.MarkNotificationsAsRead(ctx, 1, notification_models.ReadNotificationsInput{ReadUpToID: 0})
	assertNotifServiceBadRequest(t, err)

	err = notification_service.DispatchNotification(ctx, 1, 2, "   ", 10)
	assertNotifServiceBadRequest(t, err)

	err = notification_service.DispatchNotification(ctx, 1, 0, "post_like", 10)
	assertNotifServiceBadRequest(t, err)

	err = notification_service.DispatchNotification(ctx, 1, 2, "post_like", -1)
	assertNotifServiceBadRequest(t, err)

	err = notification_service.DispatchNotification(ctx, 0, 2, "post_like", 10)
	assertNotifServiceBadRequest(t, err)

	finalKeys, err := repoRedis.ScanKeys(ctx, "*", 200)
	require.NoError(t, err)
	assert.ElementsMatch(t, initialKeys, finalKeys)

	queueKeys, err := repoRedis.ScanKeys(ctx, "request_cache:q:*", 200)
	require.NoError(t, err)
	assert.Empty(t, queueKeys)
}

func TestNotificationServices_ErrorPaths(t *testing.T) {
	mr := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	t.Run("MarkNotificationsAsRead returns CodeCacheError when Redis SET fails", func(t *testing.T) {
		mr.SetFailCmd("SET", numan_error.New("simulated cursor write failure"))
		t.Cleanup(func() { mr.SetFailCmd("SET", nil) })

		_, err := notification_service.MarkNotificationsAsRead(ctx, 42, notification_models.ReadNotificationsInput{ReadUpToID: 99})
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusInternalServerError, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeCacheError, appErr.Code)
	})

	t.Run("MarkNotificationsAsRead succeeds when WS broadcast fails (best-effort)", func(t *testing.T) {
		mr.SetFailCmd("PUBLISH", numan_error.New("simulated ws publish failure"))
		t.Cleanup(func() { mr.SetFailCmd("PUBLISH", nil) })

		out, err := notification_service.MarkNotificationsAsRead(ctx, 42, notification_models.ReadNotificationsInput{ReadUpToID: 100})
		require.NoError(t, err)
		assert.GreaterOrEqual(t, out.ActivityUpdateAt, int64(0))
	})

	t.Run("DispatchNotification propagates EnqueueDB AppError without double-wrapping", func(t *testing.T) {
		mr.SetFailCmd("RPUSH", numan_error.New("simulated queue failure"))
		t.Cleanup(func() { mr.SetFailCmd("RPUSH", nil) })

		err := notification_service.DispatchNotification(ctx, 100, 200, "post_like", 300)
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusInternalServerError, appErr.HTTPStatus)
		innerAppErr, innerIsAppErr := numan_error.AsAppError(appErr.Unwrap())
		assert.Nil(t, innerAppErr)
		assert.False(t, innerIsAppErr)
	})
}
