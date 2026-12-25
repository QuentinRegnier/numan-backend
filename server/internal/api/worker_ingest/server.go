package worker_ingest

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	json "github.com/goccy/go-json"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/watermark_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/metrics"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/health_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/watermark_ingest_service"
)

const (
	DefaultIngestPort  = "8081"
	PathIDLeases       = "/internal/watermark/v1/id-leases"
	PathResolve        = "/internal/watermark/v1/resolve"
	PathRenderEvents   = "/internal/watermark/v1/render-events"
	HeaderKeyID        = "X-Numan-Key-Id"
	HeaderTimestamp    = "X-Numan-Timestamp"
	HeaderNonce        = "X-Numan-Nonce"
	HeaderBodySHA256   = "X-Numan-Body-SHA256"
	HeaderDatacenter   = "X-Numan-Datacenter"
	HeaderSignature    = "X-Numan-Signature"
	maxIngestBodyBytes = 64 << 10 // 64 KiB strict JSON limit
	maxIngestClockSkew = int64(60)
)

// Server exposes the dedicated internal worker ingestion surface (:8081).
// It runs ONLY on workloads with role.RunsWriteBehind() == true (worker_node / monolith),
// exposes ZERO public client REST routes, and is NEVER routed via Traefik Ingress.
type Server struct {
	svc            *watermark_ingest_service.Service
	keys           map[string][]byte // kid -> dedicated worker-ingest secret
	paymentProc    PaymentWebhookProcessor
	paymentKeys    map[string][]byte // kid -> dedicated Direction-2 payment-ingest secret
	paymentMounted bool
	visionProc     VisionResultProcessor
	visionKeys     map[string][]byte // kid -> dedicated vision-worker-ingest secret
	visionMounted  bool
	nowFn          func() time.Time
}

// ResolveIngestPort returns WORKER_INGEST_PORT or default 8081.
func ResolveIngestPort() string {
	p := strings.TrimSpace(os.Getenv("WORKER_INGEST_PORT"))
	if p == "" {
		return DefaultIngestPort
	}
	return p
}

// LoadIngestKeysFromEnv loads dedicated watermark-to-worker ingestion secrets (supports key ring for rotation).
// Never reuses JWT_SECRET, HMAC_SECRET, or capability signing keys.
func LoadIngestKeysFromEnv() map[string][]byte {
	keys := make(map[string][]byte)
	rawRing := strings.TrimSpace(os.Getenv("WATERMARK_WORKER_INGEST_KEYS"))
	for _, entry := range strings.Split(rawRing, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		idx := strings.IndexByte(entry, ':')
		if idx <= 0 || idx >= len(entry)-1 {
			continue
		}
		kid := strings.TrimSpace(entry[:idx])
		sec := strings.TrimSpace(entry[idx+1:])
		if kid != "" && len(sec) >= 16 {
			keys[kid] = []byte(sec)
		}
	}
	if singleSec := strings.TrimSpace(os.Getenv("WATERMARK_WORKER_INGEST_SECRET")); len(singleSec) >= 16 {
		kid := strings.TrimSpace(os.Getenv("WATERMARK_WORKER_INGEST_KEY_ID"))
		if kid == "" {
			kid = "default"
		}
		if _, exists := keys[kid]; !exists {
			keys[kid] = []byte(singleSec)
		}
	}
	return keys
}

// NewServer constructs an internal worker-ingest HTTP server handler.
func NewServer(svc *watermark_ingest_service.Service, keys map[string][]byte) *Server {
	cloned := make(map[string][]byte, len(keys))
	for k, v := range keys {
		if k != "" && len(v) >= 16 {
			cp := make([]byte, len(v))
			copy(cp, v)
			cloned[k] = cp
		}
	}
	return &Server{
		svc:   svc,
		keys:  cloned,
		nowFn: time.Now,
	}
}

// NewHTTPServer builds a hardened *http.Server bound to the dedicated internal ingest port (:8081).
func NewHTTPServer(port string, handler http.Handler) *http.Server {
	if strings.TrimSpace(port) == "" {
		port = DefaultIngestPort
	}
	return &http.Server{
		Addr:              ":" + port,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
}

// Handler returns the minimal ServeMux for internal worker ingestion.
func (s *Server) Handler() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/readyz", s.handleReadyz)
	mux.HandleFunc(PathIDLeases, s.authenticatedPOST(s.handleAllocateLease))
	mux.HandleFunc(PathResolve, s.authenticatedPOST(s.handleResolveDelivery))
	mux.HandleFunc(PathRenderEvents, s.authenticatedPOST(s.handleRenderEvent))
	if s.paymentMounted {
		mux.HandleFunc(PathPaymentWebhookIngest, s.handlePaymentWebhookIngest)
	}
	if s.visionMounted {
		mux.HandleFunc(PathVisionIngestResult, s.handleVisionIngestResult)
	}
	return mux
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeIngestJSON(r.Context(), w, http.StatusOK, map[string]string{"status": "alive"})
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if health_service.IsShuttingDown() {
		writeIngestJSON(r.Context(), w, http.StatusServiceUnavailable, map[string]string{"status": "shutting_down"})
		return
	}
	watermarkReady := s.svc != nil && len(s.keys) > 0
	paymentReady := s.paymentProc != nil && len(s.paymentKeys) > 0
	visionReady := s.visionProc != nil && len(s.visionKeys) > 0
	if (!watermarkReady && !paymentReady && !visionReady) || (s.paymentMounted && !paymentReady) {
		writeIngestJSON(r.Context(), w, http.StatusServiceUnavailable, map[string]string{"status": "not_ready"})
		return
	}
	writeIngestJSON(r.Context(), w, http.StatusOK, map[string]string{"status": "ready"})
}

// BuildCanonicalSignatureInput builds the exact canonical string verified against X-Numan-Signature.
func BuildCanonicalSignatureInput(method, path, timestamp, nonce, datacenter, bodySHA256 string) string {
	return fmt.Sprintf("v1\n%s\n%s\n%s\n%s\n%s\n%s",
		strings.ToUpper(method),
		path,
		timestamp,
		nonce,
		strings.ToLower(strings.TrimSpace(datacenter)),
		strings.ToLower(strings.TrimSpace(bodySHA256)),
	)
}

type statusCapturingWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusCapturingWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (s *Server) authenticatedPOST(next func(ctx context.Context, w http.ResponseWriter, body []byte)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		cw := &statusCapturingWriter{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			metrics.Default().RecordWatermarkIngestRequest(r.URL.Path, cw.status)
		}()

		if r.Method != http.MethodPost {
			metrics.Default().RecordWatermarkIngestAuthReject("method_not_allowed")
			writeIngestError(ctx, cw, numan_error.NewAppError(http.StatusMethodNotAllowed, numan_error.CodeInvalidPayload, "Méthode HTTP non autorisée.", nil))
			return
		}
		if s.svc == nil || len(s.keys) == 0 {
			metrics.Default().RecordWatermarkIngestAuthReject("not_configured")
			writeIngestError(ctx, cw, numan_error.NewAppError(http.StatusServiceUnavailable, numan_error.CodeServiceUnavailable, "Service worker-ingest non configuré.", nil))
			return
		}

		// 1. Read bounded JSON body (64 KiB max).
		r.Body = http.MaxBytesReader(cw, r.Body, maxIngestBodyBytes)
		bodyBytes, err := io.ReadAll(r.Body)
		if err != nil {
			var maxErr *http.MaxBytesError
			if numan_error.As(err, &maxErr) {
				metrics.Default().RecordWatermarkIngestAuthReject("payload_too_large")
				writeIngestError(ctx, cw, numan_error.NewAppError(http.StatusRequestEntityTooLarge, numan_error.CodePayloadTooLarge, "Payload worker-ingest trop volumineux.", err))
				return
			}
			writeIngestError(ctx, cw, numan_error.NewBadRequest(numan_error.CodeReadBodyError, "Impossible de lire le corps de la requête.", err))
			return
		}

		// 2. Extract mandatory authentication headers.
		kid := strings.TrimSpace(r.Header.Get(HeaderKeyID))
		tsRaw := strings.TrimSpace(r.Header.Get(HeaderTimestamp))
		nonce := strings.TrimSpace(r.Header.Get(HeaderNonce))
		bodyHashHdr := strings.ToLower(strings.TrimSpace(r.Header.Get(HeaderBodySHA256)))
		dcHdr := strings.ToLower(strings.TrimSpace(r.Header.Get(HeaderDatacenter)))
		sigHdr := strings.ToLower(strings.TrimSpace(r.Header.Get(HeaderSignature)))

		if kid == "" || tsRaw == "" || nonce == "" || bodyHashHdr == "" || dcHdr == "" || sigHdr == "" {
			metrics.Default().RecordWatermarkIngestAuthReject("missing_headers")
			writeIngestError(ctx, cw, numan_error.NewUnauthorized(numan_error.CodeMissingHeaders, "En-têtes d'authentification worker-ingest manquants.", nil))
			return
		}
		if len(nonce) < 16 || len(nonce) > 128 {
			metrics.Default().RecordWatermarkIngestAuthReject("invalid_nonce")
			writeIngestError(ctx, cw, numan_error.NewUnauthorized(numan_error.CodeInvalidPayload, "Nonce worker-ingest invalide.", nil))
			return
		}

		// 3. Enforce strict datacenter locality on header BEFORE touching DB.
		if dcHdr != s.svc.LocalDatacenter() {
			metrics.Default().RecordWatermarkIngestAuthReject("datacenter_mismatch")
			numan_log.Warn(ctx).
				Str("expected_dc", s.svc.LocalDatacenter()).
				Str("received_dc", dcHdr).
				Route(r.URL.Path).
				Msg("worker_ingest_datacenter_mismatch")
			writeIngestError(ctx, cw, numan_error.NewForbidden(numan_error.CodeDatacenterMismatch, "Datacenter mismatch.", nil))
			return
		}

		// 4. Timestamp freshness window (±60s).
		tsSec, errTS := strconv.ParseInt(tsRaw, 10, 64)
		if errTS != nil || tsSec <= 0 {
			metrics.Default().RecordWatermarkIngestAuthReject("invalid_timestamp")
			writeIngestError(ctx, cw, numan_error.NewUnauthorized(numan_error.CodeInvalidTimestamp, "Horodatage invalide.", errTS))
			return
		}
		nowSec := s.nowFn().UTC().Unix()
		diff := nowSec - tsSec
		if diff < -maxIngestClockSkew || diff > maxIngestClockSkew {
			metrics.Default().RecordWatermarkIngestAuthReject("timestamp_skew")
			writeIngestError(ctx, cw, numan_error.NewUnauthorized(numan_error.CodeRequestExpired, "Requête worker-ingest expirée ou hors fenêtre temporelle.", nil))
			return
		}

		// 5. Verify SHA-256 digest of raw body in constant time.
		actualSum := sha256.Sum256(bodyBytes)
		actualHashHex := hex.EncodeToString(actualSum[:])
		if subtle.ConstantTimeCompare([]byte(actualHashHex), []byte(bodyHashHdr)) != 1 {
			metrics.Default().RecordWatermarkIngestAuthReject("body_digest_mismatch")
			writeIngestError(ctx, cw, numan_error.NewUnauthorized(numan_error.CodeInvalidHMAC, "Empreinte SHA-256 du corps invalide.", nil))
			return
		}

		// 6. Verify HMAC-SHA256 signature with dedicated worker-ingest secret in constant time.
		secret, ok := s.keys[kid]
		if !ok {
			metrics.Default().RecordWatermarkIngestAuthReject("unknown_key_id")
			writeIngestError(ctx, cw, numan_error.NewUnauthorized(numan_error.CodeInvalidHMAC, "Identifiant de clé worker-ingest inconnu.", nil))
			return
		}
		canonical := BuildCanonicalSignatureInput(r.Method, r.URL.Path, tsRaw, nonce, dcHdr, bodyHashHdr)
		mac := hmac.New(sha256.New, secret)
		_, _ = mac.Write([]byte(canonical))
		expectedSigHex := hex.EncodeToString(mac.Sum(nil))
		if !hmac.Equal([]byte(expectedSigHex), []byte(sigHdr)) {
			metrics.Default().RecordWatermarkIngestAuthReject("invalid_signature")
			numan_log.Warn(ctx).Route(r.URL.Path).Str("key_id", kid).Msg("worker_ingest_invalid_hmac")
			writeIngestError(ctx, cw, numan_error.NewUnauthorized(numan_error.CodeInvalidHMAC, "Signature worker-ingest invalide.", nil))
			return
		}

		// 7. Replay protection (Redis SET NX EX on nonce).
		if errNonce := s.svc.VerifyAndClaimNonce(ctx, dcHdr, nonce); errNonce != nil {
			metrics.Default().RecordWatermarkIngestAuthReject("replay_or_nonce_error")
			writeIngestError(ctx, cw, errNonce)
			return
		}

		next(ctx, cw, bodyBytes)
	}
}

func (s *Server) handleAllocateLease(ctx context.Context, w http.ResponseWriter, body []byte) {
	var in watermark_models.AllocateLeaseInput
	if err := decodeStrictJSON(body, &in); err != nil {
		writeIngestError(ctx, w, err)
		return
	}
	out, err := s.svc.AllocateLease(ctx, in)
	if err != nil {
		writeIngestError(ctx, w, err)
		return
	}
	writeIngestJSON(ctx, w, http.StatusOK, out)
}

func (s *Server) handleResolveDelivery(ctx context.Context, w http.ResponseWriter, body []byte) {
	var in watermark_models.ResolveDeliveryInput
	if err := decodeStrictJSON(body, &in); err != nil {
		writeIngestError(ctx, w, err)
		return
	}
	out, err := s.svc.ResolveDelivery(ctx, in)
	if err != nil {
		writeIngestError(ctx, w, err)
		return
	}
	writeIngestJSON(ctx, w, http.StatusOK, out)
}

func (s *Server) handleRenderEvent(ctx context.Context, w http.ResponseWriter, body []byte) {
	var in watermark_models.RenderEventInput
	if err := decodeStrictJSON(body, &in); err != nil {
		writeIngestError(ctx, w, err)
		return
	}
	out, err := s.svc.IngestRenderEvent(ctx, in)
	if err != nil {
		writeIngestError(ctx, w, err)
		return
	}
	writeIngestJSON(ctx, w, http.StatusAccepted, out)
}

func decodeStrictJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Payload JSON worker-ingest invalide.", err)
	}
	if err := dec.Decode(&struct{}{}); !numan_error.Is(err, io.EOF) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Payload JSON worker-ingest contient des données supplémentaires.", err)
	}
	return nil
}

func writeIngestJSON(ctx context.Context, w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		numan_log.Warn(ctx).Err(err).Int(numan_log.LogKeyHTTPStatus, status).Msg("worker_ingest_json_encode_failed")
	}
}

func writeIngestError(ctx context.Context, w http.ResponseWriter, err error) {
	if appErr, ok := numan_error.AsAppError(err); ok {
		writeIngestJSON(ctx, w, appErr.HTTPStatus, map[string]string{
			"code":    appErr.Code,
			"message": appErr.Message,
		})
		return
	}
	writeIngestJSON(ctx, w, http.StatusInternalServerError, map[string]string{
		"code":    numan_error.CodeInternalError,
		"message": "Erreur interne worker-ingest.",
	})
}
