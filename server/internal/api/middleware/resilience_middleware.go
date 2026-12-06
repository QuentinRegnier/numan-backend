package middleware

import (
	"net/http"
	"runtime/debug"
	"strconv"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/gin-gonic/gin"
)

// TraceIDMiddleware generates a unique Snowflake trace_id for each incoming request
// and propagates it into both Gin context and c.Request.Context().
func TraceIDMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		traceID := strconv.FormatInt(pkg.GenerateID(), 10)

		c.Set(numan_log.LogKeyTraceID, traceID)
		if c.Request != nil {
			c.Request = c.Request.WithContext(numan_log.WithTraceID(c.Request.Context(), traceID))
		}
		c.Header("X-Trace-ID", traceID)

		c.Next()
	}
}

// CustomRecoveryMiddleware intercepts panics, emits a structured panic_recovered error log
// with stack trace and trace_id, and responds with a sanitized 500 PublicErrorResponse.
func CustomRecoveryMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			if r := recover(); r != nil {
				logCtx := requestLogContext(c)
				traceID := numan_log.TraceIDFromContext(logCtx)
				if traceID == "" {
					traceID = "unknown_panic"
					logCtx = numan_log.WithTraceID(logCtx, traceID)
				}

				stack := debug.Stack()

				numan_log.Error(logCtx).
					Interface("panic_reason", r).
					Bytes("stack_trace", stack).
					Msg("panic_recovered")

				c.AbortWithStatusJSON(http.StatusInternalServerError, numan_error.PublicErrorResponse{
					Error:   "Erreur critique du serveur.",
					Code:    numan_error.CodeInternalError,
					TraceID: traceID,
				})
			}
		}()
		c.Next()
	}
}
