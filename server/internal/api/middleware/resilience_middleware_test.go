package middleware_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestContextPropagation_TraceIDClientMetaJWT(t *testing.T) {
	gin.SetMode(gin.TestMode)
	require.NoError(t, pkg.InitSnowflake(1))
	t.Setenv("JWT_SECRET", "unit-test-jwt-secret")

	var gotTraceID string
	var gotUserID int64
	var gotGinUserID any
	var gotIP string

	r := gin.New()
	r.Use(middleware.TraceIDMiddleware())
	r.Use(middleware.ClientMetaMiddleware())
	r.Use(middleware.JWTMiddleware())
	r.GET("/probe", func(c *gin.Context) {
		reqCtx := c.Request.Context()
		gotTraceID = numan_log.TraceIDFromContext(reqCtx)
		gotUserID = numan_log.UserIDFromContext(reqCtx)
		gotIP = numan_log.IPAddressFromContext(reqCtx)
		gotGinUserID, _ = c.Get("userID")
		c.Status(http.StatusOK)
	})

	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": float64(98765),
		"dev": "device-xyz",
		"exp": float64(time.Now().Add(time.Hour).Unix()),
	})
	signed, err := tok.SignedString([]byte("unit-test-jwt-secret"))
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/probe", nil)
	req.RemoteAddr = "203.0.113.42:54321"
	req.Header.Set("Authorization", "Bearer "+signed)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.NotEmpty(t, gotTraceID)
	assert.Equal(t, gotTraceID, w.Header().Get("X-Trace-ID"))
	assert.Equal(t, int64(98765), gotUserID)
	assert.Equal(t, int64(98765), gotGinUserID)
	assert.Equal(t, "203.0.113.42", gotIP)
}

func TestCustomRecoveryMiddleware_NotShadowedBySetupCommonMiddlewares(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))

	var buf bytes.Buffer
	orig := logger.Log
	logger.Log = zerolog.New(&buf)
	t.Cleanup(func() {
		logger.Log = orig
	})

	r := gin.New()
	r.Use(middleware.TraceIDMiddleware())
	r.Use(middleware.CustomRecoveryMiddleware())
	api.SetupCommonMiddlewares(r)
	r.GET("/boom", func(c *gin.Context) {
		panic("synthetic panic")
	})

	req := httptest.NewRequest(http.MethodGet, "/boom", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
	var resp numan_error.PublicErrorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, numan_error.CodeInternalError, resp.Code)
	assert.NotEmpty(t, resp.TraceID)
	assert.NotEqual(t, "unknown_panic", resp.TraceID)

	assert.Equal(t, 1, bytes.Count(buf.Bytes(), []byte(`"trace_id"`)), "trace_id must appear once in panic log")

	var entry map[string]any
	require.NoError(t, json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &entry))
	assert.Equal(t, "error", entry["level"])
	assert.Equal(t, "panic_recovered", entry["message"])
	assert.Equal(t, resp.TraceID, entry[numan_log.LogKeyTraceID])
	assert.Equal(t, "synthetic panic", entry["panic_reason"])
}
