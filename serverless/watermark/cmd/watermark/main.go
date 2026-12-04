package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/QuentinRegnier/numan-backend/serverless/watermark/internal/auth"
	"github.com/QuentinRegnier/numan-backend/serverless/watermark/internal/codec"
	"github.com/QuentinRegnier/numan-backend/serverless/watermark/internal/config"
	imageproc "github.com/QuentinRegnier/numan-backend/serverless/watermark/internal/image"
	"github.com/QuentinRegnier/numan-backend/serverless/watermark/internal/observability"
	"github.com/QuentinRegnier/numan-backend/serverless/watermark/internal/storage"
	"github.com/QuentinRegnier/numan-backend/serverless/watermark/internal/workerclient"
)

const (
	statusRendered = int16(2)
	statusFailed   = int16(3)
)

// Service encapsulates the standalone watermark HTTP handlers and dependencies.
type Service struct {
	cfg          *config.Config
	verifier     *auth.Verifier
	storage      storage.Reader
	coordinator  *workerclient.Coordinator
	metrics      *observability.Metrics
	logger       *observability.Logger
	shuttingDown atomic.Bool
	nowFn        func() time.Time
}

func main() {
	cfg, err := config.LoadFromEnv()
	if err != nil {
		bootstrapLogger := observability.NewLogger(os.Stdout, "error", "unconfigured")
		bootstrapLogger.Error("invalid watermark service configuration", "error", err.Error())
		os.Exit(1)
	}

	logger := observability.NewLogger(os.Stdout, cfg.LogLevel, cfg.DatacenterID)
	metrics := observability.NewMetrics(cfg.DatacenterID)

	var verifier *auth.Verifier
	switch cfg.CapabilityAlg {
	case "ed25519":
		verifier, err = auth.NewEd25519Verifier(cfg.CapabilityPublicKeys, cfg.CapabilityAudience, cfg.MaxCapabilityTTLSec, cfg.MaxClockSkewSec)
	case "hmac-sha256":
		verifier, err = auth.NewHMACVerifier(cfg.CapabilityHMACKeys, cfg.CapabilityAudience, cfg.MaxCapabilityTTLSec, cfg.MaxClockSkewSec)
	}
	if err != nil {
		logger.Error("failed to initialize capability verifier", "error", err.Error())
		os.Exit(1)
	}

	minioReader, err := storage.NewMinioReader(
		cfg.MinioEndpoint,
		cfg.MinioAccessKey,
		cfg.MinioSecretKey,
		cfg.MinioBucketName,
		cfg.MinioUseSSL,
		cfg.MaxSourceImageBytes,
	)
	if err != nil {
		logger.Error("failed to initialize MinIO reader", "error", err.Error())
		os.Exit(1)
	}

	workerAPI, err := workerclient.NewHTTPClient(
		cfg.WorkerIngestURL,
		cfg.DatacenterID,
		cfg.WorkerIngestKeyID,
		cfg.WorkerIngestSecret,
		cfg.WorkerIngestTimeout,
	)
	if err != nil {
		logger.Error("failed to initialize worker-ingest client", "error", err.Error())
		os.Exit(1)
	}

	coordinator, err := workerclient.NewCoordinator(
		workerAPI,
		cfg.LeaseBlockSize,
		cfg.LeaseRefillRatio,
		cfg.CanonicalCacheTTL,
		cfg.CanonicalCacheMax,
		cfg.AsyncQueueSize,
		metrics,
		logger,
	)
	if err != nil {
		logger.Error("failed to initialize HiLo coordinator", "error", err.Error())
		os.Exit(1)
	}

	svc := &Service{
		cfg:         cfg,
		verifier:    verifier,
		storage:     minioReader,
		coordinator: coordinator,
		metrics:     metrics,
		logger:      logger,
		nowFn:       time.Now,
	}

	srv := newHTTPServer(cfg.Port, svc.Handler())
	metricsMux := http.NewServeMux()
	metricsMux.Handle("/metrics", metrics.Handler())
	metricsSrv := &http.Server{
		Addr:              ":" + cfg.MetricsPort,
		Handler:           metricsMux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	sigCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stopSignals()

	go func() {
		if err := metricsSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Warn("metrics server stopped with error", "metrics_port", cfg.MetricsPort, "error", err.Error())
		}
	}()

	srvErrCh := make(chan error, 1)
	go func() {
		logger.Info("standalone watermark service listening",
			"port", cfg.Port,
			"metrics_port", cfg.MetricsPort,
			"capability_alg", cfg.CapabilityAlg,
		)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			srvErrCh <- err
		}
		close(srvErrCh)
	}()

	select {
	case err := <-srvErrCh:
		if err != nil {
			coordinator.Close()
			logger.Error("fatal HTTP server error", "error", err.Error())
			os.Exit(1)
		}
	case <-sigCtx.Done():
		svc.shuttingDown.Store(true)
		logger.Info("shutdown signal received; draining in-flight watermark requests")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		if err := srv.Shutdown(shutdownCtx); err != nil {
			logger.Warn("HTTP server shutdown forced", "error", err.Error())
		}
		if err := metricsSrv.Shutdown(shutdownCtx); err != nil {
			logger.Warn("metrics server shutdown forced", "error", err.Error())
		}
		cancel()
		coordinator.Close()
		logger.Info("standalone watermark service stopped cleanly")
	}
}

func newHTTPServer(port string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              ":" + port,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

// Handler builds the HTTP ServeMux exposing /healthz, /readyz, and /process.
func (s *Service) Handler() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/readyz", s.handleReadyz)
	mux.HandleFunc("/process", s.handleProcess)
	return mux
}

func (s *Service) handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, `{"status":"alive"}`)
}

func (s *Service) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if s.shuttingDown.Load() {
		writeJSON(w, http.StatusServiceUnavailable, `{"status":"shutting_down"}`)
		return
	}
	if s.verifier == nil || s.storage == nil || s.coordinator == nil {
		writeJSON(w, http.StatusServiceUnavailable, `{"status":"not_ready"}`)
		return
	}
	writeJSON(w, http.StatusOK, `{"status":"ready"}`)
}

func (s *Service) handleProcess(w http.ResponseWriter, r *http.Request) {
	start := s.nowFn()
	s.metrics.IncInFlight()
	defer s.metrics.DecInFlight()

	// Strict security and anti-caching headers on EVERY /process response (success and error).
	setWatermarkSecurityHeaders(w)

	// 1. Verify opaque capability token (`?cap=...`) and enforce GET only.
	capToken := r.URL.Query().Get("cap")
	claims, vErr := s.verifier.Verify(capToken, r.Method, start)
	if vErr != nil {
		s.metrics.IncAuthFailure(vErr.Reason)
		s.metrics.IncRequest("/process", vErr.HTTPStatus)
		// Never log raw capability tokens, signed query strings, object keys, or user IDs.
		s.logger.Warn("watermark capability rejected",
			"reason", vErr.Reason,
			"http_status", vErr.HTTPStatus,
		)
		writeErrorJSON(w, vErr.HTTPStatus, vErr.Reason, vErr.Message)
		return
	}

	// 2. Resolve authoritative canonical 61-bit watermark ID BEFORE rendering.
	// Critical invariant: NEVER render an image with an unresolved candidate ID.
	var canonicalID int64
	if claims.WatermarkID > 0 {
		canonicalID = claims.WatermarkID
	} else {
		scope := workerclient.DeliveryScope{
			MediaID:            claims.MediaID,
			MediaVersionOrETag: claims.ObjectETag,
			RecipientID:        claims.RecipientID,
			ContextType:        claims.ContextType,
			ContextID:          claims.ContextID,
		}
		var err error
		canonicalID, err = s.coordinator.ResolveCanonicalWatermarkID(
			r.Context(),
			scope,
			claims.AuthorID,
			claims.JTI,
			claims.IssuedAt*1000,
		)
		if err != nil {
			s.metrics.IncRequest("/process", http.StatusServiceUnavailable)
			s.logger.Error("failed to resolve canonical watermark ID (fail-closed)",
				"error", err.Error(),
			)
			writeErrorJSON(w, http.StatusServiceUnavailable, "watermark_resolution_unavailable", "watermark service temporarily unavailable")
			return
		}
	}

	// 3. Fetch source image completely in RAM (Zero Disk) via read-only MinIO client.
	expectedETag := claims.ObjectETag
	if !s.cfg.RequireStrictETag && len(expectedETag) > 0 && expectedETag[0] != 'e' {
		expectedETag = ""
	}
	srcObj, err := s.storage.GetObject(r.Context(), claims.ObjectKey, expectedETag)
	if err != nil {
		status := http.StatusServiceUnavailable
		code := "storage_unavailable"
		switch {
		case errors.Is(err, storage.ErrObjectNotFound):
			status = http.StatusNotFound
			code = "media_not_found"
		case errors.Is(err, storage.ErrETagMismatch):
			status = http.StatusGone
			code = "media_version_changed"
		case errors.Is(err, storage.ErrObjectTooLarge):
			status = http.StatusRequestEntityTooLarge
			code = "media_too_large"
		}
		s.metrics.IncRequest("/process", status)
		s.emitRenderEvent(canonicalID, claims, start, statusFailed, code)
		s.logger.Warn("source media retrieval failed", "error_code", code, "http_status", status)
		writeErrorJSON(w, status, code, "unable to fetch media")
		return
	}

	// 4. Decode AVIF in RAM.
	srcImg, err := imageproc.DecodeAVIF(srcObj.Data)
	if err != nil {
		s.metrics.IncRequest("/process", http.StatusUnprocessableEntity)
		s.emitRenderEvent(canonicalID, claims, start, statusFailed, "avif_decode_failed")
		s.logger.Error("source AVIF decode failed", "error", err.Error())
		writeErrorJSON(w, http.StatusUnprocessableEntity, "avif_decode_failed", "invalid source media")
		return
	}

	// 5. Embed canonical 61-bit BCH5-protected watermark ID in DCT luminance domain.
	watermarkedImg, err := codec.EmbedWatermarkID(srcImg, canonicalID)
	if err != nil {
		s.metrics.IncRequest("/process", http.StatusUnprocessableEntity)
		s.emitRenderEvent(canonicalID, claims, start, statusFailed, "dct_embed_failed")
		s.logger.Error("DCT watermark embed failed", "error", err.Error())
		writeErrorJSON(w, http.StatusUnprocessableEntity, "dct_embed_failed", "unable to watermark media")
		return
	}

	// 6. Re-encode watermarked image to AVIF in RAM.
	outBytes, err := imageproc.EncodeAVIF(watermarkedImg, s.cfg.AVIFQuality, s.cfg.AVIFSpeed)
	if err != nil {
		s.metrics.IncRequest("/process", http.StatusInternalServerError)
		s.emitRenderEvent(canonicalID, claims, start, statusFailed, "avif_encode_failed")
		s.logger.Error("AVIF encode failed", "error", err.Error())
		writeErrorJSON(w, http.StatusInternalServerError, "avif_encode_failed", "unable to encode watermarked media")
		return
	}

	durationMs := s.nowFn().Sub(start).Milliseconds()
	s.metrics.ObserveRenderDurationMs(durationMs)
	s.metrics.IncRequest("/process", http.StatusOK)

	// 7. Non-critical post-render telemetry dispatched asynchronously (never blocks image delivery).
	s.emitRenderEvent(canonicalID, claims, start, statusRendered, "")

	w.Header().Set("Content-Type", "image/avif")
	w.Header().Set("Content-Length", strconv.Itoa(len(outBytes)))
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(outBytes); err != nil {
		s.logger.Warn("client disconnected while streaming watermarked AVIF", "error", err.Error())
	}
}

func (s *Service) emitRenderEvent(canonicalID int64, claims *auth.CapabilityClaims, start time.Time, status int16, errCode string) {
	if s.coordinator == nil || canonicalID <= 0 || claims == nil {
		return
	}
	now := s.nowFn().UTC()
	dur := now.Sub(start).Milliseconds()
	if dur < 0 {
		dur = 0
	}
	s.coordinator.EmitRenderEventAsync(workerclient.RenderEventRequest{
		WatermarkID:  canonicalID,
		MediaID:      claims.MediaID,
		RecipientID:  claims.RecipientID,
		RenderedAtMs: now.UnixMilli(),
		DurationMs:   int32(dur),
		Status:       status,
		ErrorCode:    errCode,
	})
}

func setWatermarkSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Vary", "Authorization")
}

func writeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

func writeErrorJSON(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, fmt.Sprintf(`{"code":%q,"message":%q}`, code, msg))
}
