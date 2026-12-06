package numan_log

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestContextHelpers_TypedAndLegacyFallback(t *testing.T) {
	t.Run("typed injection and extraction", func(t *testing.T) {
		ctx := WithTraceID(nil, "trace-123")
		ctx = WithUserID(ctx, 42)
		ctx = WithSessionID(ctx, "sess-99")
		ctx = WithIPAddress(ctx, "203.0.113.7")

		assert.Equal(t, "trace-123", TraceIDFromContext(ctx))
		assert.Equal(t, int64(42), UserIDFromContext(ctx))
		assert.Equal(t, "sess-99", SessionIDFromContext(ctx))
		assert.Equal(t, "203.0.113.7", IPAddressFromContext(ctx))
	})

	t.Run("nil and empty safety", func(t *testing.T) {
		assert.Equal(t, "", TraceIDFromContext(nil))
		assert.Equal(t, int64(0), UserIDFromContext(nil))
		assert.Equal(t, "", SessionIDFromContext(nil))
		assert.Equal(t, "", IPAddressFromContext(nil))

		ctx := WithTraceID(context.Background(), "")
		ctx = WithUserID(ctx, 0)
		ctx = WithSessionID(ctx, "")
		ctx = WithIPAddress(ctx, "")
		assert.Equal(t, "", TraceIDFromContext(ctx))
		assert.Equal(t, int64(0), UserIDFromContext(ctx))
		assert.Equal(t, "", SessionIDFromContext(ctx))
		assert.Equal(t, "", IPAddressFromContext(ctx))
	})

	t.Run("legacy string key fallbacks", func(t *testing.T) {
		ctx := context.WithValue(context.Background(), LogKeyTraceID, "legacy-trace")
		ctx = context.WithValue(ctx, "userID", "777")
		ctx = context.WithValue(ctx, LogKeySessionID, "legacy-sess")
		ctx = context.WithValue(ctx, LogKeyIPAddress, "198.51.100.1")

		assert.Equal(t, "legacy-trace", TraceIDFromContext(ctx))
		assert.Equal(t, int64(777), UserIDFromContext(ctx))
		assert.Equal(t, "legacy-sess", SessionIDFromContext(ctx))
		assert.Equal(t, "198.51.100.1", IPAddressFromContext(ctx))
	})

	t.Run("DetachContext preserves metadata after parent cancellation", func(t *testing.T) {
		parent, cancel := context.WithCancel(context.Background())
		parent = WithTraceID(parent, "trace-async")
		parent = WithUserID(parent, 1234)
		parent = WithSessionID(parent, "sess-async")
		parent = WithIPAddress(parent, "192.0.2.10")

		detached := DetachContext(parent)
		cancel()

		assert.NoError(t, detached.Err())
		assert.Equal(t, "trace-async", TraceIDFromContext(detached))
		assert.Equal(t, int64(1234), UserIDFromContext(detached))
		assert.Equal(t, "sess-async", SessionIDFromContext(detached))
		assert.Equal(t, "192.0.2.10", IPAddressFromContext(detached))

		assert.NotNil(t, DetachContext(nil))
	})
}
