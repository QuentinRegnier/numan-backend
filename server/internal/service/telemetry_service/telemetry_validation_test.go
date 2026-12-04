package telemetry_service_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/telemetry_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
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
