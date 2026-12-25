package health_handlers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/health_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/health_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/health_service"
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type healthLoggingSecrets struct {
	JWT        string
	HMACSig    string
	XSecret    string
	DBInternal string
}

func defaultHealthLoggingSecrets() healthLoggingSecrets {
	return healthLoggingSecrets{
		JWT:        "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.SENTINEL_JWT_HEALTH_PAYLOAD.sentinel_sig",
		HMACSig:    "deadbeef_SENTINEL_HMAC_SIG_HEALTH_998877",
		XSecret:    "SENTINEL_X_SECRET_HEALTH_12345",
		DBInternal: "pq: password=SENTINEL_DB_PASS_HEALTH host=10.0.0.99 dbname=numan",
	}
}

type syncHealthLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncHealthLogBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncHealthLogBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func (s *syncHealthLogBuffer) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf.Reset()
}

func captureHealthTestLogger(t *testing.T) *syncHealthLogBuffer {
	t.Helper()
	sb := &syncHealthLogBuffer{}
	origLog := logger.Log
	origLevel := zerolog.GlobalLevel()
	zerolog.SetGlobalLevel(zerolog.DebugLevel)
	logger.Log = zerolog.New(sb)
	t.Cleanup(func() {
		logger.Log = origLog
		zerolog.SetGlobalLevel(origLevel)
	})
	return sb
}

func buildHealthLoggingRouter(traceID string, checker health_service.ReadinessChecker) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(middleware.AccessLogMiddleware())
	r.Use(func(c *gin.Context) {
		if traceID != "" {
			c.Set(numan_log.LogKeyTraceID, traceID)
			c.Request = c.Request.WithContext(numan_log.WithTraceID(c.Request.Context(), traceID))
		}
		c.Next()
	})
	r.GET("/healthz", health_handlers.LivenessHandler)
	r.GET("/readyz", health_handlers.NewReadinessHandler(checker))
	return r
}

func performHealthLoggingRequest(r *gin.Engine, path string, secrets healthLoggingSecrets) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+secrets.JWT)
	req.Header.Set("X-Signature", secrets.HMACSig)
	req.Header.Set("X-Secret", secrets.XSecret)
	req.RemoteAddr = "198.51.100.10:12345"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func assertHealthNoLeaks(t *testing.T, logs, respBody string, secrets healthLoggingSecrets) {
	t.Helper()
	for _, secret := range []string{secrets.JWT, secrets.HMACSig, secrets.XSecret} {
		assert.NotContains(t, logs, secret, "structured logs must never leak secret %q", secret)
		assert.NotContains(t, respBody, secret, "HTTP response must never leak secret %q", secret)
	}
	for _, internalLeak := range []string{"SENTINEL_DB_PASS_HEALTH", "pq:", "10.0.0.99"} {
		assert.NotContains(t, respBody, internalLeak, "HTTP response must never leak internal error detail %q", internalLeak)
	}
}

func TestHealthHandlers_NominalAndDegraded_StructuredLogsAndZeroSecretLeaks(t *testing.T) {
	t.Cleanup(func() {
		health_service.SetNodeIdentity("", "", 0)
		health_service.SetShuttingDown(false)
	})

	logBuf := captureHealthTestLogger(t)
	secrets := defaultHealthLoggingSecrets()
	okFn := func(context.Context) error { return nil }
	degradedFn := func(context.Context) error { return numan_error.New(secrets.DBInternal) }

	t.Run("GET /healthz 200 OK emits http_request_completed with trace_id and zero secret leaks", func(t *testing.T) {
		logBuf.Reset()
		health_service.SetNodeIdentity("dc-eu-1", "api_node", 3)
		router := buildHealthLoggingRouter("trace-health-live-200", health_service.ReadinessChecker{})

		w := performHealthLoggingRequest(router, "/healthz", secrets)
		require.Equal(t, http.StatusOK, w.Code)

		var out health_models.LivenessOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, "alive", out.Status)

		logs := logBuf.String()
		assertHealthNoLeaks(t, logs, w.Body.String(), secrets)
		assert.Contains(t, logs, `"trace_id":"trace-health-live-200"`)
		assert.Contains(t, logs, `"http_request_completed"`)
		assert.Contains(t, logs, `"route":"/healthz"`)
	})

	t.Run("GET /readyz 200 OK degraded emits http_request_completed with trace_id and zero secret leaks", func(t *testing.T) {
		logBuf.Reset()
		router := buildHealthLoggingRouter("trace-health-ready-degraded", health_service.ReadinessChecker{
			CheckRedis:        okFn,
			CheckRedisObjects: degradedFn,
			CheckPostgres:     okFn,
			CheckMongo:        okFn,
		})

		w := performHealthLoggingRequest(router, "/readyz", secrets)
		require.Equal(t, http.StatusOK, w.Code)

		var out health_models.ReadinessOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, "ready", out.Status)
		assert.Equal(t, "degraded", out.Checks["redis_objects"])

		logs := logBuf.String()
		assertHealthNoLeaks(t, logs, w.Body.String(), secrets)
		assert.Contains(t, logs, `"trace_id":"trace-health-ready-degraded"`)
		assert.Contains(t, logs, `"http_request_completed"`)
		assert.Contains(t, logs, `"route":"/readyz"`)
	})

	t.Run("GET /readyz 503 not_ready emits structured warn/error log with trace_id and zero internal leaks", func(t *testing.T) {
		logBuf.Reset()
		router := buildHealthLoggingRouter("trace-health-ready-503", health_service.ReadinessChecker{
			CheckRedis:    degradedFn,
			CheckPostgres: okFn,
			CheckMongo:    okFn,
		})

		w := performHealthLoggingRequest(router, "/readyz", secrets)
		require.Equal(t, http.StatusServiceUnavailable, w.Code)

		var out health_models.ReadinessOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, "not_ready", out.Status)
		assert.Equal(t, "error", out.Checks["redis_core"])

		logs := logBuf.String()
		assertHealthNoLeaks(t, logs, w.Body.String(), secrets)
		assert.Contains(t, logs, `"trace_id":"trace-health-ready-503"`)
		assert.Contains(t, logs, `"http_request_completed"`)
		assert.Contains(t, logs, `"route":"/readyz"`)
	})

	t.Run("GET /readyz 503 shutting_down emits structured log with trace_id and zero leaks", func(t *testing.T) {
		logBuf.Reset()
		health_service.SetShuttingDown(true)
		defer health_service.SetShuttingDown(false)

		router := buildHealthLoggingRouter("trace-health-ready-shutdown", health_service.ReadinessChecker{
			CheckRedis:    okFn,
			CheckPostgres: okFn,
			CheckMongo:    okFn,
		})

		w := performHealthLoggingRequest(router, "/readyz", secrets)
		require.Equal(t, http.StatusServiceUnavailable, w.Code)

		var out health_models.ReadinessOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, "shutting_down", out.Status)

		logs := logBuf.String()
		assertHealthNoLeaks(t, logs, w.Body.String(), secrets)
		assert.Contains(t, logs, `"trace_id":"trace-health-ready-shutdown"`)
		assert.Contains(t, logs, `"http_request_completed"`)
		assert.Contains(t, logs, `"route":"/readyz"`)
	})
}
