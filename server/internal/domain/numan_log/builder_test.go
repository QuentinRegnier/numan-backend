package numan_log

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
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
	Info(ctx).Err(stubRawErr("raw failure")).Msg("raw_event")
	var second map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &second))
	assert.Equal(t, "info", second["level"])
	assert.Equal(t, float64(77), second[LogKeyUserID])
	assert.Equal(t, "raw failure", second["error"])
	assert.Equal(t, "raw_event", second["message"])
}

func TestLogBuilder_CodedErrWithoutUnderlyingCauseStillLogsDetail(t *testing.T) {
	buf := setupTestLogger(t)

	codedNoCause := &stubCodedErr{
		code:   "INVALID_TOKEN",
		status: 401,
		cause:  nil,
	}
	Warn(context.Background()).Err(codedNoCause).Msg("auth_rejected")

	var entry map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &entry))
	assert.Equal(t, "INVALID_TOKEN", entry[LogKeyErrorCode])
	assert.Equal(t, float64(401), entry[LogKeyHTTPStatus])
	assert.Equal(t, "INVALID_TOKEN", entry["error"])
}

func TestInitLogger_CallerPointsToActualCallSiteNotBuilder(t *testing.T) {
	origStdout := os.Stdout
	origLog := logger.Log
	t.Cleanup(func() {
		os.Stdout = origStdout
		logger.Log = origLog
	})

	r, w, err := os.Pipe()
	require.NoError(t, err)

	os.Stdout = w
	t.Setenv("LOG_TO_FILE", "false")
	t.Setenv("LOG_LEVEL", "info")
	logger.InitLogger()

	ctx := WithTraceID(context.Background(), "trace-caller")
	ctx = WithUserID(ctx, 505)
	ctx = WithSessionID(ctx, "sess-505")
	ctx = WithIPAddress(ctx, "203.0.113.5")
	Info(ctx).Msg("caller_verification_event")

	require.NoError(t, w.Close())
	data, err := io.ReadAll(r)
	require.NoError(t, err)
	require.NoError(t, r.Close())

	var entry map[string]any
	require.NoError(t, json.Unmarshal(bytes.TrimSpace(data), &entry))
	caller, ok := entry["caller"].(string)
	require.True(t, ok, "caller field must be present")
	assert.Contains(t, caller, "builder_test.go")
	assert.NotContains(t, caller, "builder.go")
	assert.Equal(t, "numan-backend", entry[LogKeyService])
	assert.Equal(t, "trace-caller", entry[LogKeyTraceID])
	assert.Equal(t, float64(505), entry[LogKeyUserID])
	assert.Equal(t, "sess-505", entry[LogKeySessionID])
	assert.Equal(t, "203.0.113.5", entry[LogKeyIPAddress])
}

func TestLogBuilder_CanonicalFluentMethods(t *testing.T) {
	buf := setupTestLogger(t)

	Info(context.Background()).
		Worker("postgres_batch").
		Shard(7).
		Dep(DepPostgres).
		Latency(12500*time.Microsecond).
		Session("sess-abc").
		IP("198.51.100.8").
		HTTP("POST", "/posts/set", 201).
		Datacenter("eu-west-1").
		ConversationID(11).
		PostID(22).
		MessageID(33).
		CommentID(44).
		MediaID(55).
		ReportID(66).
		TargetUserID(77).
		Collection("posts").
		Bucket("media-public").
		Job("orphan_cleanup").
		Operation("flush_batch").
		Count(15).
		Lang("fr").
		Msg("canonical_fields_event")

	var entry map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &entry))
	assert.Equal(t, "postgres_batch", entry[LogKeyWorkerName])
	assert.Equal(t, float64(7), entry[LogKeyShardID])
	assert.Equal(t, DepPostgres, entry[LogKeyDependency])
	assert.InDelta(t, 12.5, entry[LogKeyLatency], 0.001)
	assert.Equal(t, "sess-abc", entry[LogKeySessionID])
	assert.Equal(t, "198.51.100.8", entry[LogKeyIPAddress])
	assert.Equal(t, "POST", entry[LogKeyMethod])
	assert.Equal(t, "/posts/set", entry[LogKeyRoute])
	assert.Equal(t, float64(201), entry[LogKeyHTTPStatus])
	assert.Equal(t, "eu-west-1", entry[LogKeyDatacenter])
	assert.Equal(t, float64(11), entry[LogKeyConversationID])
	assert.Equal(t, float64(22), entry[LogKeyPostID])
	assert.Equal(t, float64(33), entry[LogKeyMessageID])
	assert.Equal(t, float64(44), entry[LogKeyCommentID])
	assert.Equal(t, float64(55), entry[LogKeyMediaID])
	assert.Equal(t, float64(66), entry[LogKeyReportID])
	assert.Equal(t, float64(77), entry[LogKeyTargetUserID])
	assert.Equal(t, "posts", entry[LogKeyCollection])
	assert.Equal(t, "media-public", entry[LogKeyBucket])
	assert.Equal(t, "orphan_cleanup", entry[LogKeyJob])
	assert.Equal(t, "flush_batch", entry[LogKeyOperation])
	assert.Equal(t, float64(15), entry[LogKeyCount])
	assert.Equal(t, "fr", entry[LogKeyLang])
	assert.Equal(t, "canonical_fields_event", entry["message"])

	buf.Reset()
	Info(context.Background()).SessionID(9001).Method("GET").Route("/healthz").Msg("session_id_format")
	var second map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &second))
	assert.Equal(t, "9001", second[LogKeySessionID])
	assert.Equal(t, "GET", second[LogKeyMethod])
	assert.Equal(t, "/healthz", second[LogKeyRoute])
}

type wrappedCodedErr struct {
	inner error
}

func (e wrappedCodedErr) Error() string { return "wrapped: " + e.inner.Error() }
func (e wrappedCodedErr) Unwrap() error { return e.inner }

func TestLogBuilder_WrappedCodedErrAndNoopZeroAllocs(t *testing.T) {
	t.Run("wrapped coded error still resolved via errors.As", func(t *testing.T) {
		buf := setupTestLogger(t)
		coded := &stubCodedErr{
			code:   "NOT_FOUND",
			status: 404,
			cause:  stubRawErr("missing media"),
		}
		Warn(context.Background()).Err(wrappedCodedErr{inner: coded}).Msg("wrapped_coded_event")

		var entry map[string]any
		require.NoError(t, json.Unmarshal(buf.Bytes(), &entry))
		assert.Equal(t, "NOT_FOUND", entry[LogKeyErrorCode])
		assert.Equal(t, float64(404), entry[LogKeyHTTPStatus])
		assert.Equal(t, "missing media", entry["error"])
	})

	t.Run("disabled logger returns shared noopLogBuilder with zero allocations", func(t *testing.T) {
		orig := logger.Log
		logger.Log = zerolog.Logger{} // zero-value disabled logger (events are nil)
		t.Cleanup(func() {
			logger.Log = orig
		})

		ctx := context.Background()
		coded := &stubCodedErr{code: "NOT_FOUND", status: 404, cause: stubRawErr("missing")}

		// Verify all methods are safe on noopLogBuilder and nil *LogBuilder.
		var nilBuilder *LogBuilder
		nilBuilder.Err(coded).Entity("notification", 1).SessionID(42).Msg("safe_nil")

		assert.Same(t, noopLogBuilder, Warn(ctx))
		assert.Same(t, noopLogBuilder, Info(ctx))
		assert.Same(t, noopLogBuilder, Debug(ctx))
		assert.Same(t, noopLogBuilder, Error(ctx))

		allocs := testing.AllocsPerRun(100, func() {
			Warn(ctx).
				Err(coded).
				Entity("notification", 9001).
				TargetUserID(2002).
				MediaID(300001).
				SessionID(12345).
				Action(ActionHydrate).
				Msg("notification_actor_avatar_generate_failed")
		})
		assert.Equal(t, float64(0), allocs, "disabled/sampled logger path must allocate 0 bytes")
	})
}
