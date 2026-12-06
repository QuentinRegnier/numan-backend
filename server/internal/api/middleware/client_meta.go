package middleware

import (
	"net"
	"strconv"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/gin-gonic/gin"
)

// ClientMetaMiddleware extracts the real client IP, source port, and hashed User-Agent into
// the request context for non-blocking LCEN Décret 2021-1362 activity logging, CNIL vault audits,
// and structured log correlation.
func ClientMetaMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		ip := compliance_models.NormalizeClientIP(c.ClientIP())
		port := extractClientSourcePort(c)
		uaHash := compliance_models.HashUserAgent(c.GetHeader("User-Agent"))

		ctx := compliance_models.WithClientMeta(c.Request.Context(), compliance_models.ClientMeta{
			IP:            ip,
			SourcePort:    port,
			UserAgentHash: uaHash,
		})
		ctx = numan_log.WithIPAddress(ctx, ip)
		c.Set(numan_log.LogKeyIPAddress, ip)
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

func extractClientSourcePort(c *gin.Context) int {
	for _, hdr := range []string{"X-Forwarded-Port", "X-Real-Port"} {
		if raw := strings.TrimSpace(c.GetHeader(hdr)); raw != "" {
			if idx := strings.IndexByte(raw, ','); idx >= 0 {
				raw = strings.TrimSpace(raw[:idx])
			}
			if p, err := strconv.Atoi(raw); err == nil && p > 0 && p <= 65535 {
				return p
			}
		}
	}
	if c.Request != nil && c.Request.RemoteAddr != "" {
		if _, portStr, err := net.SplitHostPort(c.Request.RemoteAddr); err == nil {
			if p, err := strconv.Atoi(portStr); err == nil && p > 0 && p <= 65535 {
				return p
			}
		}
	}
	return 0
}
