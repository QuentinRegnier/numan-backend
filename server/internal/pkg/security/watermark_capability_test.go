package security

import (
	"crypto/ed25519"
	"crypto/rand"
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
