package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/QuentinRegnier/numan-backend/serverless/upload/internal/config"
	"github.com/QuentinRegnier/numan-backend/serverless/upload/internal/processor"
	"github.com/QuentinRegnier/numan-backend/serverless/upload/internal/storage"
)

const maxClockSkewSeconds = int64(60)

// Service encapsulates the standalone serverless/upload HTTP handlers and dependencies.
type Service struct {
	cfg          *config.Config
	uploader     storage.Uploader
	logger       *slog.Logger
	shuttingDown atomic.Bool
	nowFn        func() time.Time
}

type uploadResponse struct {
	SHA256       string `json:"sha256"`
	StoragePath  string `json:"storage_path"`
	SizeBytes    int64  `json:"size_bytes"`
	Format       string `json:"format"`
	Width        int    `json:"width"`
	Height       int    `json:"height"`
	UploadedToS3 bool   `json:"uploaded_to_s3"`
}

type errorResponse struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg, err := config.LoadFromEnv()
	if err != nil {
		logger.Error("upload_config_invalid", "error", err.Error())
		os.Exit(1)
	}

	uploader, err := storage.NewMinioUploader(cfg.MinioEndpoint, cfg.MinioAccessKey, cfg.MinioSecretKey, cfg.MinioUseSSL)
	if err != nil {
		logger.Error("minio_init_failed", "error", err.Error())
		os.Exit(1)
	}

	svc := &Service{
		cfg:      cfg,
		uploader: uploader,
		logger:   logger,
		nowFn:    time.Now,
	}

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           svc.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("upload_serverless_listening", "port", cfg.Port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case err := <-errCh:
		logger.Error("upload_server_failed", "error", err.Error())
		os.Exit(1)
	case sig := <-sigCh:
		logger.Info("upload_shutdown_signal", "signal", sig.String())
		svc.shuttingDown.Store(true)
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(cfg.ShutdownGraceSeconds)*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			logger.Error("upload_graceful_shutdown_failed", "error", err.Error())
			os.Exit(1)
		}
	}
}

func (s *Service) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /readyz", s.handleReadyz)
	mux.HandleFunc("POST /upload", s.handleUpload)
	return mux
}

func (s *Service) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "alive"})
}

func (s *Service) handleReadyz(w http.ResponseWriter, _ *http.Request) {
	if s.shuttingDown.Load() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "draining"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (s *Service) handleUpload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes)

	ownerID := strings.TrimSpace(r.Header.Get("X-Owner-ID"))
	mediaID := strings.TrimSpace(r.Header.Get("X-Media-ID"))
	tsRaw := strings.TrimSpace(r.Header.Get("X-Upload-Timestamp"))
	sigHex := strings.TrimSpace(r.Header.Get("X-Upload-Signature"))

	if !s.verifyHMAC(tsRaw, ownerID, mediaID, sigHex) {
		writeJSON(w, http.StatusUnauthorized, errorResponse{Code: "UNAUTHORIZED", Message: "Signature HMAC upload invalide ou expirée."})
		return
	}

	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Code: "INVALID_PAYLOAD", Message: "Flux multipart invalide ou trop volumineux."})
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}

	file, _, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Code: "MISSING_FILE", Message: "Fichier manquant."})
		return
	}
	defer func() { _ = file.Close() }()

	opts := processor.Options{
		MaxPixels:   parseFormInt(r.FormValue("max_pixels"), s.cfg.DefaultMaxPixels),
		MaxWidth:    parseFormInt(r.FormValue("max_width"), s.cfg.DefaultMaxWidth),
		AvifQuality: parseFormInt(r.FormValue("avif_quality"), s.cfg.DefaultAvifQuality),
		AvifSpeed:   parseFormInt(r.FormValue("avif_speed"), s.cfg.DefaultAvifSpeed),
	}

	processed, err := processor.ProcessAndEncodeAVIF(file, opts)
	if err != nil {
		switch {
		case errors.Is(err, processor.ErrPayloadTooLarge):
			writeJSON(w, http.StatusBadRequest, errorResponse{Code: "PAYLOAD_TOO_LARGE", Message: "La résolution de l'image dépasse la limite maximale autorisée."})
		case errors.Is(err, processor.ErrInvalidImage):
			writeJSON(w, http.StatusBadRequest, errorResponse{Code: "INVALID_PAYLOAD", Message: "Le fichier fourni n'est pas une image valide ou est corrompu."})
		default:
			s.logger.Error("upload_process_failed", "error", err.Error())
			writeJSON(w, http.StatusInternalServerError, errorResponse{Code: "INTERNAL_SERVER_ERROR", Message: "Erreur lors du traitement de l'image."})
		}
		return
	}
	defer processed.Release()

	uploaded, err := s.uploader.EnsureAndPutBlob(r.Context(), s.cfg.MinioBucketName, processed.StoragePath, processed.Bytes, "image/avif")
	if err != nil {
		s.logger.Error("upload_s3_failed", "error", err.Error(), "path", processed.StoragePath)
		writeJSON(w, http.StatusInternalServerError, errorResponse{Code: "INTERNAL_SERVER_ERROR", Message: "Erreur lors de l'envoi vers le stockage objet."})
		return
	}

	writeJSON(w, http.StatusOK, uploadResponse{
		SHA256:       processed.SHA256,
		StoragePath:  processed.StoragePath,
		SizeBytes:    int64(len(processed.Bytes)),
		Format:       processed.Format,
		Width:        processed.Width,
		Height:       processed.Height,
		UploadedToS3: uploaded,
	})
}

func (s *Service) verifyHMAC(tsRaw, ownerID, mediaID, sigHex string) bool {
	if tsRaw == "" || ownerID == "" || mediaID == "" || sigHex == "" {
		return false
	}
	ts, err := strconv.ParseInt(tsRaw, 10, 64)
	if err != nil {
		return false
	}
	nowSec := s.nowFn().Unix()
	diff := nowSec - ts
	if diff < 0 {
		diff = -diff
	}
	if diff > maxClockSkewSeconds {
		return false
	}

	provided, err := hex.DecodeString(sigHex)
	if err != nil {
		return false
	}

	mac := hmac.New(sha256.New, s.cfg.UploadHMACSecret)
	_, _ = fmt.Fprintf(mac, "%s.%s.%s", tsRaw, ownerID, mediaID)
	expected := mac.Sum(nil)
	return hmac.Equal(provided, expected)
}

func parseFormInt(raw string, fallback int) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return fallback
	}
	return v
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
