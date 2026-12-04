package security

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"database/sql/driver"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	testinfra "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func buildTestAuthData(rpID string, flags byte, signCount uint32) []byte {
	rpHash := sha256.Sum256([]byte(rpID))
	authData := make([]byte, 37)
	copy(authData[:32], rpHash[:])
	authData[32] = flags
	binary.BigEndian.PutUint32(authData[33:37], signCount)
	return authData
}

func buildTestClientDataB64(t *testing.T, opType, challenge, origin string) string {
	t.Helper()
	raw, err := json.Marshal(webAuthnClientData{
		Type:      opType,
		Challenge: challenge,
		Origin:    origin,
	})
	require.NoError(t, err)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func TestPasskey_ChallengeAndRPID(t *testing.T) {
	chal, err := GenerateWebAuthnChallenge()
	require.NoError(t, err)
	raw, err := base64.RawURLEncoding.DecodeString(chal)
	require.NoError(t, err)
	assert.Len(t, raw, 32)

	t.Setenv("NUMAN_RP_ID", "")
	assert.Equal(t, "localhost", GetRPID())

	t.Setenv("NUMAN_RP_ID", "numan.app")
	assert.Equal(t, "numan.app", GetRPID())
}

func TestEncodePublicKeyStorage(t *testing.T) {
	edPub, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	encodedEd, err := EncodePublicKeyStorage(edPub)
	require.NoError(t, err)
	assert.Equal(t, byte(2), encodedEd[0])
	assert.Equal(t, []byte(edPub), encodedEd[1:])

	raw64 := make([]byte, 64)
	encodedP256From64, err := EncodePublicKeyStorage(raw64)
	require.NoError(t, err)
	assert.Equal(t, byte(1), encodedP256From64[0])
	assert.Len(t, encodedP256From64, 65)

	raw65 := append([]byte{0x04}, raw64...)
	encodedP256From65, err := EncodePublicKeyStorage(raw65)
	require.NoError(t, err)
	assert.Equal(t, encodedP256From64, encodedP256From65)

	_, err = EncodePublicKeyStorage([]byte{1, 2, 3})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "format de clé publique Passkey non supporté")
}

func TestPasskey_RegistrationAndAssertion_Ed25519(t *testing.T) {
	t.Setenv("NUMAN_RP_ID", "numan.app")

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	challenge, err := GenerateWebAuthnChallenge()
	require.NoError(t, err)

	regClientDataB64 := buildTestClientDataB64(t, "webauthn.create", challenge, "https://numan.app")
	regAuthData := buildTestAuthData("numan.app", flagUserPresent|flagUserVerified, 1)
	regAuthDataB64 := base64.RawURLEncoding.EncodeToString(regAuthData)
	pubKeyB64 := base64.RawURLEncoding.EncodeToString(pub)

	storedKey, signCount, err := VerifyPasskeyRegistration(challenge, regClientDataB64, regAuthDataB64, pubKeyB64)
	require.NoError(t, err)
	assert.Equal(t, int64(1), signCount)
	assert.Equal(t, byte(2), storedKey[0])

	// Valid assertion with incremented signCount
	assertClientDataB64 := buildTestClientDataB64(t, "webauthn.get", challenge, "https://numan.app")
	assertClientDataRaw, err := base64.RawURLEncoding.DecodeString(assertClientDataB64)
	require.NoError(t, err)
	assertAuthData := buildTestAuthData("numan.app", flagUserPresent|flagUserVerified, 2)
	assertAuthDataB64 := base64.RawURLEncoding.EncodeToString(assertAuthData)

	cdHash := sha256.Sum256(assertClientDataRaw)
	payload := append(append([]byte{}, assertAuthData...), cdHash[:]...)
	sig := ed25519.Sign(priv, payload)
	sigB64 := base64.RawURLEncoding.EncodeToString(sig)

	newCount, isCloned, err := VerifyPasskeyAssertion(challenge, storedKey, signCount, assertClientDataB64, assertAuthDataB64, sigB64)
	require.NoError(t, err)
	assert.False(t, isCloned)
	assert.Equal(t, int64(2), newCount)

	// Cloned counter detection (incomingCount <= storedSignCount)
	clonedCount, isCloned, err := VerifyPasskeyAssertion(challenge, storedKey, 2, assertClientDataB64, assertAuthDataB64, sigB64)
	require.Error(t, err)
	assert.True(t, isCloned)
	assert.Equal(t, int64(2), clonedCount)

	// Invalid signature
	badSig := make([]byte, len(sig))
	copy(badSig, sig)
	badSig[0] ^= 0xff
	_, isCloned, err = VerifyPasskeyAssertion(challenge, storedKey, 1, assertClientDataB64, assertAuthDataB64, base64.RawURLEncoding.EncodeToString(badSig))
	require.Error(t, err)
	assert.False(t, isCloned)
}

func TestPasskey_RegistrationAndAssertion_ECDSAP256(t *testing.T) {
	t.Setenv("NUMAN_RP_ID", "localhost")

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	rawPub, err := priv.PublicKey.Bytes()
	require.NoError(t, err)

	challenge := "p256-challenge-xyz"
	regClientDataB64 := buildTestClientDataB64(t, "webauthn.create", challenge, "http://localhost")
	regAuthDataB64 := base64.RawURLEncoding.EncodeToString(buildTestAuthData("localhost", flagUserPresent|flagUserVerified, 0))
	storedKey, signCount, err := VerifyPasskeyRegistration(challenge, regClientDataB64, regAuthDataB64, base64.RawURLEncoding.EncodeToString(rawPub))
	require.NoError(t, err)
	assert.Equal(t, int64(0), signCount)
	assert.Equal(t, byte(1), storedKey[0])

	assertClientDataB64 := buildTestClientDataB64(t, "webauthn.get", challenge, "http://localhost")
	assertClientDataRaw, err := base64.RawURLEncoding.DecodeString(assertClientDataB64)
	require.NoError(t, err)
	assertAuthData := buildTestAuthData("localhost", flagUserPresent|flagUserVerified, 1)
	assertAuthDataB64 := base64.RawURLEncoding.EncodeToString(assertAuthData)

	cdHash := sha256.Sum256(assertClientDataRaw)
	payload := append(append([]byte{}, assertAuthData...), cdHash[:]...)
	digest := sha256.Sum256(payload)
	sig, err := ecdsa.SignASN1(rand.Reader, priv, digest[:])
	require.NoError(t, err)

	newCount, isCloned, err := VerifyPasskeyAssertion(challenge, storedKey, signCount, assertClientDataB64, assertAuthDataB64, base64.RawURLEncoding.EncodeToString(sig))
	require.NoError(t, err)
	assert.False(t, isCloned)
	assert.Equal(t, int64(1), newCount)
}

func TestPasskey_ErrorCases(t *testing.T) {
	t.Setenv("NUMAN_RP_ID", "numan.app")
	validChal := "expected-chal"
	validClientData := buildTestClientDataB64(t, "webauthn.create", validChal, "https://numan.app")
	validAuthData := base64.RawURLEncoding.EncodeToString(buildTestAuthData("numan.app", flagUserPresent|flagUserVerified, 1))
	edPub, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	validPubB64 := base64.RawURLEncoding.EncodeToString(edPub)

	t.Run("registration rejects malformed inputs", func(t *testing.T) {
		_, _, err := VerifyPasskeyRegistration(validChal, "!!!invalid-b64", validAuthData, validPubB64)
		require.Error(t, err)

		_, _, err = VerifyPasskeyRegistration(validChal, base64.RawURLEncoding.EncodeToString([]byte("{bad-json")), validAuthData, validPubB64)
		require.Error(t, err)

		wrongType := buildTestClientDataB64(t, "webauthn.get", validChal, "https://numan.app")
		_, _, err = VerifyPasskeyRegistration(validChal, wrongType, validAuthData, validPubB64)
		require.Error(t, err)

		wrongChal := buildTestClientDataB64(t, "webauthn.create", "other", "https://numan.app")
		_, _, err = VerifyPasskeyRegistration(validChal, wrongChal, validAuthData, validPubB64)
		require.Error(t, err)

		wrongOrigin := buildTestClientDataB64(t, "webauthn.create", validChal, "https://evil.example")
		_, _, err = VerifyPasskeyRegistration(validChal, wrongOrigin, validAuthData, validPubB64)
		require.Error(t, err)

		_, _, err = VerifyPasskeyRegistration(validChal, validClientData, base64.RawURLEncoding.EncodeToString([]byte("short")), validPubB64)
		require.Error(t, err)

		wrongRPAuth := base64.RawURLEncoding.EncodeToString(buildTestAuthData("other.app", flagUserPresent|flagUserVerified, 1))
		_, _, err = VerifyPasskeyRegistration(validChal, validClientData, wrongRPAuth, validPubB64)
		require.Error(t, err)

		missingUVAuth := base64.RawURLEncoding.EncodeToString(buildTestAuthData("numan.app", flagUserPresent, 1))
		_, _, err = VerifyPasskeyRegistration(validChal, validClientData, missingUVAuth, validPubB64)
		require.Error(t, err)

		_, _, err = VerifyPasskeyRegistration(validChal, validClientData, validAuthData, "!!!bad-b64")
		require.Error(t, err)

		_, _, err = VerifyPasskeyRegistration(validChal, validClientData, validAuthData, base64.RawURLEncoding.EncodeToString([]byte("badlen")))
		require.Error(t, err)
	})

	t.Run("assertion rejects malformed key and signature", func(t *testing.T) {
		assertClientData := buildTestClientDataB64(t, "webauthn.get", validChal, "https://numan.app")

		_, _, err := VerifyPasskeyAssertion(validChal, []byte{1}, 0, assertClientData, validAuthData, "AA")
		require.Error(t, err)

		_, _, err = VerifyPasskeyAssertion(validChal, []byte{1, 2, 3}, 0, assertClientData, validAuthData, "AA")
		require.Error(t, err)

		_, _, err = VerifyPasskeyAssertion(validChal, []byte{2, 2, 3}, 0, assertClientData, validAuthData, "AA")
		require.Error(t, err)

		_, _, err = VerifyPasskeyAssertion(validChal, []byte{99, 2, 3}, 0, assertClientData, validAuthData, "AA")
		require.Error(t, err)

		_, _, err = VerifyPasskeyAssertion(validChal, append([]byte{2}, edPub...), 0, assertClientData, validAuthData, "!!!bad-sig")
		require.Error(t, err)
	})
}

func TestResetRatchet(t *testing.T) {
	secret, err := ResetRatchet("master-tok-1", "firebase-dev-1")
	require.NoError(t, err)
	assert.Equal(t, DeriveNextSecret("firebase-dev-1", "master-tok-1", "master-tok-1", "firebase-dev-1"), secret)

	_, err = ResetRatchet("", "firebase-dev-1")
	require.Error(t, err)
	appErr, ok := numan_error.AsAppError(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)

	_, err = ResetRatchet("master-tok-1", "")
	require.Error(t, err)
	appErr, ok = numan_error.AsAppError(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
}

func TestRotateRatchet(t *testing.T) {
	ctx := context.Background()

	t.Run("rotates secret in L1 and enqueues Write-Behind update", func(t *testing.T) {
		srv := testinfra.SetupTestRedis(t)
		nowMs := domain.NowMillis()
		session := auth_models.SessionsPayload{
			ID:                     9001,
			UserID:                 42,
			MasterToken:            "master-secret",
			FirebaseInstallationID: "dev-abc",
			CurrentSecret:          "sec-current",
			LastSecret:             "sec-prev",
			CreatedAt:              nowMs,
			ExpiresAt:              nowMs + 3600000,
		}
		require.NoError(t, cache_service.SetSessionInCache(ctx, session))

		err := RotateRatchet(ctx, 42, "dev-abc", "sec-current", "jwt-token-1")
		require.NoError(t, err)

		updated, err := cache_service.LoadSessionFromCache(ctx, 42, "dev-abc", "")
		require.NoError(t, err)
		expectedNext := DeriveNextSecret("sec-current", "sec-prev", "master-secret", "dev-abc")
		assert.Equal(t, expectedNext, updated.CurrentSecret)
		assert.Equal(t, "sec-current", updated.LastSecret)
		assert.Equal(t, "jwt-token-1", updated.LastJWT)

		events := testinfra.ReadWriteBehindEvents(t, srv)
		require.Len(t, events, 1)
		assert.Equal(t, redis.EntitySession, events[0].Type)
		assert.Equal(t, redis.ActionUpdate, events[0].Action)
	})

	t.Run("rejects revoked session in L1 tombstone", func(t *testing.T) {
		testinfra.SetupTestRedis(t)
		require.NoError(t, redis.SessionBlacklist.SetPrimitive(ctx, "42:dev-revoked", "1"))

		err := RotateRatchet(ctx, 42, "dev-revoked", "any-secret", "jwt")
		require.Error(t, err)

		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeForbidden, appErr.Code)
	})

	t.Run("rejects mismatched client secret with 403", func(t *testing.T) {
		testinfra.SetupTestRedis(t)
		session := auth_models.SessionsPayload{
			ID:                     9002,
			UserID:                 42,
			MasterToken:            "master-secret",
			FirebaseInstallationID: "dev-desync",
			CurrentSecret:          "server-secret",
			LastSecret:             "prev-secret",
		}
		require.NoError(t, cache_service.SetSessionInCache(ctx, session))

		err := RotateRatchet(ctx, 42, "dev-desync", "wrong-secret", "jwt")
		require.Error(t, err)

		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeForbidden, appErr.Code)
	})

	t.Run("returns 404 when session absent across L1, L2, and L3", func(t *testing.T) {
		testinfra.SetupTestRedis(t)
		restoreMongo := testinfra.ResetCollections()
		defer restoreMongo()

		_, cleanupPG := testinfra.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return testinfra.NewMockRows(
				[]string{"id", "user_id", "master_token", "firebase_installation_id", "device_info", "ip_history", "created_at", "expires_at"},
				nil,
			), nil
		}, nil)
		defer cleanupPG()

		err := RotateRatchet(ctx, 42, "missing-dev", "secret", "jwt")
		require.Error(t, err)

		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusNotFound, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeNotFound, appErr.Code)
	})

	t.Run("propagates postgres AppError without double-wrapping", func(t *testing.T) {
		testinfra.SetupTestRedis(t)
		restoreMongo := testinfra.ResetCollections()
		defer restoreMongo()

		_, cleanupPG := testinfra.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New("postgres down")
		}, nil)
		defer cleanupPG()

		err := RotateRatchet(ctx, 42, "pg-err-dev", "secret", "jwt")
		require.Error(t, err)

		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusInternalServerError, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeDatabaseError, appErr.Code)
		// Ensure it was NOT double-wrapped inside another *AppError
		_, innerIsAppErr := numan_error.AsAppError(appErr.Unwrap())
		assert.False(t, innerIsAppErr)
	})
}

func TestHMACUtils(t *testing.T) {
	sts := BuildStringToSign("POST", "/api/v1/test", "1700000000", `{"ok":true}`)
	assert.Equal(t, `POST|/api/v1/test|1700000000|{"ok":true}`, sts)

	sig := GenerateHMAC(sts, "top-secret")
	assert.True(t, CheckHMAC(sts, "top-secret", sig))
	assert.False(t, CheckHMAC(sts, "wrong-secret", sig))

	jsonBody := []byte(`{"hello":"world"}`)
	jsonReq := httptest.NewRequest(http.MethodPost, "/test", bytes.NewReader(jsonBody))
	jsonReq.Header.Set("Content-Type", "application/json")
	assert.Equal(t, string(jsonBody), GetBodyToSign(jsonReq, jsonBody))

	var mpBuf bytes.Buffer
	writer := multipart.NewWriter(&mpBuf)
	require.NoError(t, writer.WriteField("data", `{"caption":"hi"}`))
	require.NoError(t, writer.Close())

	mpReq := httptest.NewRequest(http.MethodPost, "/upload", bytes.NewReader(mpBuf.Bytes()))
	mpReq.Header.Set("Content-Type", writer.FormDataContentType())
	assert.Equal(t, `{"caption":"hi"}`, GetBodyToSign(mpReq, mpBuf.Bytes()))
}

func TestTOTPAndEmailOTP(t *testing.T) {
	t.Setenv("JWT_SECRET", "otp-test-secret")

	secret, err := GenerateTOTPSecret()
	require.NoError(t, err)
	assert.NotEmpty(t, secret)

	uri := BuildTOTPURI("Numan", "alice", secret)
	assert.Contains(t, uri, "otpauth://totp/Numan:alice?")
	assert.Contains(t, uri, "secret="+secret)

	now := time.Unix(1700000000, 0).UTC()
	// Verify valid code matches at current timestamp
	code := computeHOTP(mustDecodeBase32(t, secret), uint64(domain.TimeToSeconds(now)/totpPeriod))
	assert.True(t, VerifyTOTP(secret, code, now))
	assert.False(t, VerifyTOTP(secret, "000000", now.Add(5*time.Minute)))
	assert.False(t, VerifyTOTP("!!!not-base32!!!", code, now))

	rawOTP, hashOTP, err := GenerateEmailOTP()
	require.NoError(t, err)
	assert.Len(t, rawOTP, 6)
	assert.Equal(t, HashEmailOTP(rawOTP), hashOTP)
}

func mustDecodeBase32(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(s)
	require.NoError(t, err)
	return b
}
