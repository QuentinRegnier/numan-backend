package security

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	json "github.com/goccy/go-json"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
)

const (
	WatermarkCapabilityVersionV1  = 1
	WatermarkCapabilityAudience   = "numan-watermark"
	WatermarkCapabilityMethod     = http.MethodGet
	DefaultWatermarkCapTTLSeconds = int64(300)
	MaxWatermarkCapTTLSeconds     = int64(3600)

	// JTI = base64url(bootID[8B] || atomicSeq[8B] || csprng[12B]) = 28 raw bytes -> 38 Base64URL chars.
	// - Within a single process lifetime (up to 2^64 emissions), atomicSeq guarantees distinctness.
	// - Across pods and restarts, 64-bit random bootID + 96-bit per-emission CSPRNG provide 160 bits
	//   of fresh unpredictability (collision probability ~ n^2 / 2^161, negligible at production scale).
	watermarkJTIRandomBytes  = 12
	watermarkJTIRawBytes     = 8 + 8 + watermarkJTIRandomBytes // 28 bytes
	watermarkJTIEncodedBytes = 38                              // base64.RawURLEncoding.EncodedLen(28)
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

	// Precomputed immutable JSON fragments (optional; populated by LoadWatermarkSignerConfigFromEnv
	// or built on the stack when a config struct is constructed directly).
	staticJSONPrefix []byte // `{"v":1,"aud":"...","m":"GET","mid":`
	staticKIDPrefix  []byte // `,"kid":"...","jti":"`
}

// PreparePrecomputedFragments pre-builds static JSON fragments for a manually constructed
// WatermarkSignerConfig so repeated signing calls avoid re-encoding constant fields.
func (cfg *WatermarkSignerConfig) PreparePrecomputedFragments() {
	if cfg == nil {
		return
	}
	cfg.staticJSONPrefix = buildStaticJSONPrefix(cfg.Audience)
	cfg.staticKIDPrefix = buildStaticKIDPrefix(cfg.ActiveKID)
}

func buildStaticJSONPrefix(audience string) []byte {
	buf := make([]byte, 0, 64)
	buf = append(buf, `{"v":`...)
	buf = strconv.AppendInt(buf, WatermarkCapabilityVersionV1, 10)
	buf = append(buf, `,"aud":`...)
	buf = appendJSONSafeString(buf, audience)
	buf = append(buf, `,"m":`...)
	buf = appendJSONSafeString(buf, WatermarkCapabilityMethod)
	buf = append(buf, `,"mid":`...)
	return buf
}

func buildStaticKIDPrefix(activeKID string) []byte {
	buf := make([]byte, 0, 48)
	buf = append(buf, `,"kid":`...)
	buf = appendJSONSafeString(buf, activeKID)
	buf = append(buf, `,"jti":"`...)
	return buf
}

type watermarkEnvSnapshot [7]string

func readWatermarkEnvSnapshot() watermarkEnvSnapshot {
	return watermarkEnvSnapshot{
		os.Getenv("WATERMARK_CAPABILITY_ALG"),
		os.Getenv("WATERMARK_CAPABILITY_AUDIENCE"),
		os.Getenv("WATERMARK_CAPABILITY_ACTIVE_KEY_ID"),
		os.Getenv("WATERMARK_CAPABILITY_TTL_SECONDS"),
		os.Getenv("WATERMARK_CAPABILITY_SIGNING_PRIVATE_KEY"),
		os.Getenv("WATERMARK_CAPABILITY_HMAC_SECRET"),
		os.Getenv("WATERMARK_CAPABILITY_HMAC_KEYS"),
	}
}

var (
	watermarkBootOnce sync.Once
	watermarkBootID   [8]byte
	watermarkBootErr  error
	watermarkJTISeq   atomic.Uint64

	watermarkURLPrefixCache sync.Map // map[string]string: static baseURL -> "<trimmed>/process?cap="

	watermarkScratchPool = sync.Pool{
		New: func() any {
			return &watermarkScratch{
				jsonBuf: make([]byte, 0, 512),
				b64Buf:  make([]byte, 0, 512),
			}
		},
	}

	watermarkPoolOnce sync.Once
	watermarkPoolCh   chan watermarkSignChunk

	testEphemeralOnce sync.Once
	testEphemeralPriv ed25519.PrivateKey

	prodSignerOnce sync.Once
	prodSignerCfg  *WatermarkSignerConfig
	prodSignerErr  error

	testSignerMu   sync.RWMutex
	testSignerSnap watermarkEnvSnapshot
	testSignerSet  bool
	testSignerCfg  *WatermarkSignerConfig
	testSignerErr  error
)

func getWatermarkBootID() ([8]byte, error) {
	watermarkBootOnce.Do(func() {
		_, watermarkBootErr = rand.Read(watermarkBootID[:])
	})
	return watermarkBootID, watermarkBootErr
}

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

	snap := readWatermarkEnvSnapshot()

	testSignerMu.RLock()
	if testSignerSet && testSignerSnap == snap {
		cfg, err := testSignerCfg, testSignerErr
		testSignerMu.RUnlock()
		return cfg, err
	}
	testSignerMu.RUnlock()

	testSignerMu.Lock()
	defer testSignerMu.Unlock()
	if testSignerSet && testSignerSnap == snap {
		return testSignerCfg, testSignerErr
	}
	testSignerCfg, testSignerErr = LoadWatermarkSignerConfigFromEnv()
	testSignerSnap = snap
	testSignerSet = true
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
	cfg.PreparePrecomputedFragments()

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
			for item := range strings.SplitSeq(os.Getenv("WATERMARK_CAPABILITY_HMAC_KEYS"), ",") {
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

func validateWatermarkSignerConfig(cfg *WatermarkSignerConfig) (int, int64, error) {
	if cfg == nil {
		return 0, 0, numan_error.NewInternal(numan_error.New("watermark signer config is nil"))
	}
	var sigRawLen int
	switch cfg.Algorithm {
	case "ed25519":
		if len(cfg.Ed25519Key) != ed25519.PrivateKeySize {
			return 0, 0, numan_error.NewAppError(http.StatusServiceUnavailable, numan_error.CodeWatermarkConfigError, "Clé Ed25519 invalide.", nil)
		}
		sigRawLen = ed25519.SignatureSize
	case "hmac-sha256":
		if len(cfg.HMACSecret) < 16 {
			return 0, 0, numan_error.NewAppError(http.StatusServiceUnavailable, numan_error.CodeWatermarkConfigError, "Secret HMAC watermark invalide.", nil)
		}
		sigRawLen = sha256.Size
	default:
		return 0, 0, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeWatermarkConfigError, "Algorithme watermark invalide.", nil)
	}

	ttl := cfg.TTLSeconds
	if ttl <= 0 {
		ttl = DefaultWatermarkCapTTLSeconds
	}
	if ttl > MaxWatermarkCapTTLSeconds {
		ttl = MaxWatermarkCapTTLSeconds
	}
	return sigRawLen, ttl, nil
}

type watermarkScratch struct {
	jsonBuf []byte
	b64Buf  []byte
	sigB64  [88]byte // base64.RawURLEncoding.EncodedLen(64) == 86
}

func formatWatermarkURLPrefix(baseURL string) string {
	if cached, ok := watermarkURLPrefixCache.Load(baseURL); ok {
		return cached.(string)
	}
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	prefix := trimmed + "/process?cap="
	watermarkURLPrefixCache.Store(baseURL, prefix)
	return prefix
}

func encodeWatermarkJTI(dst *[watermarkJTIEncodedBytes]byte, bootID [8]byte, seq uint64, random12 []byte) {
	var raw [watermarkJTIRawBytes]byte
	copy(raw[0:8], bootID[:])
	binary.BigEndian.PutUint64(raw[8:16], seq)
	copy(raw[16:28], random12[:watermarkJTIRandomBytes])
	base64.RawURLEncoding.Encode(dst[:], raw[:])
}

func issueWatermarkCapabilityWithScratch(
	urlPrefix string,
	cfg *WatermarkSignerConfig,
	staticPrefix []byte,
	staticKID []byte,
	sigRawLen int,
	ttl int64,
	nowSec int64,
	bootID [8]byte,
	seq uint64,
	in WatermarkCapabilityInput,
	jtiRandom []byte,
	reusableHMAC hash.Hash,
	sc *watermarkScratch,
) (string, error) {
	cleanKey := strings.TrimPrefix(strings.TrimSpace(in.ObjectKey), "/")
	if in.MediaID <= 0 || cleanKey == "" || in.AuthorID <= 0 || in.RecipientID <= 0 {
		return "", numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Paramètres de capacité watermark invalides.", nil)
	}

	etag := strings.TrimSpace(in.ObjectVersionOrTag)
	if etag == "" {
		etag = "v1:0"
	}

	var jtiEnc [watermarkJTIEncodedBytes]byte
	encodeWatermarkJTI(&jtiEnc, bootID, seq, jtiRandom)

	payloadJSON := sc.jsonBuf[:0]
	payloadJSON = append(payloadJSON, staticPrefix...)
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
	payloadJSON = append(payloadJSON, staticKID...)
	payloadJSON = append(payloadJSON, jtiEnc[:]...)
	payloadJSON = append(payloadJSON, `"}`...)
	sc.jsonBuf = payloadJSON

	payloadEncLen := base64.RawURLEncoding.EncodedLen(len(payloadJSON))
	if cap(sc.b64Buf) < payloadEncLen {
		sc.b64Buf = make([]byte, payloadEncLen)
	}
	payloadDst := sc.b64Buf[:payloadEncLen]
	base64.RawURLEncoding.Encode(payloadDst, payloadJSON)

	var sig []byte
	switch cfg.Algorithm {
	case "ed25519":
		sig = ed25519.Sign(cfg.Ed25519Key, payloadDst)
	case "hmac-sha256":
		var sumBuf [sha256.Size]byte
		mac := reusableHMAC
		if mac == nil {
			mac = hmac.New(sha256.New, cfg.HMACSecret)
		} else {
			mac.Reset()
		}
		_, _ = mac.Write(payloadDst)
		sig = mac.Sum(sumBuf[:0])
	}

	sigEncLen := base64.RawURLEncoding.EncodedLen(sigRawLen)
	base64.RawURLEncoding.Encode(sc.sigB64[:sigEncLen], sig)

	var b strings.Builder
	b.Grow(len(urlPrefix) + payloadEncLen + 1 + sigEncLen)
	if len(urlPrefix) > 0 {
		b.WriteString(urlPrefix)
	}
	b.Write(payloadDst)
	b.WriteByte('.')
	b.Write(sc.sigB64[:sigEncLen])
	return b.String(), nil
}

func issueWatermarkCapabilityWithPrefix(
	urlPrefix string,
	cfg *WatermarkSignerConfig,
	staticPrefix []byte,
	staticKID []byte,
	sigRawLen int,
	ttl int64,
	nowSec int64,
	bootID [8]byte,
	seq uint64,
	in WatermarkCapabilityInput,
	jtiRandom []byte,
	reusableHMAC hash.Hash,
) (string, error) {
	sc := watermarkScratchPool.Get().(*watermarkScratch)
	res, err := issueWatermarkCapabilityWithScratch(
		urlPrefix, cfg, staticPrefix, staticKID, sigRawLen, ttl, nowSec,
		bootID, seq, in, jtiRandom, reusableHMAC, sc,
	)
	if cap(sc.jsonBuf) <= 4096 && cap(sc.b64Buf) <= 4096 {
		watermarkScratchPool.Put(sc)
	}
	return res, err
}

func resolveStaticFragments(cfg *WatermarkSignerConfig, prefixStack *[96]byte, kidStack *[64]byte) ([]byte, []byte) {
	prefix := cfg.staticJSONPrefix
	if len(prefix) == 0 {
		p := prefixStack[:0]
		p = append(p, `{"v":`...)
		p = strconv.AppendInt(p, WatermarkCapabilityVersionV1, 10)
		p = append(p, `,"aud":`...)
		p = appendJSONSafeString(p, cfg.Audience)
		p = append(p, `,"m":`...)
		p = appendJSONSafeString(p, WatermarkCapabilityMethod)
		p = append(p, `,"mid":`...)
		prefix = p
	}
	kid := cfg.staticKIDPrefix
	if len(kid) == 0 {
		k := kidStack[:0]
		k = append(k, `,"kid":`...)
		k = appendJSONSafeString(k, cfg.ActiveKID)
		k = append(k, `,"jti":"`...)
		kid = k
	}
	return prefix, kid
}

// IssueWatermarkCapability constructs and cryptographically signs an opaque TrustMark capability token.
// Every emission produces a fresh JTI and a fresh Ed25519/HMAC signature (zero caching or reuse).
func IssueWatermarkCapability(cfg *WatermarkSignerConfig, in WatermarkCapabilityInput) (string, error) {
	sigRawLen, ttl, err := validateWatermarkSignerConfig(cfg)
	if err != nil {
		return "", err
	}
	bootID, err := getWatermarkBootID()
	if err != nil {
		return "", numan_error.NewInternal(err)
	}
	var jtiRaw [watermarkJTIRandomBytes]byte
	if _, err := rand.Read(jtiRaw[:]); err != nil {
		return "", numan_error.NewInternal(err)
	}
	var prefixStack [96]byte
	var kidStack [64]byte
	staticPrefix, staticKID := resolveStaticFragments(cfg, &prefixStack, &kidStack)
	seq := watermarkJTISeq.Add(1)
	nowSec := domain.TimeToSeconds(domain.NowTime())
	return issueWatermarkCapabilityWithPrefix("", cfg, staticPrefix, staticKID, sigRawLen, ttl, nowSec, bootID, seq, in, jtiRaw[:], nil)
}

// IssueWatermarkCapabilityURL constructs and signs `<baseURL>/process?cap=<opaque_capability>`
// using pure Go standard stack buffers with zero unsafe conversions and zero caching/reuse.
func IssueWatermarkCapabilityURL(baseURL string, cfg *WatermarkSignerConfig, in WatermarkCapabilityInput) (string, error) {
	sigRawLen, ttl, err := validateWatermarkSignerConfig(cfg)
	if err != nil {
		return "", err
	}
	bootID, err := getWatermarkBootID()
	if err != nil {
		return "", numan_error.NewInternal(err)
	}
	var jtiRaw [watermarkJTIRandomBytes]byte
	if _, err := rand.Read(jtiRaw[:]); err != nil {
		return "", numan_error.NewInternal(err)
	}
	var prefixStack [96]byte
	var kidStack [64]byte
	staticPrefix, staticKID := resolveStaticFragments(cfg, &prefixStack, &kidStack)
	seq := watermarkJTISeq.Add(1)
	nowSec := domain.TimeToSeconds(domain.NowTime())
	return issueWatermarkCapabilityWithPrefix(formatWatermarkURLPrefix(baseURL), cfg, staticPrefix, staticKID, sigRawLen, ttl, nowSec, bootID, seq, in, jtiRaw[:], nil)
}

type watermarkSignChunk struct {
	urlPrefix    string
	cfg          *WatermarkSignerConfig
	staticPrefix []byte
	staticKID    []byte
	sigRawLen    int
	ttl          int64
	nowSec       int64
	bootID       [8]byte
	baseSeq      uint64
	inputs       []WatermarkCapabilityInput
	jtiBuf       []byte
	out          []string
	errs         []error
	lo           int
	hi           int
	wg           *sync.WaitGroup
}

func getWatermarkWorkerPool() chan watermarkSignChunk {
	watermarkPoolOnce.Do(func() {
		workers := runtime.GOMAXPROCS(0) - 1
		if workers < 1 {
			workers = 1
		}
		ch := make(chan watermarkSignChunk, workers*8)
		for w := 0; w < workers; w++ {
			go func() {
				sc := watermarkScratchPool.Get().(*watermarkScratch)
				for job := range ch {
					for i := job.lo; i < job.hi; i++ {
						off := i * watermarkJTIRandomBytes
						job.out[i], job.errs[i] = issueWatermarkCapabilityWithScratch(
							job.urlPrefix, job.cfg, job.staticPrefix, job.staticKID,
							job.sigRawLen, job.ttl, job.nowSec, job.bootID,
							job.baseSeq+uint64(i), job.inputs[i],
							job.jtiBuf[off:off+watermarkJTIRandomBytes], nil, sc,
						)
					}
					job.wg.Done()
				}
			}()
		}
		watermarkPoolCh = ch
	})
	return watermarkPoolCh
}

func issueWatermarkBatchInternal(urlPrefix string, cfg *WatermarkSignerConfig, inputs []WatermarkCapabilityInput) ([]string, []error) {
	n := len(inputs)
	if n == 0 {
		return nil, nil
	}
	out := make([]string, n)
	errs := make([]error, n)

	sigRawLen, ttl, err := validateWatermarkSignerConfig(cfg)
	if err != nil {
		for i := range errs {
			errs[i] = err
		}
		return out, errs
	}
	bootID, err := getWatermarkBootID()
	if err != nil {
		wrapped := numan_error.NewInternal(err)
		for i := range errs {
			errs[i] = wrapped
		}
		return out, errs
	}

	// Single CSPRNG call for all independent 96-bit random JTI components in the batch.
	var jtiStack [watermarkJTIRandomBytes * 64]byte
	var jtiBuf []byte
	if n <= 64 {
		jtiBuf = jtiStack[:n*watermarkJTIRandomBytes]
	} else {
		jtiBuf = make([]byte, n*watermarkJTIRandomBytes)
	}
	if _, err := rand.Read(jtiBuf); err != nil {
		wrapped := numan_error.NewInternal(err)
		for i := range errs {
			errs[i] = wrapped
		}
		return out, errs
	}

	var prefixStack [96]byte
	var kidStack [64]byte
	staticPrefix, staticKID := resolveStaticFragments(cfg, &prefixStack, &kidStack)

	// Reserve a contiguous block of n unique sequence numbers in 1 atomic operation.
	endSeq := watermarkJTISeq.Add(uint64(n))
	baseSeq := endSeq - uint64(n) + 1
	nowSec := domain.TimeToSeconds(domain.NowTime())

	// Parallelize CPU-bound Ed25519 signing for batches >= 8 across available cores.
	// Uses a bounded persistent Go worker pool (proven faster and fewer allocs by benchmarks)
	// with caller participation on chunk 0 and non-blocking inline fallback if the pool is saturated.
	if n >= 8 && cfg.Algorithm == "ed25519" {
		workers := runtime.GOMAXPROCS(0)
		maxUseful := (n + 3) / 4
		if workers > maxUseful {
			workers = maxUseful
		}
		if workers > 1 {
			poolCh := getWatermarkWorkerPool()
			chunkSize := (n + workers - 1) / workers
			var wg sync.WaitGroup
			var inlineRanges [16][2]int
			inlineCount := 0

			for w := 1; w < workers; w++ {
				start := w * chunkSize
				if start >= n {
					break
				}
				end := start + chunkSize
				if end > n {
					end = n
				}
				job := watermarkSignChunk{
					urlPrefix:    urlPrefix,
					cfg:          cfg,
					staticPrefix: staticPrefix,
					staticKID:    staticKID,
					sigRawLen:    sigRawLen,
					ttl:          ttl,
					nowSec:       nowSec,
					bootID:       bootID,
					baseSeq:      baseSeq,
					inputs:       inputs,
					jtiBuf:       jtiBuf,
					out:          out,
					errs:         errs,
					lo:           start,
					hi:           end,
					wg:           &wg,
				}
				wg.Add(1)
				select {
				case poolCh <- job:
				default:
					wg.Done()
					if inlineCount < len(inlineRanges) {
						inlineRanges[inlineCount] = [2]int{start, end}
						inlineCount++
					} else {
						sc := watermarkScratchPool.Get().(*watermarkScratch)
						for i := start; i < end; i++ {
							off := i * watermarkJTIRandomBytes
							out[i], errs[i] = issueWatermarkCapabilityWithScratch(
								urlPrefix, cfg, staticPrefix, staticKID, sigRawLen, ttl, nowSec,
								bootID, baseSeq+uint64(i), inputs[i], jtiBuf[off:off+watermarkJTIRandomBytes], nil, sc,
							)
						}
						if cap(sc.jsonBuf) <= 4096 && cap(sc.b64Buf) <= 4096 {
							watermarkScratchPool.Put(sc)
						}
					}
				}
			}

			// Caller participates on chunk 0 (plus any non-dispatched overflow chunks)
			firstEnd := chunkSize
			if firstEnd > n {
				firstEnd = n
			}
			sc := watermarkScratchPool.Get().(*watermarkScratch)
			for i := 0; i < firstEnd; i++ {
				off := i * watermarkJTIRandomBytes
				out[i], errs[i] = issueWatermarkCapabilityWithScratch(
					urlPrefix, cfg, staticPrefix, staticKID, sigRawLen, ttl, nowSec,
					bootID, baseSeq+uint64(i), inputs[i], jtiBuf[off:off+watermarkJTIRandomBytes], nil, sc,
				)
			}
			for r := 0; r < inlineCount; r++ {
				for i := inlineRanges[r][0]; i < inlineRanges[r][1]; i++ {
					off := i * watermarkJTIRandomBytes
					out[i], errs[i] = issueWatermarkCapabilityWithScratch(
						urlPrefix, cfg, staticPrefix, staticKID, sigRawLen, ttl, nowSec,
						bootID, baseSeq+uint64(i), inputs[i], jtiBuf[off:off+watermarkJTIRandomBytes], nil, sc,
					)
				}
			}
			if cap(sc.jsonBuf) <= 4096 && cap(sc.b64Buf) <= 4096 {
				watermarkScratchPool.Put(sc)
			}
			wg.Wait()
			return out, errs
		}
	}

	var reusableHMAC hash.Hash
	if cfg.Algorithm == "hmac-sha256" {
		reusableHMAC = hmac.New(sha256.New, cfg.HMACSecret)
	}
	sc := watermarkScratchPool.Get().(*watermarkScratch)
	for i := 0; i < n; i++ {
		off := i * watermarkJTIRandomBytes
		out[i], errs[i] = issueWatermarkCapabilityWithScratch(
			urlPrefix, cfg, staticPrefix, staticKID, sigRawLen, ttl, nowSec,
			bootID, baseSeq+uint64(i), inputs[i], jtiBuf[off:off+watermarkJTIRandomBytes], reusableHMAC, sc,
		)
	}
	if cap(sc.jsonBuf) <= 4096 && cap(sc.b64Buf) <= 4096 {
		watermarkScratchPool.Put(sc)
	}
	return out, errs
}

// IssueWatermarkCapabilitiesBatch constructs and signs a batch of opaque TrustMark capability tokens
// using a single batched crypto/rand.Read call, contiguous atomic JTI sequence block, and parallel Ed25519 signing.
func IssueWatermarkCapabilitiesBatch(cfg *WatermarkSignerConfig, inputs []WatermarkCapabilityInput) ([]string, []error) {
	return issueWatermarkBatchInternal("", cfg, inputs)
}

// IssueWatermarkCapabilityURLsBatch constructs and signs a batch of full capability URLs
// (`<baseURL>/process?cap=<opaque_capability>`) with zero unsafe and zero caching/reuse.
func IssueWatermarkCapabilityURLsBatch(baseURL string, cfg *WatermarkSignerConfig, inputs []WatermarkCapabilityInput) ([]string, []error) {
	return issueWatermarkBatchInternal(formatWatermarkURLPrefix(baseURL), cfg, inputs)
}

// BuildWatermarkCapabilityURL formats `<baseURL>/process?cap=<opaque_capability>`.
func BuildWatermarkCapabilityURL(baseURL string, capToken string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	return trimmed + "/process?cap=" + capToken
}
