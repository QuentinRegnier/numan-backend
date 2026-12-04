package middleware_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClientMetaMiddlewareExtractsIPPortAndHashedUA(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(middleware.ClientMetaMiddleware())

	var captured compliance_models.ClientMeta
	router.GET("/ping", func(c *gin.Context) {
		captured = compliance_models.ClientMetaFromContext(c.Request.Context())
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/ping", nil)
	req.RemoteAddr = "198.51.100.25:54321"
	req.Header.Set("User-Agent", "NumanClient/1.0")
	req.Header.Set("X-Forwarded-Port", "61234")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "198.51.100.25", captured.IP)
	assert.Equal(t, 61234, captured.SourcePort)
	assert.Equal(t, compliance_models.HashUserAgent("NumanClient/1.0"), captured.UserAgentHash)
}

func TestClientMetaMiddlewareFallsBackToRemoteAddrPort(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(middleware.ClientMetaMiddleware())

	var captured compliance_models.ClientMeta
	router.GET("/ping", func(c *gin.Context) {
		captured = compliance_models.ClientMetaFromContext(c.Request.Context())
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/ping", nil)
	req.RemoteAddr = "203.0.113.9:49152"
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "203.0.113.9", captured.IP)
	assert.Equal(t, 49152, captured.SourcePort)
	assert.Empty(t, captured.UserAgentHash)
}
