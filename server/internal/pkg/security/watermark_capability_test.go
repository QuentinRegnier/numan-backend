package security

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIssueWatermarkCapability_Ed25519AsymmetricVerification(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	t.Setenv("WATERMARK_CAPABILITY_ALG", "ed25519")
	t.Setenv("WATERMARK_CAPABILITY_SIGNING_PRIVATE_KEY", base64.StdEncoding.EncodeToString(priv))
	t.Setenv("WATERMARK_CAPABILITY_ACTIVE_KEY_ID", "wm-ed25519-2026")
	t.Setenv("WATERMARK_CAPABILITY_TTL_SECONDS", "300")

	cfg, err := LoadWatermarkSignerConfigFromEnv()
	require.NoError(t, err)

	capTok, err := IssueWatermarkCapability(cfg, WatermarkCapabilityInput{
		MediaID:            101,
		ObjectKey:          "users/42/media/photo.avif",
		ObjectVersionOrTag: "v1:1700000000000",
		AuthorID:           42,
		RecipientID:        99,
		ContextType:        1,
		ContextID:          500,
	})
	require.NoError(t, err)

	parts := strings.Split(capTok, ".")
	require.Len(t, parts, 2)

	sig, err := base64.RawURLEncoding.DecodeString(parts[1])
	require.NoError(t, err)
	assert.True(t, ed25519.Verify(pub, []byte(parts[0]), sig), "Ed25519 public key must verify capability")

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	require.NoError(t, err)
	var claims WatermarkCapabilityClaims
	require.NoError(t, json.Unmarshal(payloadBytes, &claims))

	assert.Equal(t, 1, claims.Version)
	assert.Equal(t, WatermarkCapabilityAudience, claims.Audience)
	assert.Equal(t, "GET", claims.Method)
	assert.Equal(t, int64(101), claims.MediaID)
	assert.Equal(t, "users/42/media/photo.avif", claims.ObjectKey)
	assert.Equal(t, "v1:1700000000000", claims.ObjectETag)
	assert.Equal(t, int64(42), claims.AuthorID)
	assert.Equal(t, int64(99), claims.RecipientID)
	assert.Equal(t, int16(1), claims.ContextType)
	assert.Equal(t, int64(500), claims.ContextID)
	assert.Equal(t, "wm-ed25519-2026", claims.KeyID)
	assert.NotEmpty(t, claims.JTI)
	assert.Equal(t, claims.IssuedAt+300, claims.ExpiresAt)
}

func TestLoadWatermarkSignerConfig_HMACDoesNotFallbackToJWTSecret(t *testing.T) {
	t.Setenv("JWT_SECRET", "super-secret-jwt-should-never-be-reused")
	t.Setenv("HMAC_SECRET", "super-secret-hmac-should-never-be-reused")
	t.Setenv("WATERMARK_CAPABILITY_ALG", "hmac-sha256")
	t.Setenv("WATERMARK_CAPABILITY_HMAC_SECRET", "")
	t.Setenv("WATERMARK_CAPABILITY_HMAC_KEYS", "")

	_, err := LoadWatermarkSignerConfigFromEnv()
	assert.Error(t, err, "must never fall back to JWT_SECRET or client HMAC_SECRET")
}

func TestIssueWatermarkCapabilityURL(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	cfg := &WatermarkSignerConfig{
		Algorithm:  "ed25519",
		Audience:   WatermarkCapabilityAudience,
		ActiveKID:  "wm-url-kid",
		Ed25519Key: priv,
		TTLSeconds: 300,
	}

	rawURL, err := IssueWatermarkCapabilityURL("https://wm.numan.test///", cfg, WatermarkCapabilityInput{
		MediaID:            777,
		ObjectKey:          "/avatars/777.avif",
		ObjectVersionOrTag: "v1:1700000000000",
		AuthorID:           10,
		RecipientID:        20,
		ContextType:        0,
		ContextID:          0,
	})
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(rawURL, "https://wm.numan.test/process?cap="))

	capTok := strings.TrimPrefix(rawURL, "https://wm.numan.test/process?cap=")
	parts := strings.Split(capTok, ".")
	require.Len(t, parts, 2)

	sig, err := base64.RawURLEncoding.DecodeString(parts[1])
	require.NoError(t, err)
	assert.True(t, ed25519.Verify(pub, []byte(parts[0]), sig))

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	require.NoError(t, err)
	var claims WatermarkCapabilityClaims
	require.NoError(t, json.Unmarshal(payloadBytes, &claims))
	assert.Equal(t, int64(777), claims.MediaID)
	assert.Equal(t, "avatars/777.avif", claims.ObjectKey)
	assert.Equal(t, int64(10), claims.AuthorID)
	assert.Equal(t, int64(20), claims.RecipientID)
}

func TestIssueWatermarkCapabilitiesBatch_Ed25519ParallelAndUniqueJTI(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	cfg := &WatermarkSignerConfig{
		Algorithm:  "ed25519",
		Audience:   WatermarkCapabilityAudience,
		ActiveKID:  "wm-batch-kid",
		Ed25519Key: priv,
		TTLSeconds: 300,
	}

	const count = 24
	inputs := make([]WatermarkCapabilityInput, count)
	for i := 0; i < count; i++ {
		inputs[i] = WatermarkCapabilityInput{
			MediaID:            int64(5000 + i),
			ObjectKey:          "avatars/user.avif",
			ObjectVersionOrTag: "v1:1700000000000",
			AuthorID:           int64(2000 + i),
			RecipientID:        1001,
			ContextType:        0,
			ContextID:          0,
		}
	}
	// Inject one invalid entry to ensure per-item error isolation
	inputs[11].MediaID = 0

	tokens, errs := IssueWatermarkCapabilitiesBatch(cfg, inputs)
	require.Len(t, tokens, count)
	require.Len(t, errs, count)

	seenJTIs := make(map[string]struct{}, count)
	for i := 0; i < count; i++ {
		if i == 11 {
			assert.Error(t, errs[i])
			assert.Empty(t, tokens[i])
			continue
		}
		require.NoError(t, errs[i])
		parts := strings.Split(tokens[i], ".")
		require.Len(t, parts, 2)
		sig, err := base64.RawURLEncoding.DecodeString(parts[1])
		require.NoError(t, err)
		assert.True(t, ed25519.Verify(pub, []byte(parts[0]), sig))

		payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
		require.NoError(t, err)
		var claims WatermarkCapabilityClaims
		require.NoError(t, json.Unmarshal(payloadBytes, &claims))
		assert.Equal(t, int64(5000+i), claims.MediaID)
		assert.Equal(t, int64(2000+i), claims.AuthorID)
		assert.NotEmpty(t, claims.JTI)
		_, dup := seenJTIs[claims.JTI]
		assert.False(t, dup, "batch JTIs must be unique")
		seenJTIs[claims.JTI] = struct{}{}
	}
}

func TestIssueWatermarkCapabilityURLsBatch_HMAC(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	cfg := &WatermarkSignerConfig{
		Algorithm:  "hmac-sha256",
		Audience:   WatermarkCapabilityAudience,
		ActiveKID:  "wm-hmac-kid",
		HMACSecret: secret,
		TTLSeconds: 180,
	}

	inputs := make([]WatermarkCapabilityInput, 12)
	for i := range inputs {
		inputs[i] = WatermarkCapabilityInput{
			MediaID:            int64(8000 + i),
			ObjectKey:          "avatars/a.avif",
			ObjectVersionOrTag: "v1:42",
			AuthorID:           int64(100 + i),
			RecipientID:        999,
		}
	}

	urls, errs := IssueWatermarkCapabilityURLsBatch("https://cdn.numan.test/", cfg, inputs)
	require.Len(t, urls, len(inputs))
	require.Len(t, errs, len(inputs))

	for i := range inputs {
		require.NoError(t, errs[i])
		require.True(t, strings.HasPrefix(urls[i], "https://cdn.numan.test/process?cap="))
		capTok := strings.TrimPrefix(urls[i], "https://cdn.numan.test/process?cap=")
		parts := strings.Split(capTok, ".")
		require.Len(t, parts, 2)

		mac := hmac.New(sha256.New, secret)
		mac.Write([]byte(parts[0]))
		expectedSig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
		assert.Equal(t, expectedSig, parts[1])
	}
}

func TestIssueWatermarkCapability_ConcurrentUniqueJTIAndFreshSignatures(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	cfg := &WatermarkSignerConfig{
		Algorithm:  "ed25519",
		Audience:   WatermarkCapabilityAudience,
		ActiveKID:  "wm-conc-kid",
		Ed25519Key: priv,
		TTLSeconds: 300,
	}
	cfg.PreparePrecomputedFragments()

	const goroutines = 8
	const perGoroutine = 128
	const total = goroutines * perGoroutine

	identicalInput := WatermarkCapabilityInput{
		MediaID:            4242,
		ObjectKey:          "avatars/same.avif",
		ObjectVersionOrTag: "v1:100",
		AuthorID:           10,
		RecipientID:        20,
	}

	results := make([]string, total)
	errs := make([]error, total)
	done := make(chan struct{}, goroutines)
	for g := 0; g < goroutines; g++ {
		go func(worker int) {
			defer func() { done <- struct{}{} }()
			base := worker * perGoroutine
			for i := 0; i < perGoroutine; i++ {
				results[base+i], errs[base+i] = IssueWatermarkCapabilityURL("https://wm.numan.test", cfg, identicalInput)
			}
		}(g)
	}
	for g := 0; g < goroutines; g++ {
		<-done
	}

	seenJTIs := make(map[string]struct{}, total)
	seenSigs := make(map[string]struct{}, total)
	for i := 0; i < total; i++ {
		require.NoError(t, errs[i])
		tok := strings.TrimPrefix(results[i], "https://wm.numan.test/process?cap=")
		parts := strings.Split(tok, ".")
		require.Len(t, parts, 2)

		sigBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
		require.NoError(t, err)
		assert.True(t, ed25519.Verify(pub, []byte(parts[0]), sigBytes))

		payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
		require.NoError(t, err)
		var claims WatermarkCapabilityClaims
		require.NoError(t, json.Unmarshal(payloadBytes, &claims))

		assert.Len(t, claims.JTI, watermarkJTIEncodedBytes, "JTI must be 38 Base64URL chars (28 raw bytes)")
		_, dupJTI := seenJTIs[claims.JTI]
		assert.False(t, dupJTI, "every emission must produce a distinct JTI even for identical input")
		seenJTIs[claims.JTI] = struct{}{}

		_, dupSig := seenSigs[parts[1]]
		assert.False(t, dupSig, "every emission must produce a distinct Ed25519 signature")
		seenSigs[parts[1]] = struct{}{}
	}
}
