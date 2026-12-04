package variables_service_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/variables_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/variables_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertSingleWrappedAppError(t *testing.T, err error, expectedStatus int, expectedCode string) {
	t.Helper()
	require.Error(t, err)
	appErr, ok := numan_error.AsAppError(err)
	require.True(t, ok, "expected *numan_error.AppError, got %T", err)
	assert.Equal(t, expectedStatus, appErr.HTTPStatus)
	assert.Equal(t, expectedCode, appErr.Code)
	if appErr.Unwrap() != nil {
		inner, innerIsAppErr := numan_error.AsAppError(appErr.Unwrap())
		assert.False(t, innerIsAppErr, "AppError must not double-wrap another AppError: %v", inner)
	}
}

func TestGetAndUpdateVariables_AccessControlAndErrorPropagation(t *testing.T) {
	ctx := context.Background()

	t.Run("GetVariables rejects unauthorized and non-admin callers without double-wrapping", func(t *testing.T) {
		test.SetupTestRedis(t)

		_, err := variables_service.GetVariables(ctx, 0)
		assertSingleWrappedAppError(t, err, http.StatusUnauthorized, numan_error.CodeUnauthorized)

		normalUser := auth_models.UserPayload{ID: 10, Username: "bob", Grade: 0}
		require.NoError(t, cache_service.AddUserToSpeedCache(ctx, normalUser, user_settings_models.UserSettingsPayload{}))

		_, err = variables_service.GetVariables(ctx, 10)
		assertSingleWrappedAppError(t, err, http.StatusForbidden, numan_error.CodeForbidden)
	})

	t.Run("GetVariables succeeds for admin caller", func(t *testing.T) {
		test.SetupTestRedis(t)

		adminUser := auth_models.UserPayload{ID: 11, Username: "admin", Grade: variables.UserGradeAdmin}
		require.NoError(t, cache_service.AddUserToSpeedCache(ctx, adminUser, user_settings_models.UserSettingsPayload{}))

		out, err := variables_service.GetVariables(ctx, 11)
		require.NoError(t, err)
		assert.NotEmpty(t, out.Variables)
		assert.NotEmpty(t, out.Details)
	})

	t.Run("UpdateVariables validates payload and propagates cache errors without double-wrapping", func(t *testing.T) {
		srv := test.SetupTestRedis(t)
		adminUser := auth_models.UserPayload{ID: 12, Username: "admin2", Grade: variables.UserGradeAdmin}
		require.NoError(t, cache_service.AddUserToSpeedCache(ctx, adminUser, user_settings_models.UserSettingsPayload{}))

		// Empty patch -> 400 InvalidPayload
		_, err := variables_service.UpdateVariables(ctx, 12, variables_models.UpdateVariablesInput{})
		assertSingleWrappedAppError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

		// Unknown key -> 400 InvalidPayload
		_, err = variables_service.UpdateVariables(ctx, 12, variables_models.UpdateVariablesInput{
			"unknown_var_xyz": json.RawMessage(`123`),
		})
		assertSingleWrappedAppError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

		// Pick a known dynamic variable from snapshot so test stays resilient
		snapValues, _, _ := variables.GetSnapshot()
		var targetKey string
		var targetRaw json.RawMessage
		for k, v := range snapValues {
			raw, errMarshal := json.Marshal(v)
			if errMarshal == nil {
				targetKey = k
				targetRaw = raw
				break
			}
		}
		require.NotEmpty(t, targetKey)

		// Force Redis EVAL failure -> cache_service returns CodeCacheError, UpdateVariables must propagate without double-wrapping
		srv.SetFailCmd("EVAL", numan_error.New("simulated redis eval failure"))
		_, err = variables_service.UpdateVariables(ctx, 12, variables_models.UpdateVariablesInput{
			targetKey: targetRaw,
		})
		assertSingleWrappedAppError(t, err, http.StatusInternalServerError, numan_error.CodeCacheError)

		// Clear failure -> UpdateVariables and SyncVariablesFromRedis succeed
		srv.SetFailCmd("EVAL", nil)
		out, err := variables_service.UpdateVariables(ctx, 12, variables_models.UpdateVariablesInput{
			targetKey: targetRaw,
		})
		require.NoError(t, err)
		assert.GreaterOrEqual(t, out.Version, int64(1))
		assert.Contains(t, out.UpdatedVariables, targetKey)

		require.NoError(t, variables_service.SyncVariablesFromRedis(ctx))
	})
}
