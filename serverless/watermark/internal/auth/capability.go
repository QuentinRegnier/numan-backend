package auth

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const (
	CapabilityVersionV1  = 1
	DefaultAudience      = "numan-watermark"
	RequiredHTTPMethod   = http.MethodGet
	MaxWatermarkID61Bit  = int64((1 << 61) - 1) // 2^61 - 1 = 2305843009213693951
	MaxCapabilityLen     = 4096
	ContextTypeAvatar    = int16(0)
	ContextTypePost      = int16(1)
	ContextTypeConvo     = int16(2)
)

// CapabilityClaims represents the cryptographically bound claims inside `?cap=<opaque>`.
type CapabilityClaims struct {
	Version     int    `json:"v"`             // Must be 1
	Audience    string `json:"aud"`           // Must be "numan-watermark"
	Method      string `json:"m"`             // Must be "GET"
	MediaID     int64  `json:"mid"`           // Authoritative media ID (> 0)
	ObjectKey   string `json:"ok"`            // Safe S3 object key within private bucket
	ObjectETag  string `json:"oe"`            // Object version or ETag binding
	WatermarkID int64  `json:"wid,omitempty"` // Optional pre-resolved canonical 61-bit ID (0 => resolve via worker-ingest)
	AuthorID    int64  `json:"aid"`           // Content owner / author ID (> 0)
	RecipientID int64  `json:"rid"`           // Authenticated recipient ID (> 0)
	ContextType int16  `json:"ct"`            // 0=avatar, 1=post, 2=conversation
	ContextID   int64  `json:"cid"`           // >= 0
	IssuedAt    int64  `json:"iat"`           // Unix seconds
	ExpiresAt   int64  `json:"exp"`           // Unix seconds
	KeyID       string `json:"kid"`           // Key identifier for zero-downtime rotation
	JTI         string `json:"jti"`           // Unique nonce / token identifier
}

// VerifyError classifies authorization failures with appropriate HTTP status codes
// (401, 403, 405, 410 — never 502).
type VerifyError struct {
	HTTPStatus int
	Reason     string
	Message    string
}

func (e *VerifyError) Error() string {
	return fmt.Sprintf("capability verification failed (%d %s): %s", e.HTTPStatus, e.Reason, e.Message)
}

// Verifier validates opaque signed capabilities using Ed25519 public keys (recommended,
// watermark cannot forge capabilities) or optional HMAC-SHA256 keys (constant-time).
type Verifier struct {
	alg         string
	audience    string
	maxTTLSec   int64
	clockSkew   int64
	ed25519Keys map[string]ed25519.PublicKey
	hmacKeys    map[string][]byte
}

// NewEd25519Verifier builds a verifier from a map of kid -> base64/hex encoded 32-byte Ed25519 public keys.
func NewEd25519Verifier(publicKeys map[string]string, audience string, maxTTLSec, clockSkewSec int64) (*Verifier, error) {
	if len(publicKeys) == 0 {
		return nil, errors.New("at least one Ed25519 public key is required")
	}
	parsed := make(map[string]ed25519.PublicKey, len(publicKeys))
	for kid, raw := range publicKeys {
		pubBytes, err := decodeKeyMaterial(raw)
		if err != nil {
			return nil, fmt.Errorf("invalid Ed25519 public key for kid %q: %w", kid, err)
		}
		if len(pubBytes) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("invalid Ed25519 public key length for kid %q: got %d, want %d", kid, len(pubBytes), ed25519.PublicKeySize)
		}
		parsed[kid] = ed25519.PublicKey(pubBytes)
	}
	return &Verifier{
		alg:         "ed25519",
		audience:    audience,
		maxTTLSec:   maxTTLSec,
		clockSkew:   clockSkewSec,
		ed25519Keys: parsed,
	}, nil
}

// NewHMACVerifier builds an optional symmetric HMAC-SHA256 verifier (constant-time).
// Security note: if HMAC is chosen instead of Ed25519, compromise of the watermark service
// permits capability forgery. Prefer Ed25519 in production.
func NewHMACVerifier(hmacKeys map[string]string, audience string, maxTTLSec, clockSkewSec int64) (*Verifier, error) {
	if len(hmacKeys) == 0 {
		return nil, errors.New("at least one HMAC key is required")
	}
	parsed := make(map[string][]byte, len(hmacKeys))
	for kid, raw := range hmacKeys {
		if len(raw) < 16 {
			return nil, fmt.Errorf("HMAC key for kid %q must be at least 16 bytes", kid)
		}
		parsed[kid] = []byte(raw)
	}
	return &Verifier{
		alg:       "hmac-sha256",
		audience:  audience,
		maxTTLSec: maxTTLSec,
		clockSkew: clockSkewSec,
		hmacKeys:  parsed,
	}, nil
}

// Verify checks the opaque capability token `<base64url(payload)>.<base64url(sig)>` against
// the request HTTP method and current wall-clock time.
func (v *Verifier) Verify(token string, requestMethod string, now time.Time) (*CapabilityClaims, *VerifyError) {
	if requestMethod != RequiredHTTPMethod {
		return nil, &VerifyError{
			HTTPStatus: http.StatusMethodNotAllowed,
			Reason:     "method_not_allowed",
			Message:    "only GET is allowed",
		}
	}

	token = strings.TrimSpace(token)
	if token == "" {
		return nil, &VerifyError{
			HTTPStatus: http.StatusUnauthorized,
			Reason:     "missing_capability",
			Message:    "missing capability parameter",
		}
	}
	if len(token) > MaxCapabilityLen {
		return nil, &VerifyError{
			HTTPStatus: http.StatusForbidden,
			Reason:     "capability_too_large",
			Message:    "malformed capability",
		}
	}

	dotIdx := strings.IndexByte(token, '.')
	if dotIdx <= 0 || dotIdx >= len(token)-1 || strings.IndexByte(token[dotIdx+1:], '.') >= 0 {
		return nil, &VerifyError{
			HTTPStatus: http.StatusUnauthorized,
			Reason:     "malformed_token",
			Message:    "malformed capability format",
		}
	}

	payloadB64 := token[:dotIdx]
	sigB64 := token[dotIdx+1:]

	payloadBytes, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return nil, &VerifyError{
			HTTPStatus: http.StatusUnauthorized,
			Reason:     "malformed_payload_encoding",
			Message:    "malformed capability payload",
		}
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return nil, &VerifyError{
			HTTPStatus: http.StatusUnauthorized,
			Reason:     "malformed_signature_encoding",
			Message:    "malformed capability signature",
		}
	}

	var claims CapabilityClaims
	dec := json.NewDecoder(strings.NewReader(string(payloadBytes)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&claims); err != nil {
		return nil, &VerifyError{
			HTTPStatus: http.StatusUnauthorized,
			Reason:     "malformed_claims_json",
			Message:    "malformed capability claims",
		}
	}

	// Verify cryptographic signature BEFORE trusting any claim beyond kid lookup.
	if claims.KeyID == "" {
		return nil, &VerifyError{
			HTTPStatus: http.StatusUnauthorized,
			Reason:     "missing_key_id",
			Message:    "missing key id",
		}
	}
	signingInput := []byte(payloadB64)
	if !v.verifySignature(claims.KeyID, signingInput, sigBytes) {
		return nil, &VerifyError{
			HTTPStatus: http.StatusUnauthorized,
			Reason:     "invalid_signature",
			Message:    "invalid capability signature",
		}
	}

	// Strict semantic claim verification.
	if claims.Version != CapabilityVersionV1 {
		return nil, &VerifyError{
			HTTPStatus: http.StatusForbidden,
			Reason:     "unsupported_version",
			Message:    "unsupported capability version",
		}
	}
	if claims.Audience != v.audience {
		return nil, &VerifyError{
			HTTPStatus: http.StatusForbidden,
			Reason:     "wrong_audience",
			Message:    "invalid capability audience",
		}
	}
	if claims.Method != RequiredHTTPMethod {
		return nil, &VerifyError{
			HTTPStatus: http.StatusForbidden,
			Reason:     "wrong_method",
			Message:    "invalid capability method",
		}
	}

	nowSec := now.Unix()
	if claims.IssuedAt <= 0 || claims.ExpiresAt <= 0 || claims.ExpiresAt <= claims.IssuedAt {
		return nil, &VerifyError{
			HTTPStatus: http.StatusForbidden,
			Reason:     "invalid_time_bounds",
			Message:    "invalid capability timestamps",
		}
	}
	if claims.ExpiresAt-claims.IssuedAt > v.maxTTLSec {
		return nil, &VerifyError{
			HTTPStatus: http.StatusForbidden,
			Reason:     "ttl_exceeded",
			Message:    "capability TTL exceeds policy",
		}
	}
	if claims.IssuedAt > nowSec+v.clockSkew {
		return nil, &VerifyError{
			HTTPStatus: http.StatusForbidden,
			Reason:     "future_issued_at",
			Message:    "capability not yet valid",
		}
	}
	if nowSec > claims.ExpiresAt {
		return nil, &VerifyError{
			HTTPStatus: http.StatusGone,
			Reason:     "expired",
			Message:    "capability expired",
		}
	}

	if claims.MediaID <= 0 || claims.AuthorID <= 0 || claims.RecipientID <= 0 {
		return nil, &VerifyError{
			HTTPStatus: http.StatusForbidden,
			Reason:     "invalid_identity_claims",
			Message:    "invalid media or user claims",
		}
	}
	if claims.ContextType != ContextTypeAvatar && claims.ContextType != ContextTypePost && claims.ContextType != ContextTypeConvo {
		return nil, &VerifyError{
			HTTPStatus: http.StatusForbidden,
			Reason:     "invalid_context_type",
			Message:    "invalid context type",
		}
	}
	if claims.ContextID < 0 || (claims.ContextType != ContextTypeAvatar && claims.ContextID == 0) {
		return nil, &VerifyError{
			HTTPStatus: http.StatusForbidden,
			Reason:     "invalid_context_id",
			Message:    "invalid context id",
		}
	}
	if claims.WatermarkID < 0 || claims.WatermarkID > MaxWatermarkID61Bit {
		return nil, &VerifyError{
			HTTPStatus: http.StatusForbidden,
			Reason:     "invalid_watermark_id",
			Message:    "watermark id out of 61-bit bounds",
		}
	}
	if !isSafeObjectKey(claims.ObjectKey) {
		return nil, &VerifyError{
			HTTPStatus: http.StatusForbidden,
			Reason:     "invalid_object_key",
			Message:    "invalid object key",
		}
	}
	if strings.TrimSpace(claims.ObjectETag) == "" || len(claims.ObjectETag) > 128 {
		return nil, &VerifyError{
			HTTPStatus: http.StatusForbidden,
			Reason:     "invalid_object_etag",
			Message:    "missing or invalid object version/etag",
		}
	}
	if len(strings.TrimSpace(claims.JTI)) < 8 || len(claims.JTI) > 128 {
		return nil, &VerifyError{
			HTTPStatus: http.StatusForbidden,
			Reason:     "invalid_jti",
			Message:    "missing or invalid capability nonce",
		}
	}

	return &claims, nil
}

func (v *Verifier) verifySignature(kid string, signingInput, sig []byte) bool {
	switch v.alg {
	case "ed25519":
		pub, ok := v.ed25519Keys[kid]
		if !ok || len(sig) != ed25519.SignatureSize {
			return false
		}
		return ed25519.Verify(pub, signingInput, sig)
	case "hmac-sha256":
		secret, ok := v.hmacKeys[kid]
		if !ok || len(sig) != sha256.Size {
			return false
		}
		mac := hmac.New(sha256.New, secret)
		_, _ = mac.Write(signingInput)
		expected := mac.Sum(nil)
		return hmac.Equal(sig, expected)
	default:
		return false
	}
}

func isSafeObjectKey(key string) bool {
	if key == "" || len(key) > 512 {
		return false
	}
	if strings.HasPrefix(key, "/") || strings.Contains(key, "..") || strings.Contains(key, "\\") {
		return false
	}
	if strings.Contains(key, "://") || strings.ContainsAny(key, " \t\r\n\x00?#") {
		return false
	}
	return true
}

func decodeKeyMaterial(raw string) ([]byte, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("empty key material")
	}
	// Try standard base64, raw URL base64, then hex.
	if b, err := base64.StdEncoding.DecodeString(raw); err == nil && len(b) == ed25519.PublicKeySize {
		return b, nil
	}
	if b, err := base64.RawURLEncoding.DecodeString(raw); err == nil && len(b) == ed25519.PublicKeySize {
		return b, nil
	}
	if b, err := base64.RawStdEncoding.DecodeString(raw); err == nil && len(b) == ed25519.PublicKeySize {
		return b, nil
	}
	if b, err := hex.DecodeString(raw); err == nil && len(b) == ed25519.PublicKeySize {
		return b, nil
	}
	return nil, errors.New("key material must be 32-byte Ed25519 public key in base64 or hex")
}
