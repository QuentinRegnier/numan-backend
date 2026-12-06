package middleware

import (
	"context"
	"net/http"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/gin-gonic/gin"
)

// requestLogContext merges c.Request.Context() with any Gin-only keys (e.g. unit tests calling c.Set)
// so structured logs always carry trace_id, user_id, session_id, and ip_address even when
// gin.Engine.ContextWithFallback is false.
func requestLogContext(c *gin.Context) context.Context {
	if c == nil {
		return context.Background()
	}
	if c.Request == nil || c.Request.Context() == nil {
		return c
	}
	ctx := c.Request.Context()
	if numan_log.TraceIDFromContext(ctx) == "" {
		if tid := numan_log.TraceIDFromContext(c); tid != "" {
			ctx = numan_log.WithTraceID(ctx, tid)
		}
	}
	if numan_log.UserIDFromContext(ctx) == 0 {
		if uid := numan_log.UserIDFromContext(c); uid != 0 {
			ctx = numan_log.WithUserID(ctx, uid)
		}
	}
	if numan_log.SessionIDFromContext(ctx) == "" {
		if sid := numan_log.SessionIDFromContext(c); sid != "" {
			ctx = numan_log.WithSessionID(ctx, sid)
		}
	}
	if numan_log.IPAddressFromContext(ctx) == "" {
		if ip := numan_log.IPAddressFromContext(c); ip != "" {
			ctx = numan_log.WithIPAddress(ctx, ip)
		}
	}
	return ctx
}

func isQuietProbeRoute(route string) bool {
	switch route {
	case "/healthz", "/readyz", "/metrics":
		return true
	default:
		return false
	}
}

// AccessLogMiddleware measures request duration and emits a single canonical structured log
// ("http_request_completed") per HTTP request with bounded route cardinality and probe noise control.
func AccessLogMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()

		latency := time.Since(start)
		status := c.Writer.Status()
		route := c.FullPath()
		if route == "" {
			route = "unmatched"
		}
		method := ""
		if c.Request != nil {
			method = c.Request.Method
		}

		logCtx := requestLogContext(c)
		var builder *numan_log.LogBuilder
		switch {
		case status >= http.StatusInternalServerError:
			builder = numan_log.Error(logCtx)
		case isQuietProbeRoute(route):
			builder = numan_log.Debug(logCtx)
		case status == http.StatusUnauthorized ||
			status == http.StatusForbidden ||
			status == http.StatusTooManyRequests:
			builder = numan_log.Warn(logCtx)
		case status >= http.StatusBadRequest:
			builder = numan_log.Debug(logCtx)
		default:
			builder = numan_log.Info(logCtx)
		}

		builder.HTTP(method, route, status).Latency(latency)
		if numan_log.IPAddressFromContext(logCtx) == "" {
			if ip := c.ClientIP(); ip != "" {
				builder.IP(ip)
			}
		}
		builder.Msg("http_request_completed")
	}
}
