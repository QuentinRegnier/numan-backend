package numan_error

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/gin-gonic/gin"
)

// PublicErrorResponse est le format standardisé renvoyé au client HTTP/Web.
// On conserve la clé "numan_error" pour ne pas casser la rétrocompatibilité avec tes applications mobiles actuelles.
type PublicErrorResponse struct {
	Error   string `json:"numan_error"`
	Code    string `json:"code"`
	TraceID string `json:"trace_id"`
}

func respondLogContext(c *gin.Context) context.Context {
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

// RespondWithError analyzes err, emits one structured log at the appropriate severity,
// and writes the sanitized PublicErrorResponse JSON to the client.
func RespondWithError(c *gin.Context, err error) {
	logCtx := respondLogContext(c)
	traceID := numan_log.TraceIDFromContext(logCtx)
	if traceID == "" {
		traceID = "unknown"
		logCtx = numan_log.WithTraceID(logCtx, traceID)
	}

	if appErr, ok := AsAppError(err); ok {
		switch {
		case appErr.HTTPStatus >= http.StatusInternalServerError:
			numan_log.Error(logCtx).Err(appErr).Msg("http_error_response")
		case appErr.HTTPStatus == http.StatusUnauthorized ||
			appErr.HTTPStatus == http.StatusForbidden ||
			appErr.HTTPStatus == http.StatusTooManyRequests:
			numan_log.Warn(logCtx).Err(appErr).Msg("http_security_error_response")
		default:
			numan_log.Debug(logCtx).Err(appErr).Msg("http_client_error_response")
		}

		c.AbortWithStatusJSON(appErr.HTTPStatus, PublicErrorResponse{
			Error:   appErr.Message,
			Code:    appErr.Code,
			TraceID: traceID,
		})
		return
	}

	numan_log.Error(logCtx).Err(err).Msg("unhandled_internal_error")

	c.AbortWithStatusJSON(http.StatusInternalServerError, PublicErrorResponse{
		Error:   "Une erreur interne est survenue. Nos équipes ont été alertées.",
		Code:    CodeInternalError,
		TraceID: traceID,
	})
}
