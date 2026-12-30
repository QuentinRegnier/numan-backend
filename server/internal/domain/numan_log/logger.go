package numan_log

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	"github.com/rs/zerolog"
)

// enrichFromContext extracts standard observability metadata from ctx (typed keys or legacy Gin keys)
// so trace_id, user_id, session_id, and ip_address are attached automatically without duplication.
func enrichFromContext(ctx context.Context, e *zerolog.Event) *zerolog.Event {
	if ctx == nil || e == nil {
		return e
	}

	if traceID := TraceIDFromContext(ctx); traceID != "" {
		e.Str(LogKeyTraceID, traceID)
	}
	if userID := UserIDFromContext(ctx); userID != 0 {
		e.Int64(LogKeyUserID, userID)
	}
	if sessionID := SessionIDFromContext(ctx); sessionID != "" {
		e.Str(LogKeySessionID, sessionID)
	}
	if ip := IPAddressFromContext(ctx); ip != "" {
		e.Str(LogKeyIPAddress, ip)
	}

	return e
}

// noopLogBuilder is a shared zero-allocation sentinel returned when the underlying
// zerolog.Event is nil (disabled log level or sampled out by BurstSampler).
var noopLogBuilder = &LogBuilder{}

func newLogBuilder(ctx context.Context, e *zerolog.Event) *LogBuilder {
	if e == nil {
		return noopLogBuilder
	}
	return &LogBuilder{event: enrichFromContext(ctx, e)}
}

// Info lance un événement de niveau INFO avec le contexte métier injecté.
func Info(ctx context.Context) *LogBuilder {
	return newLogBuilder(ctx, logger.Log.Info())
}

// Error lance un événement de niveau ERROR avec le contexte métier injecté.
func Error(ctx context.Context) *LogBuilder {
	return newLogBuilder(ctx, logger.Log.Error())
}

// Warn lance un événement de niveau WARN avec le contexte métier injecté.
func Warn(ctx context.Context) *LogBuilder {
	return newLogBuilder(ctx, logger.Log.Warn())
}

// Debug lance un événement de niveau DEBUG avec le contexte métier injecté.
func Debug(ctx context.Context) *LogBuilder {
	return newLogBuilder(ctx, logger.Log.Debug())
}

// Fatal lance un événement de niveau FATAL (provoque un os.Exit(1)) avec le contexte métier.
func Fatal(ctx context.Context) *LogBuilder {
	return newLogBuilder(ctx, logger.Log.Fatal())
}
