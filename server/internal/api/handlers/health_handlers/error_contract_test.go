package health_handlers_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/health_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/health_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/health_service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHealthHandlers_PublicContractAndErrorIsolation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() {
		health_service.SetNodeIdentity("", "", 0)
		health_service.SetShuttingDown(false)
	})

	okFn := func(context.Context) error { return nil }
	secretErrFn := func(context.Context) error {
		return numan_error.New("pq: password=SENTINEL_DB_PASS_HEALTH host=10.0.0.42 dbname=numan")
	}

	r := gin.New()
	r.GET("/healthz", health_handlers.LivenessHandler)
	r.GET("/readyz", health_handlers.NewReadinessHandler(health_service.ReadinessChecker{
		CheckRedis:        okFn,
		CheckRedisObjects: okFn,
		CheckPostgres:     okFn,
		CheckMongo:        okFn,
	}))
	r.GET("/readyz-fail", health_handlers.NewReadinessHandler(health_service.ReadinessChecker{
		CheckRedis:        secretErrFn,
		CheckRedisObjects: secretErrFn,
		CheckPostgres:     secretErrFn,
		CheckMongo:        secretErrFn,
	}))

	t.Run("GET /healthz is public and returns 200 JSON without auth", func(t *testing.T) {
		health_service.SetNodeIdentity("dc-eu-1", "api_node", 7)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))

		require.Equal(t, http.StatusOK, w.Code)
		assert.Contains(t, w.Header().Get("Content-Type"), "application/json")

		var out health_models.LivenessOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, "alive", out.Status)
		assert.Equal(t, "api_node", out.Role)
		assert.Equal(t, "dc-eu-1", out.Datacenter)
		assert.Equal(t, int64(7), out.NodeID)
	})

	t.Run("POST /healthz and POST /readyz return 404 on GET-only routes", func(t *testing.T) {
		for _, path := range []string{"/healthz", "/readyz"} {
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
			assert.Equal(t, http.StatusNotFound, w.Code, "path=%s", path)
		}
	})

	t.Run("GET /readyz returns 503 with sanitized checks and zero internal error leaks", func(t *testing.T) {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz-fail", nil))

		require.Equal(t, http.StatusServiceUnavailable, w.Code)
		assert.Contains(t, w.Header().Get("Content-Type"), "application/json")

		body := w.Body.String()
		assert.NotContains(t, body, "SENTINEL_DB_PASS_HEALTH")
		assert.NotContains(t, body, "10.0.0.42")
		assert.NotContains(t, body, "pq:")

		var out health_models.ReadinessOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, "not_ready", out.Status)
		assert.Equal(t, "error", out.Checks["redis_core"])
		assert.Equal(t, "error", out.Checks["postgres"])
		assert.Equal(t, "error", out.Checks["mongo"])
	})

	t.Run("GET /readyz returns 503 shutting_down when graceful drain is active", func(t *testing.T) {
		health_service.SetShuttingDown(true)
		defer health_service.SetShuttingDown(false)

		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))

		require.Equal(t, http.StatusServiceUnavailable, w.Code)
		var out health_models.ReadinessOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, "shutting_down", out.Status)
	})
}
