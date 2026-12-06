package auth

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/serverless/watermark/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func signEd25519Token(t *testing.T, priv ed25519.PrivateKey, claims CapabilityClaims) string {
	t.Helper()
	raw, err := json.Marshal(claims)
	require.NoError(t, err)
	payloadB64 := base64.RawURLEncoding.EncodeToString(raw)
	sig := ed25519.Sign(priv, []byte(payloadB64))
	return payloadB64 + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func signHMACToken(t *testing.T, secret string, claims CapabilityClaims) string {
	t.Helper()
	raw, err := json.Marshal(claims)
	require.NoError(t, err)
	payloadB64 := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(payloadB64))
	return payloadB64 + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func baseClaims(now time.Time, kid string) CapabilityClaims {
	return CapabilityClaims{
		Version:     CapabilityVersionV1,
		Audience:    config.DefaultCapabilityAudience,
		Method:      http.MethodGet,
		MediaID:     1001,
		ObjectKey:   "users/42/media/photo.avif",
		ObjectETag:  "v1:1700000000000",
		AuthorID:    42,
		RecipientID: 99,
		ContextType: ContextTypePost,
		ContextID:   500,
		IssuedAt:    now.Unix(),
		ExpiresAt:   now.Unix() + 300,
		KeyID:       kid,
		JTI:         "nonce-1234567890",
	}
}

func TestVerifier_Ed25519_ValidAndKeyRotation(t *testing.T) {
	pub1, priv1, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	pub2, priv2, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	v, err := NewEd25519Verifier(map[string]string{
		"kid-1": base64.StdEncoding.EncodeToString(pub1),
		"kid-2": base64.RawURLEncoding.EncodeToString(pub2),
	}, config.DefaultCapabilityAudience, 3600, 60)
	require.NoError(t, err)

	now := time.Unix(1760000000, 0).UTC()

	tok1 := signEd25519Token(t, priv1, baseClaims(now, "kid-1"))
	claims1, vErr := v.Verify(tok1, http.MethodGet, now.Add(10*time.Second))
	require.Nil(t, vErr)
	assert.Equal(t, int64(1001), claims1.MediaID)
	assert.Equal(t, int64(99), claims1.RecipientID)

	tok2 := signEd25519Token(t, priv2, baseClaims(now, "kid-2"))
	claims2, vErr := v.Verify(tok2, http.MethodGet, now.Add(10*time.Second))
	require.Nil(t, vErr)
	assert.Equal(t, "kid-2", claims2.KeyID)
}

func TestVerifier_RejectsInvalidExpiredAlteredWrongAudienceWrongMethod(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	v, err := NewEd25519Verifier(map[string]string{
		"kid-1": base64.StdEncoding.EncodeToString(pub),
	}, config.DefaultCapabilityAudience, 3600, 60)
	require.NoError(t, err)

	now := time.Unix(1760000000, 0).UTC()

	// 1. Missing token -> 401
	_, vErr := v.Verify("", http.MethodGet, now)
	require.NotNil(t, vErr)
	assert.Equal(t, http.StatusUnauthorized, vErr.HTTPStatus)

	// 2. Wrong HTTP method -> 405
	validTok := signEd25519Token(t, priv, baseClaims(now, "kid-1"))
	_, vErr = v.Verify(validTok, http.MethodPost, now)
	require.NotNil(t, vErr)
	assert.Equal(t, http.StatusMethodNotAllowed, vErr.HTTPStatus)

	// 3. Altered signature -> 401
	altered := validTok[:len(validTok)-2] + "AA"
	_, vErr = v.Verify(altered, http.MethodGet, now)
	require.NotNil(t, vErr)
	assert.Equal(t, http.StatusUnauthorized, vErr.HTTPStatus)

	// 4. Expired -> 410 Gone
	expiredClaims := baseClaims(now.Add(-400*time.Second), "kid-1")
	expiredTok := signEd25519Token(t, priv, expiredClaims)
	_, vErr = v.Verify(expiredTok, http.MethodGet, now)
	require.NotNil(t, vErr)
	assert.Equal(t, http.StatusGone, vErr.HTTPStatus)

	// 5. Future-dated iat -> 403
	futureClaims := baseClaims(now.Add(120*time.Second), "kid-1")
	_, vErr = v.Verify(signEd25519Token(t, priv, futureClaims), http.MethodGet, now)
	require.NotNil(t, vErr)
	assert.Equal(t, http.StatusForbidden, vErr.HTTPStatus)

	// 6. Wrong audience -> 403
	badAud := baseClaims(now, "kid-1")
	badAud.Audience = "wrong-service"
	_, vErr = v.Verify(signEd25519Token(t, priv, badAud), http.MethodGet, now)
	require.NotNil(t, vErr)
	assert.Equal(t, http.StatusForbidden, vErr.HTTPStatus)

	// 7. Wrong method claim -> 403
	badMethod := baseClaims(now, "kid-1")
	badMethod.Method = http.MethodPost
	_, vErr = v.Verify(signEd25519Token(t, priv, badMethod), http.MethodGet, now)
	require.NotNil(t, vErr)
	assert.Equal(t, http.StatusForbidden, vErr.HTTPStatus)

	// 8. Path traversal object key -> 403
	badKey := baseClaims(now, "kid-1")
	badKey.ObjectKey = "../secrets/private.avif"
	_, vErr = v.Verify(signEd25519Token(t, priv, badKey), http.MethodGet, now)
	require.NotNil(t, vErr)
	assert.Equal(t, http.StatusForbidden, vErr.HTTPStatus)

	// 9. WatermarkID exceeding 61-bit ceiling -> 403
	badWID := baseClaims(now, "kid-1")
	badWID.WatermarkID = MaxWatermarkID61Bit + 1
	_, vErr = v.Verify(signEd25519Token(t, priv, badWID), http.MethodGet, now)
	require.NotNil(t, vErr)
	assert.Equal(t, http.StatusForbidden, vErr.HTTPStatus)

	// Never 502 for any auth failure
	assert.NotEqual(t, http.StatusBadGateway, vErr.HTTPStatus)
}

func TestVerifier_HMACFallback(t *testing.T) {
	secret := "dedicated-hmac-secret-at-least-32-chars!!"
	v, err := NewHMACVerifier(map[string]string{"hk-1": secret}, config.DefaultCapabilityAudience, 3600, 60)
	require.NoError(t, err)

	now := time.Unix(1760000000, 0).UTC()
	tok := signHMACToken(t, secret, baseClaims(now, "hk-1"))
	claims, vErr := v.Verify(tok, http.MethodGet, now)
	require.Nil(t, vErr)
	assert.Equal(t, int64(42), claims.AuthorID)

	badTok := signHMACToken(t, "wrong-secret-at-least-32-chars-long!!", baseClaims(now, "hk-1"))
	_, vErr = v.Verify(badTok, http.MethodGet, now)
	require.NotNil(t, vErr)
	assert.Equal(t, http.StatusUnauthorized, vErr.HTTPStatus)
}
