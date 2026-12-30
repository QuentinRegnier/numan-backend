package websocket

import (
	"encoding/json"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/realtime_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNL11_UniversalWSEnvelope_AllThreeModes(t *testing.T) {
	require.NoError(t, pkg.InitSnowflake(9))

	t.Run("mode_data", func(t *testing.T) {
		env, err := realtime_models.NewDataEnvelope("message.created", map[string]any{"id": 123, "content": "hi"})
		require.NoError(t, err)
		assert.Equal(t, realtime_models.WSSchemaVersionV1, env.SchemaVersion)
		assert.Greater(t, env.EventID, int64(0))
		assert.Equal(t, realtime_models.WSModeData, env.Mode)
		assert.Equal(t, realtime_models.WSDomainMessages, env.Domain)
		assert.Greater(t, env.EmittedAtMs, int64(0))

		b, errM := json.Marshal(env)
		require.NoError(t, errM)
		var decoded realtime_models.WSEnvelope
		require.NoError(t, json.Unmarshal(b, &decoded))
		assert.Equal(t, env.EventID, decoded.EventID)
		assert.Equal(t, "data", decoded.Mode)
	})

	t.Run("mode_notify_with_revisions", func(t *testing.T) {
		env, err := realtime_models.NewNotifyEnvelope(realtime_models.EventRevisionUpdated, realtime_models.WSDomainProfile, 42, 8, 7, map[string]string{"source": "admin"})
		require.NoError(t, err)
		assert.Equal(t, realtime_models.WSModeNotify, env.Mode)
		assert.Equal(t, int64(42), env.ResourceID)
		assert.Equal(t, int64(8), env.Revision)
		assert.Equal(t, int64(7), env.PrevRevision)
	})

	t.Run("mode_ack_success_and_error", func(t *testing.T) {
		okEnv, err := realtime_models.NewAckSuccessEnvelope("req-1", map[string]string{"status": "pong"})
		require.NoError(t, err)
		assert.Equal(t, realtime_models.WSModeAck, okEnv.Mode)
		assert.Equal(t, realtime_models.WSStatusOK, okEnv.Status)
		assert.Equal(t, "req-1", okEnv.RequestID)

		errEnv := realtime_models.NewAckErrorEnvelope("req-2", "FORBIDDEN", "Accès refusé")
		assert.Equal(t, realtime_models.WSModeAck, errEnv.Mode)
		assert.Equal(t, realtime_models.WSStatusError, errEnv.Status)
		assert.Equal(t, "FORBIDDEN", errEnv.ErrorCode)
		assert.Equal(t, "Accès refusé", errEnv.ErrorMessage)
	})
}
