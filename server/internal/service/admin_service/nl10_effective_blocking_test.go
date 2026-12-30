package admin_service_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/admin_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/admin_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNL10_EffectiveHardBan_FailClosedAndVerification(t *testing.T) {
	_ = test.SetupTestRedis(t)
	defer test.ResetCollections()
	ctx := context.Background()

	const adminID int64 = 99
	const targetID int64 = 4242

	// Seed an active user auth cache & session
	require.NoError(t, cache_service.SetUserAuthInCache(ctx, auth_models.UserPayload{
		ID:       targetID,
		Username: "badactor",
		Email:    "bad@example.com",
	}))
	require.NoError(t, cache_service.SetSessionInCache(ctx, auth_models.SessionsPayload{
		ID:                     7001,
		UserID:                 targetID,
		FirebaseInstallationID: "dev-7001",
		CurrentSecret:          "secret-xyz",
		ExpiresAt:              domain.NowMillis() + 3600_000,
	}))

	// 1. Nominal hard ban -> confirmed "blocked"
	out, err := admin_service.ExecuteAdminHardBanService(ctx, adminID, admin_models.AdminHardBanInput{
		TargetUserID: targetID,
		Reason:       "Violation grave confirmée par modération",
	})
	require.NoError(t, err)
	assert.True(t, out.Banned)
	assert.Equal(t, cache_service.UserBlockStateBlocked, out.BlockStatus)

	// Verify CheckUserBlockedFailClosed rejects immediately with 403
	errBlocked := cache_service.CheckUserBlockedFailClosed(ctx, targetID)
	require.Error(t, errBlocked)
	appErr, ok := numan_error.AsAppError(errBlocked)
	require.True(t, ok)
	assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)

	// Verify UsersAuth was invalidated
	_, errAuth := redis.UsersAuth.GetRawStringInt64(ctx, targetID)
	assert.Error(t, errAuth, "UsersAuth must be invalidated on hard ban")

	// 2. Pending state also blocks user immediately (fail-closed during enforcement)
	require.NoError(t, cache_service.SetUserBlockState(ctx, 4243, cache_service.UserBlockStatePending))
	errPending := cache_service.CheckUserBlockedFailClosed(ctx, 4243)
	require.Error(t, errPending)
	appPending, ok := numan_error.AsAppError(errPending)
	require.True(t, ok)
	assert.Equal(t, http.StatusForbidden, appPending.HTTPStatus)

	// 3. Redis Core DOWN -> NEVER returns fake success "blocked"; returns 503 fail-closed
	restoreRedis := test.DisableTestRedis(t)
	defer restoreRedis()

	outDown, errDown := admin_service.ExecuteAdminHardBanService(ctx, adminID, admin_models.AdminHardBanInput{
		TargetUserID: 4244,
		Reason:       "Tentative de ban pendant panne Redis Core",
	})
	require.Error(t, errDown, "must NEVER pretend blocked when Redis Core is down")
	assert.False(t, outDown.Banned)
	assert.Equal(t, cache_service.UserBlockStateFailed, outDown.BlockStatus)

	// Also CheckUserBlockedFailClosed must return 503 when Redis Core is down
	errCheckDown := cache_service.CheckUserBlockedFailClosed(ctx, 4245)
	require.Error(t, errCheckDown)
	appDown, ok := numan_error.AsAppError(errCheckDown)
	require.True(t, ok)
	assert.Equal(t, http.StatusServiceUnavailable, appDown.HTTPStatus)
}
