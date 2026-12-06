package numan_log

import (
	"context"
	"strconv"
	"strings"
)

// contextKey is an unexported type used for typed context values to avoid key collisions.
type contextKey uint8

const (
	ctxKeyTraceID contextKey = iota + 1
	ctxKeyUserID
	ctxKeySessionID
	ctxKeyIPAddress
)

// WithTraceID returns a derived context carrying trace_id.
func WithTraceID(ctx context.Context, traceID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if traceID == "" {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyTraceID, traceID)
}

// WithUserID returns a derived context carrying user_id.
func WithUserID(ctx context.Context, userID int64) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if userID == 0 {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyUserID, userID)
}

// WithSessionID returns a derived context carrying session_id.
func WithSessionID(ctx context.Context, sessionID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if sessionID == "" {
		return ctx
	}
	return context.WithValue(ctx, ctxKeySessionID, sessionID)
}

// WithIPAddress returns a derived context carrying ip_address.
func WithIPAddress(ctx context.Context, ip string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if ip == "" {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyIPAddress, ip)
}

// TraceIDFromContext extracts trace_id from typed context keys with fallback to legacy Gin string keys.
func TraceIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(ctxKeyTraceID).(string); ok && v != "" {
		return v
	}
	if v, ok := ctx.Value(LogKeyTraceID).(string); ok && v != "" {
		return v
	}
	return ""
}

// UserIDFromContext extracts user_id from typed context keys with fallback to legacy Gin string keys.
func UserIDFromContext(ctx context.Context) int64 {
	if ctx == nil {
		return 0
	}
	if v, ok := ctx.Value(ctxKeyUserID).(int64); ok && v != 0 {
		return v
	}
	if v := parseContextUserID(ctx.Value(LogKeyUserID)); v != 0 {
		return v
	}
	if v := parseContextUserID(ctx.Value("userID")); v != 0 {
		return v
	}
	return 0
}

// SessionIDFromContext extracts session_id from typed context keys with fallback to legacy Gin string keys.
func SessionIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(ctxKeySessionID).(string); ok && v != "" {
		return v
	}
	if v, ok := ctx.Value(LogKeySessionID).(string); ok && v != "" {
		return v
	}
	return ""
}

// IPAddressFromContext extracts ip_address from typed context keys with fallback to legacy Gin string keys.
func IPAddressFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(ctxKeyIPAddress).(string); ok && v != "" {
		return v
	}
	if v, ok := ctx.Value(LogKeyIPAddress).(string); ok && v != "" {
		return v
	}
	return ""
}

// DetachContext returns a fresh non-cancellable background context preserving observability metadata
// (trace_id, user_id, session_id, ip_address) without retaining references to request-scoped or pooled Gin contexts.
func DetachContext(ctx context.Context) context.Context {
	out := context.Background()
	if ctx == nil {
		return out
	}
	if traceID := TraceIDFromContext(ctx); traceID != "" {
		out = WithTraceID(out, traceID)
	}
	if userID := UserIDFromContext(ctx); userID != 0 {
		out = WithUserID(out, userID)
	}
	if sessionID := SessionIDFromContext(ctx); sessionID != "" {
		out = WithSessionID(out, sessionID)
	}
	if ip := IPAddressFromContext(ctx); ip != "" {
		out = WithIPAddress(out, ip)
	}
	return out
}

func parseContextUserID(raw any) int64 {
	switch v := raw.(type) {
	case int64:
		return v
	case int:
		return int64(v)
	case float64:
		return int64(v)
	case string:
		id, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err == nil {
			return id
		}
	}
	return 0
}
