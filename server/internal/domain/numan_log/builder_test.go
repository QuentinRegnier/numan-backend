package numan_log

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubRawErr string

func (e stubRawErr) Error() string { return string(e) }

type stubCodedErr struct {
	code   string
	status int
	cause  error
}

func (e *stubCodedErr) Error() string      { return e.code }
func (e *stubCodedErr) GetCode() string    { return e.code }
func (e *stubCodedErr) GetHTTPStatus() int { return e.status }
func (e *stubCodedErr) Unwrap() error      { return e.cause }

func setupTestLogger(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	orig := logger.Log
	logger.Log = zerolog.New(&buf)
	t.Cleanup(func() {
		logger.Log = orig
	})
	return &buf
}

func TestLogBuilder_ErrAndStructuredFields(t *testing.T) {
	buf := setupTestLogger(t)

	ctx := context.WithValue(context.Background(), LogKeyTraceID, "tr-123")
	ctx = context.WithValue(ctx, LogKeyUserID, int64(99))

	coded := &stubCodedErr{
		code:   "DATABASE_ERROR",
		status: 500,
		cause:  stubRawErr("connection reset"),
	}

	Error(ctx).
		Err(coded).
		Entity("user", 99).
		Action(ActionUpdate).
		Duration(LogKeyLatency, 25*time.Millisecond).
		Str("op", "save").
		Int("retries", 2).
		Int64("offset", 10).
		Float64("ratio", 0.5).
		Bool("degraded", true).
		Uint32("hash", 7).
		Bytes("tag", []byte("ok")).
		Interface("meta", map[string]string{"k": "v"}).
		Msg("operation failed")

	var entry map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &entry))
	assert.Equal(t, "error", entry["level"])
	assert.Equal(t, "tr-123", entry[LogKeyTraceID])
	assert.Equal(t, float64(99), entry[LogKeyUserID])
	assert.Equal(t, "DATABASE_ERROR", entry[LogKeyErrorCode])
	assert.Equal(t, float64(500), entry[LogKeyHTTPStatus])
	assert.Equal(t, "connection reset", entry["error"])
	assert.Equal(t, "user", entry[LogKeyEntityType])
	assert.Equal(t, float64(99), entry[LogKeyEntityID])
	assert.Equal(t, ActionUpdate, entry[LogKeyAction])
	assert.Equal(t, "save", entry["op"])
	assert.Equal(t, float64(2), entry["retries"])
	assert.Equal(t, true, entry["degraded"])
}

func TestLogBuilder_RawErrAndNilErrAndNilContext(t *testing.T) {
	buf := setupTestLogger(t)

	Warn(nil).Err(nil).Msg("no error")
	var first map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &first))
	assert.Equal(t, "warn", first["level"])
	assert.Equal(t, "no error", first["message"])
	_, hasErr := first["error"]
	assert.False(t, hasErr)

	buf.Reset()
	ctx := context.WithValue(context.Background(), "userID", int64(77))
	Info(ctx).Err(stubRawErr("raw failure")).Msgf("raw %s", "event")
	var second map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &second))
	assert.Equal(t, "info", second["level"])
	assert.Equal(t, float64(77), second[LogKeyUserID])
	assert.Equal(t, "raw failure", second["error"])
	assert.Equal(t, "raw event", second["message"])
}
