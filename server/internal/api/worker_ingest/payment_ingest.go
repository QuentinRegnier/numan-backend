package worker_ingest

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/metrics"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
)

const (
	// PathPaymentWebhookIngest is the canonical Direction-2 (serverless/payment -> server) ingest endpoint.
	PathPaymentWebhookIngest = "/internal/payment/v1/webhooks/ingest"

	// HeaderProtocolVersion identifies the inter-service HMAC protocol version ("v1").
	HeaderProtocolVersion = "X-Numan-Protocol-Version"

	maxPaymentIngestBodyBytes = 256 << 10 // 256 KiB strict internal body limit
	maxPaymentIngestClockSkew = int64(60) // ±60s clock skew window
	minPaymentHMACSecretBytes = 16
	minPaymentNonceHexLen     = 32
	maxPaymentNonceHexLen     = 128
	paymentIngestNonceTTL     = 180 * time.Second
)

// PaymentWebhookProcessor processes validated canonical payment webhook events into ACID PostgreSQL storage.
type PaymentWebhookProcessor interface {
	ProcessCanonicalWebhook(ctx context.Context, evt billing_models.CanonicalWebhookEvent) (billing_models.WebhookIngestAck, error)
}

// LoadPaymentIngestKeysFromEnv loads the dedicated Direction-2 HMAC key ring from PAYMENT_INGEST_HMAC_KEYS
// (`kid1:sec1,kid2:sec2`, each secret >= 16 bytes).
// It NEVER falls back to WATERMARK_WORKER_INGEST_KEYS, JWT_SECRET, or HMAC_SECRET.
func LoadPaymentIngestKeysFromEnv() map[string][]byte {
	keys := make(map[string][]byte)
	rawRing := strings.TrimSpace(os.Getenv("PAYMENT_INGEST_HMAC_KEYS"))
	if rawRing == "" {
		return keys
	}
	for _, entry := range strings.Split(rawRing, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		kid, sec, ok := strings.Cut(entry, ":")
		if !ok {
			numan_log.Warn(context.Background()).Msg("payment_ingest_hmac_key_entry_malformed_skipped")
			continue
		}
		kid = strings.TrimSpace(kid)
		sec = strings.TrimSpace(sec)
		if kid == "" || len(sec) < minPaymentHMACSecretBytes {
			numan_log.Warn(context.Background()).Str("kid", kid).Msg("payment_ingest_hmac_key_too_short_skipped")
			continue
		}
		if _, dup := keys[kid]; dup {
			numan_log.Warn(context.Background()).Str("kid", kid).Msg("payment_ingest_hmac_duplicate_kid_skipped")
			continue
		}
		cp := make([]byte, len(sec))
		copy(cp, sec)
		keys[kid] = cp
	}
	return keys
}

func clonePaymentIngestKeys(keys map[string][]byte) map[string][]byte {
	cloned := make(map[string][]byte, len(keys))
	for k, v := range keys {
		kid := strings.TrimSpace(k)
		if kid != "" && len(v) >= minPaymentHMACSecretBytes {
			cp := make([]byte, len(v))
			copy(cp, v)
			cloned[kid] = cp
		}
	}
	return cloned
}

// WithPaymentIngest registers the Direction-2 canonical payment webhook ingest endpoint on the internal :8081 server.
func (s *Server) WithPaymentIngest(proc PaymentWebhookProcessor, keys map[string][]byte) *Server {
	s.paymentProc = proc
	s.paymentKeys = clonePaymentIngestKeys(keys)
	s.paymentMounted = true
	return s
}

// NewPaymentIngestServer constructs a standalone internal worker-ingest Server mounting payment webhook ingest.
// Primarily useful for isolated testing and payment-only internal ingest deployments.
func NewPaymentIngestServer(proc PaymentWebhookProcessor, keys map[string][]byte) *Server {
	s := &Server{
		nowFn: time.Now,
	}
	return s.WithPaymentIngest(proc, keys)
}

// BuildPaymentCanonicalSignatureInput builds the exact Direction-2 canonical v1 signing string:
// v1\n<UPPER_METHOD>\n<CANONICAL_PATH>\n<KEY_ID>\n<TIMESTAMP>\n<NONCE>\n<BODY_SHA256>
func BuildPaymentCanonicalSignatureInput(method, canonicalPath, keyID, timestamp, nonce, bodySHA256 string) string {
	return fmt.Sprintf("%s\n%s\n%s\n%s\n%s\n%s\n%s",
		billing_models.ContractVersionV1,
		strings.ToUpper(method),
		canonicalPath,
		keyID,
		timestamp,
		nonce,
		bodySHA256,
	)
}

func isLowercaseHex(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isDigit := c >= '0' && c <= '9'
		isHexAlpha := c >= 'a' && c <= 'f'
		if !isDigit && !isHexAlpha {
			return false
		}
	}
	return true
}

func (s *Server) handlePaymentWebhookIngest(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	cw := &statusCapturingWriter{ResponseWriter: w, status: http.StatusOK}

	// 1. POST only.
	if r.Method != http.MethodPost {
		writeIngestError(ctx, cw, numan_error.NewAppError(
			http.StatusMethodNotAllowed,
			numan_error.CodeInvalidPayload,
			"Method not allowed.",
			nil,
		))
		return
	}

	// 2. Fail-closed when unconfigured.
	if s.paymentProc == nil || len(s.paymentKeys) == 0 {
		writeIngestError(ctx, cw, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			"Payment webhook ingest is not configured.",
			nil,
		))
		return
	}

	// 3. Strict Content-Type: application/json.
	mediaType, _, errCT := mime.ParseMediaType(strings.TrimSpace(r.Header.Get("Content-Type")))
	if errCT != nil || mediaType != "application/json" {
		writeIngestError(ctx, cw, numan_error.NewAppError(
			http.StatusUnsupportedMediaType,
			numan_error.CodeInvalidPayload,
			"Content-Type must be application/json.",
			nil,
		))
		return
	}

	// 4. Bounded raw body read (256 KiB max).
	r.Body = http.MaxBytesReader(cw, r.Body, maxPaymentIngestBodyBytes)
	bodyBytes, errRead := io.ReadAll(r.Body)
	if errRead != nil {
		var maxErr *http.MaxBytesError
		if numan_error.As(errRead, &maxErr) {
			writeIngestError(ctx, cw, numan_error.NewAppError(
				http.StatusRequestEntityTooLarge,
				numan_error.CodePayloadTooLarge,
				"Payment webhook payload exceeds maximum allowed size.",
				errRead,
			))
			return
		}
		writeIngestError(ctx, cw, numan_error.NewBadRequest(
			numan_error.CodeReadBodyError,
			"Unable to read payment webhook body.",
			errRead,
		))
		return
	}

	// 5. Extract mandatory Direction-2 HMAC v1 headers.
	protoVer := strings.TrimSpace(r.Header.Get(HeaderProtocolVersion))
	kid := strings.TrimSpace(r.Header.Get(HeaderKeyID))
	tsRaw := strings.TrimSpace(r.Header.Get(HeaderTimestamp))
	nonce := strings.TrimSpace(r.Header.Get(HeaderNonce))
	bodyHashHdr := strings.TrimSpace(r.Header.Get(HeaderBodySHA256))
	sigHdr := strings.TrimSpace(r.Header.Get(HeaderSignature))

	if protoVer == "" || kid == "" || tsRaw == "" || nonce == "" || bodyHashHdr == "" || sigHdr == "" {
		writeIngestError(ctx, cw, numan_error.NewUnauthorized(
			numan_error.CodeBillingWebhookAuthFailed,
			"Missing required payment ingest authentication headers.",
			nil,
		))
		return
	}

	// 6. Strict protocol version check.
	if protoVer != billing_models.ContractVersionV1 {
		writeIngestError(ctx, cw, numan_error.NewUnauthorized(
			numan_error.CodeBillingWebhookAuthFailed,
			"Unsupported payment ingest protocol version.",
			nil,
		))
		return
	}

	// 7. Strict nonce format (32..128 even-length lowercase hex chars matching serverless/payment).
	if len(nonce) < minPaymentNonceHexLen || len(nonce) > maxPaymentNonceHexLen || len(nonce)%2 != 0 || !isLowercaseHex(nonce) {
		writeIngestError(ctx, cw, numan_error.NewUnauthorized(
			numan_error.CodeBillingWebhookAuthFailed,
			"Invalid payment ingest nonce format.",
			nil,
		))
		return
	}

	// 8. Timestamp freshness window (±60s).
	tsSec, errTS := strconv.ParseInt(tsRaw, 10, 64)
	if errTS != nil || tsSec <= 0 {
		writeIngestError(ctx, cw, numan_error.NewUnauthorized(
			numan_error.CodeBillingWebhookAuthFailed,
			"Invalid payment ingest timestamp.",
			errTS,
		))
		return
	}
	nowFn := s.nowFn
	if nowFn == nil {
		nowFn = time.Now
	}
	diff := nowFn().UTC().Unix() - tsSec
	if diff < -maxPaymentIngestClockSkew || diff > maxPaymentIngestClockSkew {
		writeIngestError(ctx, cw, numan_error.NewUnauthorized(
			numan_error.CodeBillingWebhookAuthFailed,
			"Payment ingest request timestamp outside allowed window.",
			nil,
		))
		return
	}

	// 9. Verify SHA-256 digest of raw body in constant time.
	actualSum := sha256.Sum256(bodyBytes)
	actualHashHex := hex.EncodeToString(actualSum[:])
	if len(bodyHashHdr) != len(actualHashHex) || subtle.ConstantTimeCompare([]byte(actualHashHex), []byte(bodyHashHdr)) != 1 {
		writeIngestError(ctx, cw, numan_error.NewUnauthorized(
			numan_error.CodeBillingWebhookAuthFailed,
			"Invalid payment ingest body digest.",
			nil,
		))
		return
	}

	// 10. Key ring lookup and constant-time HMAC-SHA256 verification.
	secret, ok := s.paymentKeys[kid]
	if !ok || len(secret) < minPaymentHMACSecretBytes {
		numan_log.Warn(ctx).Route(r.URL.Path).Str("key_id", kid).Msg("payment_ingest_unknown_key_id")
		writeIngestError(ctx, cw, numan_error.NewUnauthorized(
			numan_error.CodeBillingWebhookAuthFailed,
			"Unknown payment ingest key identifier.",
			nil,
		))
		return
	}

	canonical := BuildPaymentCanonicalSignatureInput(r.Method, r.URL.Path, kid, tsRaw, nonce, bodyHashHdr)
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(canonical))
	expectedSigHex := hex.EncodeToString(mac.Sum(nil))
	if len(sigHdr) != len(expectedSigHex) || !hmac.Equal([]byte(expectedSigHex), []byte(sigHdr)) {
		numan_log.Warn(ctx).Route(r.URL.Path).Str("key_id", kid).Msg("payment_ingest_invalid_signature")
		writeIngestError(ctx, cw, numan_error.NewUnauthorized(
			numan_error.CodeBillingWebhookAuthFailed,
			"Invalid payment ingest signature.",
			nil,
		))
		return
	}

	// 11. Anti-replay via Tier 1 Redis SET NX EX (fail-closed 503 if Redis down, 409 if replayed).
	claimed, errNonce := repoRedis.VerifyAndClaimBillingNonce(ctx, kid, nonce, paymentIngestNonceTTL)
	if errNonce != nil {
		numan_log.Error(ctx).Err(errNonce).Dep(numan_log.DepRedis).Route(r.URL.Path).Str("key_id", kid).Msg("payment_ingest_nonce_check_failed")
		if appErr, isApp := numan_error.AsAppError(errNonce); isApp && appErr.HTTPStatus == http.StatusServiceUnavailable {
			writeIngestError(ctx, cw, appErr)
			return
		}
		writeIngestError(ctx, cw, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeCacheError,
			"Replay protection temporarily unavailable.",
			errNonce,
		))
		return
	}
	if !claimed {
		numan_log.Warn(ctx).Route(r.URL.Path).Str("key_id", kid).Msg("payment_ingest_nonce_replay_detected")
		writeIngestError(ctx, cw, numan_error.NewConflict(
			numan_error.CodeReplayDetected,
			"Payment ingest nonce replay detected.",
			nil,
		))
		return
	}

	// 12. Strict JSON decode & CanonicalWebhookEvent validation.
	var evt billing_models.CanonicalWebhookEvent
	if errDec := decodeStrictJSON(bodyBytes, &evt); errDec != nil {
		writeIngestError(ctx, cw, errDec)
		return
	}
	if errVal := evt.Validate(); errVal != nil {
		writeIngestError(ctx, cw, errVal)
		return
	}

	// 13. Process canonical webhook event (durable ACID commit before returning 200).
	ack, errProc := s.paymentProc.ProcessCanonicalWebhook(ctx, evt)
	if errProc != nil {
		metrics.RecordBillingWebhook(evt.Provider, evt.EventType, "error")
		numan_log.Error(ctx).
			Err(errProc).
			Route(r.URL.Path).
			Str("provider", evt.Provider).
			Str("event_type", evt.EventType).
			Str("event_id", evt.EventID).
			Msg("payment_ingest_processing_failed")

		if appErr, isApp := numan_error.AsAppError(errProc); isApp {
			if appErr.HTTPStatus >= 400 && appErr.HTTPStatus < 500 {
				writeIngestError(ctx, cw, appErr)
				return
			}
			// Convert any 5xx into 503 so serverless/payment returns 503 and PSP retries.
			writeIngestError(ctx, cw, numan_error.NewAppError(
				http.StatusServiceUnavailable,
				appErr.Code,
				"Transient error processing payment webhook.",
				appErr.Err,
			))
			return
		}
		// Never leak raw DB/internal errors; return 503 for retry.
		writeIngestError(ctx, cw, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			"Transient error processing payment webhook.",
			errProc,
		))
		return
	}

	metrics.RecordBillingWebhook(evt.Provider, evt.EventType, ack.Status)
	writeIngestJSON(ctx, cw, http.StatusOK, ack)
}
