package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/admin_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/infra_telemetry_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/scheduler_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/metrics"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/infra_telemetry_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/scheduler_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type errReadCloser struct {
	readErr  error
	closeErr error
	closed   bool
}

func (e *errReadCloser) Read(_ []byte) (int, error) {
	return 0, e.readErr
}

func (e *errReadCloser) Close() error {
	e.closed = true
	return e.closeErr
}

type failingResponseWriter struct {
	header http.Header
	status int
}

func (f *failingResponseWriter) Header() http.Header {
	if f.header == nil {
		f.header = make(http.Header)
	}
	return f.header
}

func (f *failingResponseWriter) WriteHeader(statusCode int) {
	f.status = statusCode
}

func (f *failingResponseWriter) Write(_ []byte) (int, error) {
	return 0, numan_error.New("simulated write failure")
}

func TestInternalMetricsMux_CLITelemetryAndSchedulerControl(t *testing.T) {
	_ = test.SetupTestRedis(t)

	cfg := scheduler_service.DefaultRegimeConfig()
	cfg.DownshiftHysteresis = 0
	eng := scheduler_service.NewEngine("fr-par", cfg, time.Now)
	eng.Register(scheduler_service.JobDefinition{
		Name:      "cli_trigger_demo",
		Category:  "hygiene",
		MinRegime: scheduler_models.RegimeDeepIdle,
		LockScope: scheduler_models.LockScopeLocalDC,
		Fn: func(_ context.Context, cp scheduler_models.JobCheckpoint, _ bool) (scheduler_models.JobCheckpoint, bool, error) {
			return cp, true, nil
		},
	})
	scheduler_service.SetDefault(eng)
	defer scheduler_service.SetDefault(nil)

	require.NoError(t, infra_telemetry_service.PublishPodHeartbeatOnce(context.Background(), infra_telemetry_service.HeartbeatConfig{
		DatacenterID: "fr-par",
		PodName:      "scheduler-0",
		Hostname:     "par-srv-01",
		Role:         "scheduler_node",
	}))
	_, err := infra_telemetry_service.RunTelemetryAggregationOnce(context.Background(), infra_telemetry_service.AggregatorConfig{
		DatacenterID: "fr-par",
		Scheduler:    eng,
	})
	require.NoError(t, err)

	mux := buildInternalMetricsMux("fr-par")

	// 1. GET /internal/cli-telemetry (Zero-JWT K8s API proxy endpoint)
	{
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/internal/cli-telemetry", nil))
		require.Equal(t, http.StatusOK, w.Code)

		var snap infra_telemetry_models.CLITelemetrySnapshot
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &snap))
		assert.Equal(t, "fr-par", snap.Datacenter)
		assert.NotEmpty(t, snap.Servers)
		assert.Equal(t, "standalone", snap.RedisTiers.Core.Mode)
	}

	// 2. POST /internal/scheduler/pause -> immediately pauses engine
	{
		req := httptest.NewRequest(http.MethodPost, "/internal/scheduler/pause", bytes.NewBufferString(`{"ttl_minutes":20,"reason":"k8s_node_drain"}`))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)

		paused, reason := eng.IsPaused(context.Background())
		assert.True(t, paused)
		assert.Equal(t, "k8s_node_drain", reason)
	}

	// 3. POST /internal/scheduler/resume -> lifts pause
	{
		req := httptest.NewRequest(http.MethodPost, "/internal/scheduler/resume", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)

		paused, _ := eng.IsPaused(context.Background())
		assert.False(t, paused)
	}

	// 4. POST /internal/scheduler/jobs/trigger -> triggers registered job via JSON body
	{
		req := httptest.NewRequest(http.MethodPost, "/internal/scheduler/jobs/trigger", bytes.NewBufferString(`{"job_name":"cli_trigger_demo","force":true}`))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)

		var out admin_models.SchedulerActionOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, "executed", out.Status)
		require.NotNil(t, out.Job)
		assert.Equal(t, "completed", out.Job.Status)
	}

	// 5. GET /metrics exposes Prometheus text format
	{
		metrics.Default().SetSchedulerMetricsProvider(eng.MetricsSnapshot)
		defer metrics.Default().SetSchedulerMetricsProvider(nil)

		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		require.Equal(t, http.StatusOK, w.Code)
		assert.Contains(t, w.Body.String(), "numan_process_uptime_seconds")
		assert.Contains(t, w.Body.String(), "numan_scheduler_regime")
	}
}

func TestInternalMetricsMux_ErrorHandlingAndSafety(t *testing.T) {
	_ = test.SetupTestRedis(t)

	cfg := scheduler_service.DefaultRegimeConfig()
	eng := scheduler_service.NewEngine("fr-par", cfg, time.Now)
	scheduler_service.SetDefault(eng)
	defer scheduler_service.SetDefault(nil)

	mux := buildInternalMetricsMux("fr-par")

	// Method not allowed checks
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodDelete, "/internal/cli-telemetry"},
		{http.MethodGet, "/internal/scheduler/pause"},
		{http.MethodGet, "/internal/scheduler/resume"},
		{http.MethodGet, "/internal/scheduler/jobs/trigger"},
	} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		assert.Equal(t, http.StatusMethodNotAllowed, w.Code, "%s %s", tc.method, tc.path)
	}

	// Failing body read & close errors are handled cleanly without panic
	for _, path := range []string{"/internal/cli-telemetry", "/internal/scheduler/pause", "/internal/scheduler/jobs/trigger"} {
		body := &errReadCloser{
			readErr:  numan_error.New("simulated read error"),
			closeErr: numan_error.New("simulated close error"),
		}
		req := httptest.NewRequest(http.MethodPost, path, body)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		assert.Equal(t, http.StatusBadRequest, w.Code, "path=%s", path)
		assert.True(t, body.closed, "request body must be closed on error for %s", path)
	}

	// Nonexistent scheduler job returns AppError HTTP status (404) and safe message
	{
		req := httptest.NewRequest(http.MethodPost, "/internal/scheduler/jobs/trigger", bytes.NewBufferString(`{"job_name":"nonexistent_job","force":true}`))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		assert.Equal(t, http.StatusNotFound, w.Code)
		assert.NotContains(t, w.Body.String(), "RESOURCE_NOT_FOUND")
	}

	// writeInternalJSON handles ResponseWriter error without panicking
	{
		fw := &failingResponseWriter{}
		assert.NotPanics(t, func() {
			writeInternalJSON(context.Background(), fw, http.StatusOK, map[string]string{"status": "ok"})
		})
		assert.Equal(t, http.StatusOK, fw.status)
	}

	// safeErrorMessage extracts AppError.Message and falls back for raw errors
	{
		appErr := numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "safe public message", numan_error.New("secret internal detail"))
		assert.Equal(t, "safe public message", safeErrorMessage(appErr, "fallback"))
		assert.Equal(t, "fallback", safeErrorMessage(numan_error.New("raw internal error"), "fallback"))
	}
}
