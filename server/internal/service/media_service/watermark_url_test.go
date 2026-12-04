package media_service

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/watermark_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGenerateWatermarkedURL_OpaqueEd25519CapabilityFormat(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	t.Setenv("WATERMARK_API_URL", "https://api.numan.app/ ")
	t.Setenv("WATERMARK_CAPABILITY_ALG", "ed25519")
	t.Setenv("WATERMARK_CAPABILITY_SIGNING_PRIVATE_KEY", base64.StdEncoding.EncodeToString(priv))
	t.Setenv("WATERMARK_CAPABILITY_ACTIVE_KEY_ID", "wm-test-v1")

	rawURL, err := generateWatermarkedURL(
		1001,
		"users/1/media/photo.avif",
		"v1:1700000000000",
		1,
		watermark_models.ContextTypePost,
		42,
		99,
	)
	require.NoError(t, err)

	assert.True(t, strings.HasPrefix(rawURL, "https://api.numan.app/process?cap="), "unexpected URL: %s", rawURL)
	assert.NotContains(t, rawURL, "//process")
	// Must NOT expose raw query parameters in URL.
	assert.NotContains(t, rawURL, "key=")
	assert.NotContains(t, rawURL, "author=")
	assert.NotContains(t, rawURL, "reader=")

	parsed, err := url.Parse(rawURL)
	require.NoError(t, err)
	capToken := parsed.Query().Get("cap")
	require.NotEmpty(t, capToken)

	parts := strings.Split(capToken, ".")
	require.Len(t, parts, 2)
	sig, err := base64.RawURLEncoding.DecodeString(parts[1])
	require.NoError(t, err)
	assert.True(t, ed25519.Verify(pub, []byte(parts[0]), sig))

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	require.NoError(t, err)
	var claims security.WatermarkCapabilityClaims
	require.NoError(t, json.Unmarshal(payloadBytes, &claims))
	assert.Equal(t, int64(1001), claims.MediaID)
	assert.Equal(t, "users/1/media/photo.avif", claims.ObjectKey)
	assert.Equal(t, int64(99), claims.RecipientID)
	assert.Equal(t, watermark_models.ContextTypePost, claims.ContextType)
	assert.Equal(t, int64(42), claims.ContextID)
}
