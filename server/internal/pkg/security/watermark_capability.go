package security

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	json "github.com/goccy/go-json"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
)

const (
	WatermarkCapabilityVersionV1  = 1
	WatermarkCapabilityAudience   = "numan-watermark"
	WatermarkCapabilityMethod     = http.MethodGet
	DefaultWatermarkCapTTLSeconds = int64(300)
	MaxWatermarkCapTTLSeconds     = int64(3600)
)

// WatermarkCapabilityClaims is the exact JSON payload encoded in `?cap=<base64url(payload)>.<base64url(sig)>`.
// Must remain wire-compatible with serverless/watermark/internal/auth/capability.go.
type WatermarkCapabilityClaims struct {
	Version     int    `json:"v"`
	Audience    string `json:"aud"`
	Method      string `json:"m"`
	MediaID     int64  `json:"mid"`
	ObjectKey   string `json:"ok"`
	ObjectETag  string `json:"oe"`
	WatermarkID int64  `json:"wid,omitempty"`
	AuthorID    int64  `json:"aid"`
	RecipientID int64  `json:"rid"`
	ContextType int16  `json:"ct"`
	ContextID   int64  `json:"cid"`
	IssuedAt    int64  `json:"iat"`
	ExpiresAt   int64  `json:"exp"`
	KeyID       string `json:"kid"`
	JTI         string `json:"jti"`
}

// WatermarkCapabilityInput contains the business attributes bound into an opaque capability URL.
type WatermarkCapabilityInput struct {
	MediaID            int64
	ObjectKey          string
	ObjectVersionOrTag string
	WatermarkID        int64
	AuthorID           int64
	RecipientID        int64
	ContextType        int16
	ContextID          int64
}

// WatermarkSignerConfig configures capability issuance independently of client JWT/HMAC secrets.
type WatermarkSignerConfig struct {
	Algorithm  string // "ed25519" (default, recommended) or "hmac-sha256"
	Audience   string // default "numan-watermark"
	ActiveKID  string // active signing key identifier
	Ed25519Key ed25519.PrivateKey
	HMACSecret []byte
	TTLSeconds int64
}

var (
	testEphemeralOnce sync.Once
	testEphemeralPriv ed25519.PrivateKey

	prodSignerOnce sync.Once
	prodSignerCfg  *WatermarkSignerConfig
	prodSignerErr  error

	testSignerMu  sync.RWMutex
	testSignerSig string
	testSignerCfg *WatermarkSignerConfig
	testSignerErr error
)

// GetCachedWatermarkSignerConfig returns a process-cached WatermarkSignerConfig in production
// to avoid repeated os.Getenv lookups and Ed25519 key parsing on every request.
// In test mode, it automatically invalidates when relevant WATERMARK_CAPABILITY_* env vars change.
func GetCachedWatermarkSignerConfig() (*WatermarkSignerConfig, error) {
	if !testing.Testing() {
		prodSignerOnce.Do(func() {
			prodSignerCfg, prodSignerErr = LoadWatermarkSignerConfigFromEnv()
		})
		return prodSignerCfg, prodSignerErr
	}

	sig := os.Getenv("WATERMARK_CAPABILITY_ALG") + "|" +
		os.Getenv("WATERMARK_CAPABILITY_AUDIENCE") + "|" +
		os.Getenv("WATERMARK_CAPABILITY_ACTIVE_KEY_ID") + "|" +
		os.Getenv("WATERMARK_CAPABILITY_TTL_SECONDS") + "|" +
		os.Getenv("WATERMARK_CAPABILITY_SIGNING_PRIVATE_KEY") + "|" +
		os.Getenv("WATERMARK_CAPABILITY_HMAC_SECRET") + "|" +
		os.Getenv("WATERMARK_CAPABILITY_HMAC_KEYS")

	testSignerMu.RLock()
	if testSignerCfg != nil || testSignerErr != nil {
		if testSignerSig == sig {
			cfg, err := testSignerCfg, testSignerErr
			testSignerMu.RUnlock()
			return cfg, err
		}
	}
	testSignerMu.RUnlock()

	testSignerMu.Lock()
	defer testSignerMu.Unlock()
	if (testSignerCfg != nil || testSignerErr != nil) && testSignerSig == sig {
		return testSignerCfg, testSignerErr
	}
	testSignerCfg, testSignerErr = LoadWatermarkSignerConfigFromEnv()
	testSignerSig = sig
	return testSignerCfg, testSignerErr
}

func getTestEphemeralEd25519Key() ed25519.PrivateKey {
	testEphemeralOnce.Do(func() {
		seed := sha256.Sum256([]byte("numan-unit-test-ephemeral-watermark-ed25519-seed"))
		testEphemeralPriv = ed25519.NewKeyFromSeed(seed[:])
	})
	return testEphemeralPriv
}

// LoadWatermarkSignerConfigFromEnv loads the API-only watermark capability signing material.
// In production, fails closed if no dedicated watermark signing key is configured.
// Never falls back to JWT_SECRET or client session HMAC_SECRET.
func LoadWatermarkSignerConfigFromEnv() (*WatermarkSignerConfig, error) {
	alg := strings.ToLower(strings.TrimSpace(os.Getenv("WATERMARK_CAPABILITY_ALG")))
	if alg == "" {
		alg = "ed25519"
	}
	aud := strings.TrimSpace(os.Getenv("WATERMARK_CAPABILITY_AUDIENCE"))
	if aud == "" {
		aud = WatermarkCapabilityAudience
	}
	kid := strings.TrimSpace(os.Getenv("WATERMARK_CAPABILITY_ACTIVE_KEY_ID"))
	if kid == "" {
		kid = "wm-v1"
	}

	ttl := DefaultWatermarkCapTTLSeconds
	if rawTTL := strings.TrimSpace(os.Getenv("WATERMARK_CAPABILITY_TTL_SECONDS")); rawTTL != "" {
		if parsed, err := strconv.ParseInt(rawTTL, 10, 64); err == nil && parsed > 0 {
			ttl = parsed
		}
	}
	if ttl > MaxWatermarkCapTTLSeconds {
		ttl = MaxWatermarkCapTTLSeconds
	}

	cfg := &WatermarkSignerConfig{
		Algorithm:  alg,
		Audience:   aud,
		ActiveKID:  kid,
		TTLSeconds: ttl,
	}

	switch alg {
	case "ed25519":
		rawKey := strings.TrimSpace(os.Getenv("WATERMARK_CAPABILITY_SIGNING_PRIVATE_KEY"))
		if rawKey == "" {
			if testing.Testing() {
				cfg.Ed25519Key = getTestEphemeralEd25519Key()
				return cfg, nil
			}
			return nil, numan_error.NewAppError(
				http.StatusServiceUnavailable,
				numan_error.CodeWatermarkConfigError,
				"Clé privée Ed25519 de signature watermark non configurée.",
				numan_error.New("WATERMARK_CAPABILITY_SIGNING_PRIVATE_KEY is empty"),
			)
		}
		priv, err := ParseEd25519PrivateKey(rawKey)
		if err != nil {
			return nil, err
		}
		cfg.Ed25519Key = priv
		return cfg, nil

	case "hmac-sha256":
		rawSecret := strings.TrimSpace(os.Getenv("WATERMARK_CAPABILITY_HMAC_SECRET"))
		if rawSecret == "" {
			// Also support key-ring lookup by WATERMARK_CAPABILITY_ACTIVE_KEY_ID.
			for _, item := range strings.Split(os.Getenv("WATERMARK_CAPABILITY_HMAC_KEYS"), ",") {
				item = strings.TrimSpace(item)
				idx := strings.IndexByte(item, ':')
				if idx > 0 && idx < len(item)-1 && strings.TrimSpace(item[:idx]) == kid {
					rawSecret = strings.TrimSpace(item[idx+1:])
					break
				}
			}
		}
		if len(rawSecret) < 16 {
			return nil, numan_error.NewAppError(
				http.StatusServiceUnavailable,
				numan_error.CodeWatermarkConfigError,
				"Secret HMAC de signature watermark non configuré ou trop court.",
				numan_error.New("WATERMARK_CAPABILITY_HMAC_SECRET missing or <16 chars"),
			)
		}
		cfg.HMACSecret = []byte(rawSecret)
		return cfg, nil

	default:
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeWatermarkConfigError,
			"Algorithme de signature watermark non supporté.",
			numan_error.Errorf("unsupported WATERMARK_CAPABILITY_ALG %q", alg),
		)
	}
}

// ParseEd25519PrivateKey decodes a 32-byte seed or 64-byte Ed25519 private key in base64 or hex.
func ParseEd25519PrivateKey(raw string) (ed25519.PrivateKey, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeWatermarkConfigError, "Clé Ed25519 vide.", nil)
	}

	tryDecode := func(b []byte) (ed25519.PrivateKey, bool) {
		switch len(b) {
		case ed25519.SeedSize:
			return ed25519.NewKeyFromSeed(b), true
		case ed25519.PrivateKeySize:
			return ed25519.PrivateKey(b), true
		default:
			return nil, false
		}
	}

	for _, fn := range []func(string) ([]byte, error){
		base64.StdEncoding.DecodeString,
		base64.RawURLEncoding.DecodeString,
		base64.RawStdEncoding.DecodeString,
		hex.DecodeString,
	} {
		if b, err := fn(raw); err == nil {
			if k, ok := tryDecode(b); ok {
				return k, nil
			}
		}
	}
	return nil, numan_error.NewAppError(
		http.StatusInternalServerError,
		numan_error.CodeWatermarkConfigError,
		"Format de clé privée Ed25519 watermark invalide (attendu : 32 ou 64 octets en base64/hex).",
		nil,
	)
}

// appendJSONSafeString appends a JSON-quoted string to dst without reflection on the common ASCII fast-path,
// falling back to encoding/json for control characters, quotes, backslashes, or HTML-sensitive characters.
func appendJSONSafeString(dst []byte, s string) []byte {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c >= 0x80 || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			encoded, err := json.Marshal(s)
			if err != nil {
				return append(dst, `""`...)
			}
			return append(dst, encoded...)
		}
	}
	dst = append(dst, '"')
	dst = append(dst, s...)
	return append(dst, '"')
}

// IssueWatermarkCapability constructs and cryptographically signs an opaque TrustMark capability token.
func IssueWatermarkCapability(cfg *WatermarkSignerConfig, in WatermarkCapabilityInput) (string, error) {
	if cfg == nil {
		return "", numan_error.NewInternal(numan_error.New("watermark signer config is nil"))
	}
	cleanKey := strings.TrimPrefix(strings.TrimSpace(in.ObjectKey), "/")
	if in.MediaID <= 0 || cleanKey == "" || in.AuthorID <= 0 || in.RecipientID <= 0 {
		return "", numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Paramètres de capacité watermark invalides.", nil)
	}

	var sigRawLen int
	switch cfg.Algorithm {
	case "ed25519":
		if len(cfg.Ed25519Key) != ed25519.PrivateKeySize {
			return "", numan_error.NewAppError(http.StatusServiceUnavailable, numan_error.CodeWatermarkConfigError, "Clé Ed25519 invalide.", nil)
		}
		sigRawLen = ed25519.SignatureSize
	case "hmac-sha256":
		if len(cfg.HMACSecret) < 16 {
			return "", numan_error.NewAppError(http.StatusServiceUnavailable, numan_error.CodeWatermarkConfigError, "Secret HMAC watermark invalide.", nil)
		}
		sigRawLen = sha256.Size
	default:
		return "", numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeWatermarkConfigError, "Algorithme watermark invalide.", nil)
	}

	etag := strings.TrimSpace(in.ObjectVersionOrTag)
	if etag == "" {
		etag = "v1:0"
	}

	nowSec := domain.TimeToSeconds(domain.NowTime())
	ttl := cfg.TTLSeconds
	if ttl <= 0 {
		ttl = DefaultWatermarkCapTTLSeconds
	}
	if ttl > MaxWatermarkCapTTLSeconds {
		ttl = MaxWatermarkCapTTLSeconds
	}

	var jtiRaw [12]byte
	if _, err := rand.Read(jtiRaw[:]); err != nil {
		return "", numan_error.NewInternal(err)
	}
	var jtiEnc [16]byte
	base64.RawURLEncoding.Encode(jtiEnc[:], jtiRaw[:])

	var jsonStack [512]byte
	payloadJSON := jsonStack[:0]
	payloadJSON = append(payloadJSON, `{"v":`...)
	payloadJSON = strconv.AppendInt(payloadJSON, WatermarkCapabilityVersionV1, 10)
	payloadJSON = append(payloadJSON, `,"aud":`...)
	payloadJSON = appendJSONSafeString(payloadJSON, cfg.Audience)
	payloadJSON = append(payloadJSON, `,"m":`...)
	payloadJSON = appendJSONSafeString(payloadJSON, WatermarkCapabilityMethod)
	payloadJSON = append(payloadJSON, `,"mid":`...)
	payloadJSON = strconv.AppendInt(payloadJSON, in.MediaID, 10)
	payloadJSON = append(payloadJSON, `,"ok":`...)
	payloadJSON = appendJSONSafeString(payloadJSON, cleanKey)
	payloadJSON = append(payloadJSON, `,"oe":`...)
	payloadJSON = appendJSONSafeString(payloadJSON, etag)
	if in.WatermarkID != 0 {
		payloadJSON = append(payloadJSON, `,"wid":`...)
		payloadJSON = strconv.AppendInt(payloadJSON, in.WatermarkID, 10)
	}
	payloadJSON = append(payloadJSON, `,"aid":`...)
	payloadJSON = strconv.AppendInt(payloadJSON, in.AuthorID, 10)
	payloadJSON = append(payloadJSON, `,"rid":`...)
	payloadJSON = strconv.AppendInt(payloadJSON, in.RecipientID, 10)
	payloadJSON = append(payloadJSON, `,"ct":`...)
	payloadJSON = strconv.AppendInt(payloadJSON, int64(in.ContextType), 10)
	payloadJSON = append(payloadJSON, `,"cid":`...)
	payloadJSON = strconv.AppendInt(payloadJSON, in.ContextID, 10)
	payloadJSON = append(payloadJSON, `,"iat":`...)
	payloadJSON = strconv.AppendInt(payloadJSON, nowSec, 10)
	payloadJSON = append(payloadJSON, `,"exp":`...)
	payloadJSON = strconv.AppendInt(payloadJSON, nowSec+ttl, 10)
	payloadJSON = append(payloadJSON, `,"kid":`...)
	payloadJSON = appendJSONSafeString(payloadJSON, cfg.ActiveKID)
	payloadJSON = append(payloadJSON, `,"jti":"`...)
	payloadJSON = append(payloadJSON, jtiEnc[:]...)
	payloadJSON = append(payloadJSON, `"}`...)

	payloadEncLen := base64.RawURLEncoding.EncodedLen(len(payloadJSON))
	sigEncLen := base64.RawURLEncoding.EncodedLen(sigRawLen)
	out := make([]byte, payloadEncLen+1+sigEncLen)
	base64.RawURLEncoding.Encode(out[:payloadEncLen], payloadJSON)
	out[payloadEncLen] = '.'

	var sig []byte
	switch cfg.Algorithm {
	case "ed25519":
		sig = ed25519.Sign(cfg.Ed25519Key, out[:payloadEncLen])
	case "hmac-sha256":
		var sumBuf [sha256.Size]byte
		mac := hmac.New(sha256.New, cfg.HMACSecret)
		_, _ = mac.Write(out[:payloadEncLen])
		sig = mac.Sum(sumBuf[:0])
	}

	base64.RawURLEncoding.Encode(out[payloadEncLen+1:], sig)
	return string(out), nil
}

// BuildWatermarkCapabilityURL formats `<baseURL>/process?cap=<opaque_capability>`.
func BuildWatermarkCapabilityURL(baseURL string, capToken string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	return trimmed + "/process?cap=" + capToken
}
