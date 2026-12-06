package middleware_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAccessLogMiddleware_LevelsFieldsAndNoiseControl(t *testing.T) {
	gin.SetMode(gin.TestMode)
	require.NoError(t, pkg.InitSnowflake(1))

	var buf bytes.Buffer
	orig := logger.Log
	logger.Log = zerolog.New(&buf).Level(zerolog.DebugLevel)
	t.Cleanup(func() {
		logger.Log = orig
	})

	r := gin.New()
	r.Use(middleware.TraceIDMiddleware())
	r.Use(middleware.CustomRecoveryMiddleware())
	r.Use(middleware.AccessLogMiddleware())
	r.Use(middleware.ClientMetaMiddleware())

	r.GET("/healthz", func(c *gin.Context) { c.Status(http.StatusOK) })
	r.GET("/readyz", func(c *gin.Context) { c.Status(http.StatusServiceUnavailable) })
	r.POST("/posts/set", func(c *gin.Context) {
		ctx := numan_log.WithUserID(c.Request.Context(), 4242)
		ctx = numan_log.WithSessionID(ctx, "9009")
		c.Request = c.Request.WithContext(ctx)
		c.Status(http.StatusCreated)
	})
	r.GET("/auth-fail", func(c *gin.Context) { c.Status(http.StatusUnauthorized) })
	r.GET("/rate-limit", func(c *gin.Context) { c.Status(http.StatusTooManyRequests) })
	r.GET("/bad-input", func(c *gin.Context) { c.Status(http.StatusBadRequest) })
	r.GET("/server-err", func(c *gin.Context) { c.Status(http.StatusInternalServerError) })

	tests := []struct {
		name          string
		method        string
		target        string
		expectedLevel string
		expectedRoute string
		expectedCode  int
		expectUserID  int64
		expectSession string
	}{
		{
			name:          "2xx business route logs INFO with user and session",
			method:        http.MethodPost,
			target:        "/posts/set?secret_token=should_not_appear",
			expectedLevel: "info",
			expectedRoute: "/posts/set",
			expectedCode:  http.StatusCreated,
			expectUserID:  4242,
			expectSession: "9009",
		},
		{
			name:          "healthy probe logs DEBUG",
			method:        http.MethodGet,
			target:        "/healthz",
			expectedLevel: "debug",
			expectedRoute: "/healthz",
			expectedCode:  http.StatusOK,
		},
		{
			name:          "failing probe 503 logs ERROR",
			method:        http.MethodGet,
			target:        "/readyz",
			expectedLevel: "error",
			expectedRoute: "/readyz",
			expectedCode:  http.StatusServiceUnavailable,
		},
		{
			name:          "401 logs WARN",
			method:        http.MethodGet,
			target:        "/auth-fail",
			expectedLevel: "warn",
			expectedRoute: "/auth-fail",
			expectedCode:  http.StatusUnauthorized,
		},
		{
			name:          "429 logs WARN",
			method:        http.MethodGet,
			target:        "/rate-limit",
			expectedLevel: "warn",
			expectedRoute: "/rate-limit",
			expectedCode:  http.StatusTooManyRequests,
		},
		{
			name:          "400 logs DEBUG",
			method:        http.MethodGet,
			target:        "/bad-input",
			expectedLevel: "debug",
			expectedRoute: "/bad-input",
			expectedCode:  http.StatusBadRequest,
		},
		{
			name:          "unmatched 404 uses bounded route placeholder and logs DEBUG",
			method:        http.MethodGet,
			target:        "/does/not/exist/12345",
			expectedLevel: "debug",
			expectedRoute: "unmatched",
			expectedCode:  http.StatusNotFound,
		},
		{
			name:          "500 logs ERROR",
			method:        http.MethodGet,
			target:        "/server-err",
			expectedLevel: "error",
			expectedRoute: "/server-err",
			expectedCode:  http.StatusInternalServerError,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			buf.Reset()
			req := httptest.NewRequest(tc.method, tc.target, nil)
			req.RemoteAddr = "198.51.100.25:4444"
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			assert.Equal(t, tc.expectedCode, w.Code)
			raw := buf.String()
			assert.NotContains(t, raw, "secret_token")
			assert.Equal(t, 1, bytes.Count(buf.Bytes(), []byte(`"ip_address"`)), "ip_address must not be duplicated")

			var entry map[string]any
			require.NoError(t, json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &entry))
			assert.Equal(t, tc.expectedLevel, entry["level"])
			assert.Equal(t, "http_request_completed", entry["message"])
			assert.Equal(t, tc.method, entry[numan_log.LogKeyMethod])
			assert.Equal(t, tc.expectedRoute, entry[numan_log.LogKeyRoute])
			assert.Equal(t, float64(tc.expectedCode), entry[numan_log.LogKeyHTTPStatus])
			assert.NotEmpty(t, entry[numan_log.LogKeyTraceID])
			assert.Equal(t, "198.51.100.25", entry[numan_log.LogKeyIPAddress])
			_, hasLatency := entry[numan_log.LogKeyLatency]
			assert.True(t, hasLatency)

			if tc.expectUserID != 0 {
				assert.Equal(t, float64(tc.expectUserID), entry[numan_log.LogKeyUserID])
			}
			if tc.expectSession != "" {
				assert.Equal(t, tc.expectSession, entry[numan_log.LogKeySessionID])
			}
		})
	}
}
