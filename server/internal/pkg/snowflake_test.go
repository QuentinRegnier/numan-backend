package pkg

import (
	"net/http"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInitSnowflake_InvalidNodeID(t *testing.T) {
	t.Run("rejects negative nodeID with AppError", func(t *testing.T) {
		err := InitSnowflake(-1)
		require.Error(t, err)

		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusInternalServerError, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeInternalError, appErr.Code)
		require.Error(t, appErr.Unwrap())
		assert.Contains(t, appErr.Unwrap().Error(), "nodeID -1 invalide")
	})

	t.Run("rejects nodeID above NodeMax with AppError", func(t *testing.T) {
		err := InitSnowflake(variables.NodeMax + 1)
		require.Error(t, err)

		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusInternalServerError, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeInternalError, appErr.Code)
	})
}

func TestExtractSnowflakeTime(t *testing.T) {
	t.Run("rejects non-positive and pre-epoch IDs", func(t *testing.T) {
		_, ok := ExtractSnowflakeTime(0)
		assert.False(t, ok)

		_, ok = ExtractSnowflakeTime(-42)
		assert.False(t, ok)

		// Small legacy integer ID (deltaMs == 0 after >> 22)
		_, ok = ExtractSnowflakeTime(12345)
		assert.False(t, ok)
	})

	t.Run("decodes known timestamp accurately", func(t *testing.T) {
		expected := time.Date(2026, 6, 15, 12, 30, 45, 123*int(time.Millisecond), time.UTC)
		deltaMs := expected.UnixMilli() - variables.Epoch
		id := (deltaMs << variables.TimeShift) | (7 << variables.NodeShift) | 42

		got, ok := ExtractSnowflakeTime(id)
		require.True(t, ok)
		assert.Equal(t, expected, got)
	})

	t.Run("round-trips generated Snowflake ID", func(t *testing.T) {
		require.NoError(t, InitSnowflake(1))
		before := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Second)
		id := GenerateID()
		after := time.Now().UTC().Add(time.Second)

		got, ok := ExtractSnowflakeTime(id)
		require.True(t, ok)
		assert.False(t, got.Before(before))
		assert.False(t, got.After(after))
	})
}
