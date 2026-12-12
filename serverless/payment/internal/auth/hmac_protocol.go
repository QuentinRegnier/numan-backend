// Package auth implements the strict Inter-Service HMAC v1 authentication
// protocol used independently in both directions between server/ and
// serverless/payment/ with completely separate key rings.
package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// ProtocolVersionV1 is the only supported inter-service HMAC protocol version.
	ProtocolVersionV1 = "v1"

	// MinSecretBytes enforces minimum entropy on HMAC keys.
	MinSecretBytes = 16

	// DefaultMaxNonceEntries bounds memory usage of the in-memory anti-replay cache.
	DefaultMaxNonceEntries = 100000

	// DefaultClockSkew is the default allowed timestamp drift (±60s).
	DefaultClockSkew = 60 * time.Second

	// MaxClockSkew is the maximum permitted timestamp skew configuration (300s).
	MaxClockSkew = 300 * time.Second

	HeaderProtocolVersion = "X-Numan-Protocol-Version"
	HeaderKeyID           = "X-Numan-Key-Id"
	HeaderTimestamp       = "X-Numan-Timestamp"
	HeaderNonce           = "X-Numan-Nonce"
	HeaderBodySHA256      = "X-Numan-Body-SHA256"
	HeaderSignature       = "X-Numan-Signature"
)

// AuthError classifies authentication failures for structured metrics and HTTP responses.
type AuthError struct {
	HTTPStatus int
	Reason     string
	Message    string
}

func (e *AuthError) Error() string {
	return fmt.Sprintf("%s: %s", e.Reason, e.Message)
}

// CanonicalString builds the exact HMAC v1 canonical payload:
//
//	v1\n<UPPER_HTTP_METHOD>\n<CANONICAL_PATH>\n<KEY_ID>\n<TIMESTAMP>\n<NONCE>\n<BODY_SHA256>
func CanonicalString(method, canonicalPath, keyID, timestamp, nonce, bodySHA256 string) string {
	return ProtocolVersionV1 + "\n" +
		strings.ToUpper(strings.TrimSpace(method)) + "\n" +
		canonicalPath + "\n" +
		keyID + "\n" +
		timestamp + "\n" +
		nonce + "\n" +
		bodySHA256
}

// BodySHA256Hex returns the lowercase hex SHA-256 digest of raw body bytes.
func BodySHA256Hex(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// ComputeSignature computes the lowercase hex HMAC-SHA256 of the canonical string.
func ComputeSignature(secret []byte, canonical string) string {
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(canonical))
	return hex.EncodeToString(mac.Sum(nil))
}

// Signer signs outbound HTTP requests using the active key in a dedicated key ring.
type Signer struct {
	keyID   string
	secret  []byte
	nowFn   func() time.Time
	nonceFn func() (string, error)
}

// NewSigner constructs a Direction-2 (or Direction-1 in tests) HMAC v1 request signer.
func NewSigner(keyID string, secret string) (*Signer, error) {
	kid := strings.TrimSpace(keyID)
	if kid == "" {
		return nil, errors.New("HMAC active key ID is required")
	}
	if len(secret) < MinSecretBytes {
		return nil, fmt.Errorf("HMAC secret for key %q must be at least %d bytes", kid, MinSecretBytes)
	}
	secCopy := make([]byte, len(secret))
	copy(secCopy, secret)
	return &Signer{
		keyID:   kid,
		secret:  secCopy,
		nowFn:   time.Now,
		nonceFn: generateNonceHex,
	}, nil
}

// SetClock overrides the clock used for timestamp generation (testing).
func (s *Signer) SetClock(fn func() time.Time) {
	if fn != nil {
		s.nowFn = fn
	}
}

// SetNonceGenerator overrides nonce generation (testing).
func (s *Signer) SetNonceGenerator(fn func() (string, error)) {
	if fn != nil {
		s.nonceFn = fn
	}
}

// SignRequest attaches all required X-Numan-* HMAC v1 headers to req for raw body bytes.
func (s *Signer) SignRequest(req *http.Request, body []byte) error {
	if s == nil {
		return errors.New("signer is nil")
	}
	if req == nil || req.URL == nil {
		return errors.New("request and URL are required")
	}
	canonicalPath := req.URL.Path
	if canonicalPath == "" {
		canonicalPath = "/"
	}
	if req.Method == http.MethodPost || req.Method == http.MethodPut || req.Method == http.MethodPatch {
		if req.Header.Get("Content-Type") == "" {
			req.Header.Set("Content-Type", "application/json")
		}
	}

	nonce, err := s.nonceFn()
	if err != nil {
		return fmt.Errorf("generate nonce: %w", err)
	}
	if !isValidNonceHex(nonce) {
		return errors.New("generated nonce must be 32..128 lowercase hex characters")
	}
	ts := strconv.FormatInt(s.nowFn().UTC().Unix(), 10)
	bodyHash := BodySHA256Hex(body)
	canonical := CanonicalString(req.Method, canonicalPath, s.keyID, ts, nonce, bodyHash)
	sig := ComputeSignature(s.secret, canonical)

	req.Header.Set(HeaderProtocolVersion, ProtocolVersionV1)
	req.Header.Set(HeaderKeyID, s.keyID)
	req.Header.Set(HeaderTimestamp, ts)
	req.Header.Set(HeaderNonce, nonce)
	req.Header.Set(HeaderBodySHA256, bodyHash)
	req.Header.Set(HeaderSignature, sig)
	return nil
}

// NonceStore provides bounded, TTL-expiring anti-replay storage for verified nonces.
type NonceStore struct {
	mu         sync.Mutex
	maxEntries int
	ttl        time.Duration
	entries    map[string]time.Time
	lastSweep  time.Time
}

// NewNonceStore constructs a bounded in-memory NonceStore.
func NewNonceStore(maxEntries int, ttl time.Duration) *NonceStore {
	if maxEntries <= 0 {
		maxEntries = DefaultMaxNonceEntries
	}
	if ttl <= 0 {
		ttl = 2*DefaultClockSkew + 30*time.Second
	}
	return &NonceStore{
		maxEntries: maxEntries,
		ttl:        ttl,
		entries:    make(map[string]time.Time),
	}
}

// ErrNonceReplay is returned when a nonce has already been observed within its TTL window.
var ErrNonceReplay = errors.New("replayed nonce")

// ErrNonceStoreFull is returned fail-closed when the nonce store is saturated with active nonces.
var ErrNonceStoreFull = errors.New("nonce store at capacity")

// CheckAndRecord atomically verifies key has not been seen within its TTL and stores it.
func (ns *NonceStore) CheckAndRecord(key string, now time.Time) error {
	ns.mu.Lock()
	defer ns.mu.Unlock()

	if exp, exists := ns.entries[key]; exists {
		if now.Before(exp) {
			return ErrNonceReplay
		}
		delete(ns.entries, key)
	}

	// Periodic lazy sweep or capacity-triggered eviction of expired entries.
	// Throttle capacity-triggered sweeps to at most once per second so a saturated
	// store cannot degenerate into an O(maxEntries) mutex hold on every request.
	if now.Sub(ns.lastSweep) >= ns.ttl/2 || (len(ns.entries) >= ns.maxEntries && now.Sub(ns.lastSweep) >= time.Second) {
		ns.evictExpiredLocked(now)
	}
	if len(ns.entries) >= ns.maxEntries {
		// Fail closed: do NOT evict unexpired nonces (that would open a replay window).
		return ErrNonceStoreFull
	}
	ns.entries[key] = now.Add(ns.ttl)
	return nil
}

// Len returns the current number of stored nonces (including unexpired entries).
func (ns *NonceStore) Len() int {
	ns.mu.Lock()
	defer ns.mu.Unlock()
	return len(ns.entries)
}

func (ns *NonceStore) evictExpiredLocked(now time.Time) {
	for k, exp := range ns.entries {
		if !now.Before(exp) {
			delete(ns.entries, k)
		}
	}
	ns.lastSweep = now
}

// Verifier validates inbound HTTP requests signed under the Inter-Service HMAC v1 protocol.
type Verifier struct {
	keys       map[string][]byte
	clockSkew  time.Duration
	nonceStore *NonceStore
	nowFn      func() time.Time
}

// NewVerifier constructs an inbound HMAC v1 Verifier with a dedicated key ring,
// timestamp skew tolerance, and bounded anti-replay NonceStore.
func NewVerifier(keys map[string]string, clockSkew time.Duration, maxNonceEntries int) (*Verifier, error) {
	if len(keys) == 0 {
		return nil, errors.New("at least one HMAC verification key is required")
	}
	if clockSkew < 0 || clockSkew > MaxClockSkew {
		return nil, fmt.Errorf("clock skew must be between 0s and %s", MaxClockSkew)
	}
	copied := make(map[string][]byte, len(keys))
	for rawKid, rawSec := range keys {
		kid := strings.TrimSpace(rawKid)
		if kid == "" {
			return nil, errors.New("HMAC key ID must not be empty")
		}
		if len(rawSec) < MinSecretBytes {
			return nil, fmt.Errorf("HMAC secret for key %q must be at least %d bytes", kid, MinSecretBytes)
		}
		b := make([]byte, len(rawSec))
		copy(b, rawSec)
		copied[kid] = b
	}
	nonceTTL := 2*clockSkew + 30*time.Second
	return &Verifier{
		keys:       copied,
		clockSkew:  clockSkew,
		nonceStore: NewNonceStore(maxNonceEntries, nonceTTL),
		nowFn:      time.Now,
	}, nil
}

// SetClock overrides the verification clock (for deterministic tests).
func (v *Verifier) SetClock(fn func() time.Time) {
	if fn != nil {
		v.nowFn = fn
	}
}

// VerifyRequest enforces every HMAC v1 header, Content-Type (on POST), key lookup,
// timestamp skew, body SHA-256 digest, constant-time HMAC signature, and nonce replay check.
// Returns the authenticated key ID on success.
func (v *Verifier) VerifyRequest(req *http.Request, rawBody []byte) (string, *AuthError) {
	if v == nil {
		return "", &AuthError{HTTPStatus: http.StatusInternalServerError, Reason: "verifier_unconfigured", Message: "auth verifier not configured"}
	}
	if req == nil || req.URL == nil {
		return "", &AuthError{HTTPStatus: http.StatusUnauthorized, Reason: "invalid_request", Message: "invalid request"}
	}

	// 1. Strict Content-Type check on POST/PUT/PATCH.
	if req.Method == http.MethodPost || req.Method == http.MethodPut || req.Method == http.MethodPatch {
		ct := strings.TrimSpace(req.Header.Get("Content-Type"))
		mediaType, _, err := mime.ParseMediaType(ct)
		if err != nil || mediaType != "application/json" {
			return "", &AuthError{
				HTTPStatus: http.StatusUnsupportedMediaType,
				Reason:     "invalid_content_type",
				Message:    "Content-Type must be application/json",
			}
		}
	}

	// 2. Protocol version check.
	proto := strings.TrimSpace(req.Header.Get(HeaderProtocolVersion))
	if proto != ProtocolVersionV1 {
		return "", &AuthError{
			HTTPStatus: http.StatusUnauthorized,
			Reason:     "invalid_protocol_version",
			Message:    "unsupported protocol version",
		}
	}

	// 3. Key ID lookup (unknown kid rejected with 401).
	kid := strings.TrimSpace(req.Header.Get(HeaderKeyID))
	if kid == "" {
		return "", &AuthError{
			HTTPStatus: http.StatusUnauthorized,
			Reason:     "missing_key_id",
			Message:    "missing key id",
		}
	}
	secret, ok := v.keys[kid]
	if !ok {
		return "", &AuthError{
			HTTPStatus: http.StatusUnauthorized,
			Reason:     "unknown_key_id",
			Message:    "unknown key id",
		}
	}

	// 4. Timestamp parsing and clock skew check.
	tsRaw := strings.TrimSpace(req.Header.Get(HeaderTimestamp))
	tsSec, err := strconv.ParseInt(tsRaw, 10, 64)
	if err != nil || tsSec <= 0 {
		return "", &AuthError{
			HTTPStatus: http.StatusUnauthorized,
			Reason:     "invalid_timestamp",
			Message:    "invalid timestamp header",
		}
	}
	now := v.nowFn().UTC().Truncate(time.Second)
	reqTime := time.Unix(tsSec, 0).UTC()
	skew := now.Sub(reqTime)
	if skew < 0 {
		skew = -skew
	}
	if skew > v.clockSkew {
		return "", &AuthError{
			HTTPStatus: http.StatusUnauthorized,
			Reason:     "timestamp_skew_exceeded",
			Message:    "request timestamp outside allowed window",
		}
	}

	// 5. Nonce format validation (32..128 lowercase hex chars = 16..64 bytes).
	nonce := strings.TrimSpace(req.Header.Get(HeaderNonce))
	if !isValidNonceHex(nonce) {
		return "", &AuthError{
			HTTPStatus: http.StatusUnauthorized,
			Reason:     "invalid_nonce",
			Message:    "invalid nonce format",
		}
	}

	// 6. Body SHA-256 constant-time verification.
	bodyHashHeader := strings.TrimSpace(req.Header.Get(HeaderBodySHA256))
	if !isLowerHexOfLen(bodyHashHeader, 64) {
		return "", &AuthError{
			HTTPStatus: http.StatusUnauthorized,
			Reason:     "invalid_body_hash",
			Message:    "invalid body hash header",
		}
	}
	computedBodyHash := BodySHA256Hex(rawBody)
	if subtle.ConstantTimeCompare([]byte(bodyHashHeader), []byte(computedBodyHash)) != 1 {
		return "", &AuthError{
			HTTPStatus: http.StatusUnauthorized,
			Reason:     "body_hash_mismatch",
			Message:    "body hash mismatch",
		}
	}

	// 7. Constant-time HMAC-SHA256 verification BEFORE touching the nonce store
	//    so unauthenticated traffic cannot fill the anti-replay cache.
	sigHeader := strings.TrimSpace(req.Header.Get(HeaderSignature))
	if !isLowerHexOfLen(sigHeader, 64) {
		return "", &AuthError{
			HTTPStatus: http.StatusUnauthorized,
			Reason:     "invalid_signature_format",
			Message:    "invalid signature format",
		}
	}
	providedSigBytes, err := hex.DecodeString(sigHeader)
	if err != nil {
		return "", &AuthError{
			HTTPStatus: http.StatusUnauthorized,
			Reason:     "invalid_signature_format",
			Message:    "invalid signature encoding",
		}
	}

	canonicalPath := req.URL.Path
	if canonicalPath == "" {
		canonicalPath = "/"
	}
	canonical := CanonicalString(req.Method, canonicalPath, kid, tsRaw, nonce, bodyHashHeader)
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(canonical))
	expectedSigBytes := mac.Sum(nil)

	if !hmac.Equal(providedSigBytes, expectedSigBytes) {
		return "", &AuthError{
			HTTPStatus: http.StatusUnauthorized,
			Reason:     "signature_mismatch",
			Message:    "invalid request signature",
		}
	}

	// 8. Anti-replay nonce check & record (scoped by kid:nonce).
	if err := v.nonceStore.CheckAndRecord(kid+":"+nonce, now); err != nil {
		if errors.Is(err, ErrNonceReplay) {
			return "", &AuthError{
				HTTPStatus: http.StatusUnauthorized,
				Reason:     "nonce_replayed",
				Message:    "replayed request nonce",
			}
		}
		return "", &AuthError{
			HTTPStatus: http.StatusServiceUnavailable,
			Reason:     "nonce_store_saturated",
			Message:    "anti-replay store temporarily unavailable",
		}
	}

	return kid, nil
}

func generateNonceHex() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}

func isValidNonceHex(s string) bool {
	if len(s) < 32 || len(s) > 128 || len(s)%2 != 0 {
		return false
	}
	return isLowerHex(s)
}

func isLowerHexOfLen(s string, expectedLen int) bool {
	return len(s) == expectedLen && isLowerHex(s)
}

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') {
			continue
		}
		return false
	}
	return true
}
