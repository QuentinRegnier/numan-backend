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

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/vision_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
)

const (
	// PathVisionIngestResult est l'endpoint interne :8081 recevant les empreintes PDQ/ORB du worker C++ isolé.
	PathVisionIngestResult = "/internal/vision/v1/ingest-result"

	visionProtocolVersionV1  = "v1"
	maxVisionIngestBodyBytes = 64 << 10 // 64 KiB strict JSON limit
	maxVisionIngestClockSkew = int64(60)
	minVisionHMACSecretBytes = 16
	minVisionNonceHexLen     = 32
	maxVisionNonceHexLen     = 128
	visionIngestNonceTTL     = 180 * time.Second
)

// VisionResultProcessor traite les résultats validés remontés par serverless/vision/.
type VisionResultProcessor interface {
	ProcessVisionIngestResult(ctx context.Context, in vision_models.VisionIngestResultInput) (vision_models.VisionIngestResultAck, error)
}

// LoadVisionIngestKeysFromEnv charge le keyring HMAC dédié VISION_WORKER_INGEST_KEYS (`kid1:sec1,kid2:sec2`).
// Ne retombe JAMAIS sur WATERMARK_WORKER_INGEST_KEYS, PAYMENT_INGEST_HMAC_KEYS, JWT_SECRET ou HMAC_SECRET.
func LoadVisionIngestKeysFromEnv() map[string][]byte {
	keys := make(map[string][]byte)
	rawRing := strings.TrimSpace(os.Getenv("VISION_WORKER_INGEST_KEYS"))
	if rawRing == "" {
		return keys
	}
	for entry := range strings.SplitSeq(rawRing, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		kid, sec, ok := strings.Cut(entry, ":")
		if !ok {
			numan_log.Warn(context.Background()).Msg("vision_ingest_hmac_key_entry_malformed_skipped")
			continue
		}
		kid = strings.TrimSpace(kid)
		sec = strings.TrimSpace(sec)
		if kid == "" || len(sec) < minVisionHMACSecretBytes {
			numan_log.Warn(context.Background()).Str("kid", kid).Msg("vision_ingest_hmac_key_too_short_skipped")
			continue
		}
		if _, dup := keys[kid]; dup {
			numan_log.Warn(context.Background()).Str("kid", kid).Msg("vision_ingest_hmac_duplicate_kid_skipped")
			continue
		}
		cp := make([]byte, len(sec))
		copy(cp, sec)
		keys[kid] = cp
	}
	return keys
}

func cloneVisionIngestKeys(keys map[string][]byte) map[string][]byte {
	cloned := make(map[string][]byte, len(keys))
	for k, v := range keys {
		kid := strings.TrimSpace(k)
		if kid != "" && len(v) >= minVisionHMACSecretBytes {
			cp := make([]byte, len(v))
			copy(cp, v)
			cloned[kid] = cp
		}
	}
	return cloned
}

// WithVisionIngest enregistre les routes d'ingestion du worker vision C++ sur le serveur interne :8081.
func (s *Server) WithVisionIngest(proc VisionResultProcessor, keys map[string][]byte) *Server {
	s.visionProc = proc
	s.visionKeys = cloneVisionIngestKeys(keys)
	s.visionMounted = true
	return s
}

// NewVisionIngestServer construit un serveur worker-ingest autonome montant uniquement l'ingestion vision (tests).
func NewVisionIngestServer(proc VisionResultProcessor, keys map[string][]byte) *Server {
	s := &Server{nowFn: time.Now}
	return s.WithVisionIngest(proc, keys)
}

// BuildVisionCanonicalSignatureInput construit la chaîne canonique HMAC-SHA256 v1 :
// v1\n<UPPER_METHOD>\n<CANONICAL_PATH>\n<KEY_ID>\n<TIMESTAMP>\n<NONCE>\n<BODY_SHA256>
func BuildVisionCanonicalSignatureInput(method, canonicalPath, keyID, timestamp, nonce, bodySHA256 string) string {
	return fmt.Sprintf("%s\n%s\n%s\n%s\n%s\n%s\n%s",
		visionProtocolVersionV1,
		strings.ToUpper(method),
		canonicalPath,
		keyID,
		timestamp,
		nonce,
		bodySHA256,
	)
}

func (s *Server) handleVisionIngestResult(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	cw := &statusCapturingWriter{ResponseWriter: w, status: http.StatusOK}

	if r.Method != http.MethodPost {
		writeIngestError(ctx, cw, numan_error.NewAppError(
			http.StatusMethodNotAllowed,
			numan_error.CodeInvalidPayload,
			"Method not allowed.",
			nil,
		))
		return
	}

	if s.visionProc == nil || len(s.visionKeys) == 0 {
		writeIngestError(ctx, cw, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			"Vision ingest is not configured.",
			nil,
		))
		return
	}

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

	r.Body = http.MaxBytesReader(cw, r.Body, maxVisionIngestBodyBytes)
	bodyBytes, errRead := io.ReadAll(r.Body)
	if errRead != nil {
		var maxErr *http.MaxBytesError
		if numan_error.As(errRead, &maxErr) {
			writeIngestError(ctx, cw, numan_error.NewAppError(
				http.StatusRequestEntityTooLarge,
				numan_error.CodePayloadTooLarge,
				"Vision ingest payload exceeds maximum allowed size.",
				errRead,
			))
			return
		}
		writeIngestError(ctx, cw, numan_error.NewBadRequest(
			numan_error.CodeReadBodyError,
			"Unable to read vision ingest body.",
			errRead,
		))
		return
	}

	protoVer := strings.TrimSpace(r.Header.Get(HeaderProtocolVersion))
	kid := strings.TrimSpace(r.Header.Get(HeaderKeyID))
	tsRaw := strings.TrimSpace(r.Header.Get(HeaderTimestamp))
	nonce := strings.TrimSpace(r.Header.Get(HeaderNonce))
	bodyHashHdr := strings.TrimSpace(r.Header.Get(HeaderBodySHA256))
	sigHdr := strings.TrimSpace(r.Header.Get(HeaderSignature))

	if protoVer == "" || kid == "" || tsRaw == "" || nonce == "" || bodyHashHdr == "" || sigHdr == "" {
		writeIngestError(ctx, cw, numan_error.NewUnauthorized(
			numan_error.CodeInvalidHMAC,
			"Missing required vision ingest authentication headers.",
			nil,
		))
		return
	}
	if protoVer != visionProtocolVersionV1 {
		writeIngestError(ctx, cw, numan_error.NewUnauthorized(
			numan_error.CodeInvalidHMAC,
			"Unsupported vision ingest protocol version.",
			nil,
		))
		return
	}
	if len(nonce) < minVisionNonceHexLen || len(nonce) > maxVisionNonceHexLen || len(nonce)%2 != 0 || !isLowercaseHex(nonce) {
		writeIngestError(ctx, cw, numan_error.NewUnauthorized(
			numan_error.CodeInvalidHMAC,
			"Invalid vision ingest nonce format.",
			nil,
		))
		return
	}

	tsSec, errTS := strconv.ParseInt(tsRaw, 10, 64)
	if errTS != nil || tsSec <= 0 {
		writeIngestError(ctx, cw, numan_error.NewUnauthorized(
			numan_error.CodeInvalidHMAC,
			"Invalid vision ingest timestamp.",
			errTS,
		))
		return
	}
	nowFn := s.nowFn
	if nowFn == nil {
		nowFn = time.Now
	}
	diff := nowFn().UTC().Unix() - tsSec
	if diff < -maxVisionIngestClockSkew || diff > maxVisionIngestClockSkew {
		writeIngestError(ctx, cw, numan_error.NewUnauthorized(
			numan_error.CodeInvalidHMAC,
			"Vision ingest request timestamp outside allowed window.",
			nil,
		))
		return
	}

	actualSum := sha256.Sum256(bodyBytes)
	actualHashHex := hex.EncodeToString(actualSum[:])
	if len(bodyHashHdr) != len(actualHashHex) || subtle.ConstantTimeCompare([]byte(actualHashHex), []byte(bodyHashHdr)) != 1 {
		writeIngestError(ctx, cw, numan_error.NewUnauthorized(
			numan_error.CodeInvalidHMAC,
			"Invalid vision ingest body digest.",
			nil,
		))
		return
	}

	secret, ok := s.visionKeys[kid]
	if !ok || len(secret) < minVisionHMACSecretBytes {
		numan_log.Warn(ctx).Route(r.URL.Path).Str("key_id", kid).Msg("vision_ingest_unknown_key_id")
		writeIngestError(ctx, cw, numan_error.NewUnauthorized(
			numan_error.CodeInvalidHMAC,
			"Unknown vision ingest key identifier.",
			nil,
		))
		return
	}

	canonical := BuildVisionCanonicalSignatureInput(r.Method, r.URL.Path, kid, tsRaw, nonce, bodyHashHdr)
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(canonical))
	expectedSigHex := hex.EncodeToString(mac.Sum(nil))
	if len(sigHdr) != len(expectedSigHex) || !hmac.Equal([]byte(expectedSigHex), []byte(sigHdr)) {
		numan_log.Warn(ctx).Route(r.URL.Path).Str("key_id", kid).Msg("vision_ingest_invalid_signature")
		writeIngestError(ctx, cw, numan_error.NewUnauthorized(
			numan_error.CodeInvalidHMAC,
			"Invalid vision ingest signature.",
			nil,
		))
		return
	}

	claimed, errNonce := repoRedis.VerifyAndClaimVisionNonce(ctx, kid, nonce, visionIngestNonceTTL)
	if errNonce != nil {
		numan_log.Error(ctx).Err(errNonce).Dep(numan_log.DepRedis).Route(r.URL.Path).Str("key_id", kid).Msg("vision_ingest_nonce_check_failed")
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
		numan_log.Warn(ctx).Route(r.URL.Path).Str("key_id", kid).Msg("vision_ingest_nonce_replay_detected")
		writeIngestError(ctx, cw, numan_error.NewConflict(
			numan_error.CodeReplayDetected,
			"Vision ingest nonce replay detected.",
			nil,
		))
		return
	}

	var input vision_models.VisionIngestResultInput
	if errDec := decodeStrictJSON(bodyBytes, &input); errDec != nil {
		writeIngestError(ctx, cw, errDec)
		return
	}
	if errVal := input.Validate(); errVal != nil {
		writeIngestError(ctx, cw, errVal)
		return
	}

	ack, errProc := s.visionProc.ProcessVisionIngestResult(ctx, input)
	if errProc != nil {
		numan_log.Error(ctx).Err(errProc).Route(r.URL.Path).Int64("blob_id", input.BlobID).Msg("vision_ingest_processing_failed")
		if appErr, isApp := numan_error.AsAppError(errProc); isApp {
			if appErr.HTTPStatus >= 400 && appErr.HTTPStatus < 500 {
				writeIngestError(ctx, cw, appErr)
				return
			}
			writeIngestError(ctx, cw, numan_error.NewAppError(
				http.StatusServiceUnavailable,
				appErr.Code,
				"Transient error processing vision ingest result.",
				appErr.Err,
			))
			return
		}
		writeIngestError(ctx, cw, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			"Transient error processing vision ingest result.",
			errProc,
		))
		return
	}

	writeIngestJSON(ctx, cw, http.StatusOK, ack)
}
