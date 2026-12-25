package main

import (
	"context"
	json "github.com/goccy/go-json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/admin_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/metrics"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/infra_telemetry_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/scheduler_service"
)

// buildInternalMetricsMux construit le routeur interne (:9090, jamais exposé par Traefik Ingress)
// consommé par Prometheus et par numan-cli via le proxy Kubernetes API (client-go over WireGuard).
func buildInternalMetricsMux(defaultDatacenter string) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("/metrics", metrics.Handler())
	mux.HandleFunc("/internal/cli-telemetry", handleInternalCLITelemetry(defaultDatacenter))
	mux.HandleFunc("/internal/scheduler/pause", handleInternalSchedulerPause)
	mux.HandleFunc("/internal/scheduler/resume", handleInternalSchedulerResume)
	mux.HandleFunc("/internal/scheduler/jobs/trigger", handleInternalSchedulerTrigger)
	return mux
}

func closeRequestBody(ctx context.Context, body io.Closer, endpoint string) {
	if body == nil {
		return
	}
	if err := body.Close(); err != nil {
		numan_log.Warn(ctx).Err(err).Route(endpoint).Msg("internal_http_body_close_failed")
	}
}

func safeErrorMessage(err error, fallback string) string {
	if appErr, ok := numan_error.AsAppError(err); ok && appErr.Message != "" {
		return appErr.Message
	}
	return fallback
}

func handleInternalCLITelemetry(defaultDatacenter string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			writeInternalJSON(ctx, w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		dc := defaultDatacenter
		if r.Method == http.MethodPost && r.Body != nil {
			defer closeRequestBody(ctx, r.Body, "/internal/cli-telemetry")
			body, err := io.ReadAll(io.LimitReader(r.Body, 4096))
			if err != nil {
				numan_log.Warn(ctx).Err(err).Route("/internal/cli-telemetry").Msg("internal_http_body_read_failed")
				writeInternalJSON(ctx, w, http.StatusBadRequest, map[string]string{"error": "failed to read request body"})
				return
			}
			if len(strings.TrimSpace(string(body))) > 0 {
				var input admin_models.GetTelemetryOverviewInput
				if errJ := json.Unmarshal(body, &input); errJ != nil {
					writeInternalJSON(ctx, w, http.StatusBadRequest, map[string]string{"error": "invalid json payload"})
					return
				}
				if errV := input.Validate(); errV != nil {
					writeInternalJSON(ctx, w, http.StatusBadRequest, map[string]string{"error": safeErrorMessage(errV, "invalid payload")})
					return
				}
				if input.Datacenter != "" {
					dc = input.Datacenter
				}
			}
		}
		snap, err := infra_telemetry_service.GetOrComputeTelemetrySnapshot(ctx, dc)
		if err != nil {
			numan_log.Error(ctx).Err(err).Datacenter(dc).Route("/internal/cli-telemetry").Msg("internal_cli_telemetry_failed")
			writeInternalJSON(ctx, w, http.StatusInternalServerError, map[string]string{"error": "failed to collect telemetry snapshot"})
			return
		}
		writeInternalJSON(ctx, w, http.StatusOK, snap)
	}
}

func handleInternalSchedulerPause(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if r.Method != http.MethodPost {
		writeInternalJSON(ctx, w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var payload admin_models.PauseSchedulerInput
	if r.Body != nil {
		defer closeRequestBody(ctx, r.Body, "/internal/scheduler/pause")
		body, err := io.ReadAll(io.LimitReader(r.Body, 8192))
		if err != nil {
			numan_log.Warn(ctx).Err(err).Route("/internal/scheduler/pause").Msg("internal_http_body_read_failed")
			writeInternalJSON(ctx, w, http.StatusBadRequest, map[string]string{"error": "failed to read request body"})
			return
		}
		if len(strings.TrimSpace(string(body))) > 0 {
			if errJ := json.Unmarshal(body, &payload); errJ != nil {
				writeInternalJSON(ctx, w, http.StatusBadRequest, map[string]string{"error": "invalid json payload"})
				return
			}
		}
	}
	if err := payload.Validate(); err != nil {
		writeInternalJSON(ctx, w, http.StatusBadRequest, map[string]string{"error": safeErrorMessage(err, "invalid payload")})
		return
	}
	ttlMin := payload.TTLMinutes
	if ttlMin <= 0 {
		ttlMin = 30
	}
	reason := payload.Reason
	if reason == "" {
		reason = "cli_maintenance_pause"
	}

	if err := scheduler_service.PauseGlobal(ctx, time.Duration(ttlMin)*time.Minute, reason); err != nil {
		numan_log.Error(ctx).Err(err).Int("ttl_minutes", ttlMin).Str("reason", reason).Msg("internal_scheduler_pause_failed")
		writeInternalJSON(ctx, w, http.StatusInternalServerError, map[string]string{"error": "failed to pause scheduler"})
		return
	}
	numan_log.Info(ctx).Int("ttl_minutes", ttlMin).Str("reason", reason).Msg("internal_scheduler_paused")
	writeInternalJSON(ctx, w, http.StatusOK, admin_models.SchedulerActionOutput{
		Status:     "paused",
		TTLMinutes: ttlMin,
		Reason:     reason,
	})
}

func handleInternalSchedulerResume(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if r.Method != http.MethodPost {
		writeInternalJSON(ctx, w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if err := scheduler_service.ResumeGlobal(ctx); err != nil {
		numan_log.Error(ctx).Err(err).Msg("internal_scheduler_resume_failed")
		writeInternalJSON(ctx, w, http.StatusInternalServerError, map[string]string{"error": "failed to resume scheduler"})
		return
	}
	numan_log.Info(ctx).Msg("internal_scheduler_resumed")
	writeInternalJSON(ctx, w, http.StatusOK, admin_models.SchedulerActionOutput{
		Status: "resumed",
	})
}

func handleInternalSchedulerTrigger(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if r.Method != http.MethodPost {
		writeInternalJSON(ctx, w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var payload admin_models.TriggerSchedulerJobInput
	if r.Body != nil {
		defer closeRequestBody(ctx, r.Body, "/internal/scheduler/jobs/trigger")
		body, err := io.ReadAll(io.LimitReader(r.Body, 8192))
		if err != nil {
			numan_log.Warn(ctx).Err(err).Route("/internal/scheduler/jobs/trigger").Msg("internal_http_body_read_failed")
			writeInternalJSON(ctx, w, http.StatusBadRequest, map[string]string{"error": "failed to read request body"})
			return
		}
		if len(strings.TrimSpace(string(body))) == 0 {
			writeInternalJSON(ctx, w, http.StatusBadRequest, map[string]string{"error": "json payload required"})
			return
		}
		if errJ := json.Unmarshal(body, &payload); errJ != nil {
			writeInternalJSON(ctx, w, http.StatusBadRequest, map[string]string{"error": "invalid json payload"})
			return
		}
	}
	if err := payload.Validate(); err != nil {
		writeInternalJSON(ctx, w, http.StatusBadRequest, map[string]string{"error": safeErrorMessage(err, "invalid payload")})
		return
	}

	st, queued, err := scheduler_service.TriggerJobGlobal(ctx, payload.JobName, payload.Force)
	if err != nil {
		numan_log.Warn(ctx).Err(err).Job(payload.JobName).Bool("force", payload.Force).Msg("internal_scheduler_job_trigger_failed")
		code := http.StatusInternalServerError
		if appErr, ok := numan_error.AsAppError(err); ok {
			code = appErr.HTTPStatus
		}
		writeInternalJSON(ctx, w, code, map[string]string{"error": safeErrorMessage(err, "failed to trigger scheduler job")})
		return
	}
	status := "executed"
	httpCode := http.StatusOK
	if queued {
		status = "queued_remote_trigger"
		httpCode = http.StatusAccepted
	}
	numan_log.Info(ctx).Job(payload.JobName).Bool("force", payload.Force).Bool("queued", queued).Msg("internal_scheduler_job_triggered")
	writeInternalJSON(ctx, w, httpCode, admin_models.SchedulerActionOutput{
		Status: status,
		Job:    st,
		Queued: queued,
	})
}

func writeInternalJSON(ctx context.Context, w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		numan_log.Warn(ctx).Err(err).Int(numan_log.LogKeyHTTPStatus, status).Msg("internal_http_json_encode_failed")
	}
}
