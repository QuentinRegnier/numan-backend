package two_factor_handlers_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql/driver"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/two_factor_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type twoFactorLoggingSecrets struct {
	JWT           string
	HMACSig       string
	XSecret       string
	PasswordHash  string
	TOTPSecret    string
	EmailOTPCode  string
	PasskeyCredID string
	DeviceID      string
	DBInternal    string
}

func defaultTwoFactorLoggingSecrets() twoFactorLoggingSecrets {
	return twoFactorLoggingSecrets{
		JWT:           "eyJhbGciOiJIUzI1NiJ9.SENTINEL_JWT_2FA_PAYLOAD.sentinel_sig",
		HMACSig:       "deadbeef_SENTINEL_HMAC_SIG_2FA_99887766",
		XSecret:       "SENTINEL_X_SECRET_2FA_RATCHET_XYZ",
		PasswordHash:  "SENTINEL_PASSWORD_HASH_2FA_BCRYPT_99",
		TOTPSecret:    "SENTINEL2FATOTPSECRETBASE32AAAAA",
		EmailOTPCode:  "739182",
		PasskeyCredID: "SENTINEL_PASSKEY_CRED_ID_XYZ_9911",
		DeviceID:      "SENTINEL_FIREBASE_DEVICE_ID_2FA_987654",
		DBInternal:    "pq: password=SENTINEL_DB_PASS_2FA host=10.0.0.99 dbname=numan",
	}
}

type syncTwoFactorLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncTwoFactorLogBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncTwoFactorLogBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func (s *syncTwoFactorLogBuffer) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf.Reset()
}

func captureTwoFactorTestLogger(t *testing.T) *syncTwoFactorLogBuffer {
	t.Helper()
	sb := &syncTwoFactorLogBuffer{}
	origLog := logger.Log
	origLevel := zerolog.GlobalLevel()
	zerolog.SetGlobalLevel(zerolog.DebugLevel)
	logger.Log = zerolog.New(sb)
	t.Cleanup(func() {
		logger.Log = origLog
		zerolog.SetGlobalLevel(origLevel)
	})
	return sb
}

func buildTwoFactorLoggingRouter(callerID any, hasUser bool, traceID string, secrets twoFactorLoggingSecrets) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(middleware.AccessLogMiddleware())
	r.Use(func(c *gin.Context) {
		if traceID != "" {
			c.Set(numan_log.LogKeyTraceID, traceID)
			c.Request = c.Request.WithContext(numan_log.WithTraceID(c.Request.Context(), traceID))
		}
		c.Set("firebaseInstallationID", secrets.DeviceID)
		c.Set("hmac_secret", secrets.XSecret)
		c.Next()
	})

	// 4 public 2FA verification routes (matching routes.go)
	r.POST("/verify-2fa/email", two_factor_handlers.VerifyTwoFactorEmailHandler)
	r.POST("/verify-2fa/totp", two_factor_handlers.VerifyTwoFactorTOTPHandler)
	r.POST("/verify-2fa/passkey", two_factor_handlers.VerifyTwoFactorPasskeyHandler)
	r.POST("/verify-2fa/email/send", two_factor_handlers.SendTwoFactorEmailCodeHandler)

	// 5 secured 2FA & passkey management routes (matching routes.go)
	secured := r.Group("/")
	secured.Use(func(c *gin.Context) {
		if hasUser && callerID != nil {
			c.Set("userID", callerID)
			if id, ok := callerID.(int64); ok && id > 0 {
				c.Request = c.Request.WithContext(numan_log.WithUserID(c.Request.Context(), id))
			}
		}
		c.Next()
	})
	secured.POST("/auth/2fa/setup", two_factor_handlers.SetupTwoFactorHandler)
	secured.POST("/auth/2fa/confirm", two_factor_handlers.ConfirmTwoFactorSetupHandler)
	secured.POST("/auth/2fa/disable", two_factor_handlers.DisableTwoFactorHandler)
	secured.GET("/auth/passkeys", two_factor_handlers.GetPasskeysHandler)
	secured.DELETE("/auth/passkeys", two_factor_handlers.DeletePasskeyHandler)

	return r
}

func performTwoFactorLoggingRequest(r *gin.Engine, method, path string, body any, secrets twoFactorLoggingSecrets) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		switch v := body.(type) {
		case string:
			buf.WriteString(v)
		case []byte:
			buf.Write(v)
		default:
			_ = json.NewEncoder(&buf).Encode(body)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+secrets.JWT)
	req.Header.Set("X-Signature", secrets.HMACSig)
	req.Header.Set("X-Secret", secrets.XSecret)
	req.Header.Set("X-Timestamp", "1760000000")
	req.Header.Set("X-Device-ID", secrets.DeviceID)
	req.RemoteAddr = "198.51.100.42:54321"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func buildTestPasskeyRegistrationPayload(t *testing.T, credID string, pub ed25519.PublicKey, challenge string, deviceName string) two_factor_models.PasskeyRegistrationResponse {
	t.Helper()
	clientJSON, err := json.Marshal(map[string]string{
		"type":      "webauthn.create",
		"challenge": challenge,
		"origin":    "https://localhost",
	})
	require.NoError(t, err)

	rpHash := sha256.Sum256([]byte("localhost"))
	authData := make([]byte, 37)
	copy(authData[:32], rpHash[:])
	authData[32] = 0x05 // UP | UV
	binary.BigEndian.PutUint32(authData[33:37], 1)

	return two_factor_models.PasskeyRegistrationResponse{
		CredentialID:      credID,
		PublicKeyCOSE:     base64.RawURLEncoding.EncodeToString(pub),
		AuthenticatorData: base64.RawURLEncoding.EncodeToString(authData),
		ClientDataJSON:    base64.RawURLEncoding.EncodeToString(clientJSON),
		Transports:        []string{"internal"},
		DeviceName:        deviceName,
	}
}

func seedTwoFactorUserSettingsL1(t *testing.T, userID int64) {
	t.Helper()
	now := domain.NowMillis()
	require.NoError(t, object_cache_service.SetUserSettings(context.Background(), user_settings_models.UserSettingsPayload{
		ID:     userID + 1000,
		UserID: userID,
		Notifications: user_settings_models.NotificationSettings{
			MasterEmailEnabled: true,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}))
}

func assertTwoFactorNoLogSecretLeaks(t *testing.T, logs string, secrets twoFactorLoggingSecrets, extraSecrets ...string) {
	t.Helper()
	all := []string{
		secrets.JWT,
		secrets.HMACSig,
		secrets.XSecret,
		secrets.PasswordHash,
		secrets.TOTPSecret,
		secrets.EmailOTPCode,
		secrets.DeviceID,
	}
	all = append(all, extraSecrets...)
	for _, secret := range all {
		if secret == "" {
			continue
		}
		assert.NotContains(t, logs, secret, "structured logs must never leak secret %q", secret)
	}
}

func assertTwoFactorNoHTTPBodyLeaks(t *testing.T, respBody string, secrets twoFactorLoggingSecrets, checkJWT, checkTOTP bool, extraSecrets ...string) {
	t.Helper()
	all := []string{
		secrets.HMACSig,
		secrets.XSecret,
		secrets.PasswordHash,
		secrets.EmailOTPCode,
		secrets.DeviceID,
		secrets.DBInternal,
		"SENTINEL_DB_PASS_2FA",
		"10.0.0.99",
	}
	if checkJWT {
		all = append(all, secrets.JWT)
	}
	if checkTOTP {
		all = append(all, secrets.TOTPSecret)
	}
	all = append(all, extraSecrets...)
	for _, secret := range all {
		if secret == "" {
			continue
		}
		assert.NotContains(t, respBody, secret, "HTTP response must never leak secret %q", secret)
	}
	for _, internalLeak := range []string{"strconv.ParseInt", "sql:", "mongo:", "invalid character", "redis client is nil", "pq:"} {
		assert.NotContains(t, respBody, internalLeak, "HTTP response must never leak internal error detail %q", internalLeak)
	}
}

func parseTwoFactorLogEntries(t *testing.T, logs string) []map[string]any {
	t.Helper()
	trimmed := strings.TrimSpace(logs)
	if trimmed == "" {
		return nil
	}
	var entries []map[string]any
	for line := range strings.SplitSeq(trimmed, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry), "invalid JSON log line: %s", line)
		entries = append(entries, entry)
	}
	return entries
}

func TestTwoFactorHandlers_NominalPaths_StructuredLogsAndZeroSecretLeaks(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	t.Setenv("JWT_SECRET", "test-jwt-secret-key-for-2fa-logging")

	logBuf := captureTwoFactorTestLogger(t)
	secrets := defaultTwoFactorLoggingSecrets()

	t.Run("POST /auth/2fa/setup (Email, TOTP, Passkey) 200 OK logs trace_id and user_id without leaking secrets", func(t *testing.T) {
		_, dbCleanup := test.SetupMockDB(t, mockTwoFactorDBQuery(42, "alice", "alice@example.com", secrets.PasswordHash, secrets.TOTPSecret, 0), nil)
		t.Cleanup(dbCleanup)
		seedTwoFactorUserSettingsL1(t, 42)

		router := buildTwoFactorLoggingRouter(int64(42), true, "trace-2fa-setup-200", secrets)

		// Method 1: Email
		logBuf.Reset()
		wEmail := performTwoFactorLoggingRequest(router, http.MethodPost, "/auth/2fa/setup", map[string]any{
			"method": variables.TwoFactorMethodEmail,
		}, secrets)
		require.Equal(t, http.StatusOK, wEmail.Code, "body=%s", wEmail.Body.String())
		var outEmail two_factor_models.SetupTwoFactorOutput
		require.NoError(t, json.Unmarshal(wEmail.Body.Bytes(), &outEmail))
		assert.NotEmpty(t, outEmail.SetupToken)
		time.Sleep(15 * time.Millisecond)

		logsEmail := logBuf.String()
		assertTwoFactorNoLogSecretLeaks(t, logsEmail, secrets, outEmail.SetupToken)
		assertTwoFactorNoHTTPBodyLeaks(t, wEmail.Body.String(), secrets, true, true)
		assert.Contains(t, logsEmail, `"trace_id":"trace-2fa-setup-200"`)
		assert.Contains(t, logsEmail, `"user_id":42`)
		assert.Contains(t, logsEmail, `"http_request_completed"`)
		assert.Contains(t, logsEmail, `"route":"/auth/2fa/setup"`)

		// Method 2: TOTP (response intentionally returns totp_secret for QR enrollment; logs must NEVER contain it)
		logBuf.Reset()
		wTOTP := performTwoFactorLoggingRequest(router, http.MethodPost, "/auth/2fa/setup", map[string]any{
			"method": variables.TwoFactorMethodTOTP,
		}, secrets)
		require.Equal(t, http.StatusOK, wTOTP.Code, "body=%s", wTOTP.Body.String())
		var outTOTP two_factor_models.SetupTwoFactorOutput
		require.NoError(t, json.Unmarshal(wTOTP.Body.Bytes(), &outTOTP))
		assert.NotEmpty(t, outTOTP.SetupToken)
		assert.NotEmpty(t, outTOTP.TOTPSecret)

		logsTOTP := logBuf.String()
		assertTwoFactorNoLogSecretLeaks(t, logsTOTP, secrets, outTOTP.SetupToken, outTOTP.TOTPSecret, outTOTP.TOTPQRCodeURI)
		assertTwoFactorNoHTTPBodyLeaks(t, wTOTP.Body.String(), secrets, true, false)
		assert.Contains(t, logsTOTP, `"trace_id":"trace-2fa-setup-200"`)
		assert.Contains(t, logsTOTP, `"user_id":42`)

		// Method 3: Passkey
		logBuf.Reset()
		wPK := performTwoFactorLoggingRequest(router, http.MethodPost, "/auth/2fa/setup", map[string]any{
			"method":      variables.TwoFactorMethodPasskey,
			"device_name": "MacBook Pro M3",
		}, secrets)
		require.Equal(t, http.StatusOK, wPK.Code, "body=%s", wPK.Body.String())
		var outPK two_factor_models.SetupTwoFactorOutput
		require.NoError(t, json.Unmarshal(wPK.Body.Bytes(), &outPK))
		assert.NotEmpty(t, outPK.SetupToken)
		opts, ok := outPK.PasskeyOptions.(map[string]any)
		require.True(t, ok)
		challenge, _ := opts["challenge"].(string)
		require.NotEmpty(t, challenge)

		logsPK := logBuf.String()
		assertTwoFactorNoLogSecretLeaks(t, logsPK, secrets, outPK.SetupToken, challenge)
		assertTwoFactorNoHTTPBodyLeaks(t, wPK.Body.String(), secrets, true, true)
		assert.Contains(t, logsPK, `"trace_id":"trace-2fa-setup-200"`)
	})

	t.Run("POST /auth/2fa/confirm 200 OK (TOTP & Passkey) logs trace_id and user_id without leaking secrets", func(t *testing.T) {
		_, dbCleanup := test.SetupMockDB(t, mockTwoFactorDBQuery(42, "alice", "alice@example.com", secrets.PasswordHash, "", 0), nil)
		t.Cleanup(dbCleanup)

		router := buildTwoFactorLoggingRouter(int64(42), true, "trace-2fa-confirm-200", secrets)

		// Confirm TOTP
		logBuf.Reset()
		totpCode := generateTestTOTPCode(t, secrets.TOTPSecret, domain.NowTime())
		require.NoError(t, cache_service.SavePreAuthSession(context.Background(), auth_models.PreAuthSession{
			Token:          "setup-confirm-totp-log",
			Flow:           "setup",
			UserID:         42,
			Method:         variables.TwoFactorMethodTOTP,
			TempTOTPSecret: secrets.TOTPSecret,
			CreatedAt:      domain.NowMillis(),
		}))
		wTOTP := performTwoFactorLoggingRequest(router, http.MethodPost, "/auth/2fa/confirm", map[string]any{
			"setup_token": "setup-confirm-totp-log",
			"code":        totpCode,
		}, secrets)
		require.Equal(t, http.StatusOK, wTOTP.Code, "body=%s", wTOTP.Body.String())

		logsTOTP := logBuf.String()
		assertTwoFactorNoLogSecretLeaks(t, logsTOTP, secrets, totpCode, "setup-confirm-totp-log")
		assertTwoFactorNoHTTPBodyLeaks(t, wTOTP.Body.String(), secrets, true, true)
		assert.Contains(t, logsTOTP, `"trace_id":"trace-2fa-confirm-200"`)
		assert.Contains(t, logsTOTP, `"user_id":42`)
		assert.Contains(t, logsTOTP, `"route":"/auth/2fa/confirm"`)

		// Confirm Passkey
		logBuf.Reset()
		pub, _, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		challenge, err := security.GenerateWebAuthnChallenge()
		require.NoError(t, err)
		reg := buildTestPasskeyRegistrationPayload(t, secrets.PasskeyCredID, pub, challenge, "YubiKey 5")

		require.NoError(t, cache_service.SavePreAuthSession(context.Background(), auth_models.PreAuthSession{
			Token:             "setup-confirm-pk-log",
			Flow:              "setup",
			UserID:            42,
			Method:            variables.TwoFactorMethodPasskey,
			WebAuthnChallenge: challenge,
			CreatedAt:         domain.NowMillis(),
		}))
		wPK := performTwoFactorLoggingRequest(router, http.MethodPost, "/auth/2fa/confirm", map[string]any{
			"setup_token":          "setup-confirm-pk-log",
			"passkey_registration": reg,
		}, secrets)
		require.Equal(t, http.StatusOK, wPK.Code, "body=%s", wPK.Body.String())

		logsPK := logBuf.String()
		assertTwoFactorNoLogSecretLeaks(t, logsPK, secrets, reg.PublicKeyCOSE, reg.AuthenticatorData, reg.ClientDataJSON, challenge, "setup-confirm-pk-log")
		assertTwoFactorNoHTTPBodyLeaks(t, wPK.Body.String(), secrets, true, true, reg.PublicKeyCOSE)
	})

	t.Run("POST /auth/2fa/disable 200 OK logs trace_id and user_id without leaking PasswordHash or TOTPSecret", func(t *testing.T) {
		_, dbCleanup := test.SetupMockDB(t, mockTwoFactorDBQuery(42, "alice", "alice@example.com", secrets.PasswordHash, secrets.TOTPSecret, variables.TwoFactorBitTOTP), nil)
		t.Cleanup(dbCleanup)

		logBuf.Reset()
		router := buildTwoFactorLoggingRouter(int64(42), true, "trace-2fa-disable-200", secrets)
		w := performTwoFactorLoggingRequest(router, http.MethodPost, "/auth/2fa/disable", map[string]any{
			"password_hash": secrets.PasswordHash,
			"method":        0,
		}, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		logs := logBuf.String()
		assertTwoFactorNoLogSecretLeaks(t, logs, secrets)
		assertTwoFactorNoHTTPBodyLeaks(t, w.Body.String(), secrets, true, true)
		assert.Contains(t, logs, `"trace_id":"trace-2fa-disable-200"`)
		assert.Contains(t, logs, `"user_id":42`)
		assert.Contains(t, logs, `"http_request_completed"`)
		assert.Contains(t, logs, `"route":"/auth/2fa/disable"`)
	})

	t.Run("GET /auth/passkeys and DELETE /auth/passkeys 200 OK omit raw PublicKey and leak no secrets", func(t *testing.T) {
		_, dbCleanup := test.SetupMockDB(t, mockTwoFactorDBQuery(42, "alice", "alice@example.com", secrets.PasswordHash, secrets.TOTPSecret, variables.TwoFactorBitPasskey), nil)
		t.Cleanup(dbCleanup)

		pub, _, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		pk := seedTestPasskey(t, 6101, 42, secrets.PasskeyCredID, pub, 1)
		rawPubB64 := base64.StdEncoding.EncodeToString(pk.PublicKey)

		router := buildTwoFactorLoggingRouter(int64(42), true, "trace-2fa-passkeys-200", secrets)

		logBuf.Reset()
		wGet := performTwoFactorLoggingRequest(router, http.MethodGet, "/auth/passkeys", nil, secrets)
		require.Equal(t, http.StatusOK, wGet.Code, "body=%s", wGet.Body.String())

		var getOut two_factor_models.GetPasskeysOutput
		require.NoError(t, json.Unmarshal(wGet.Body.Bytes(), &getOut))
		require.Len(t, getOut.Passkeys, 1)
		assert.Equal(t, int64(6101), getOut.Passkeys[0].ID)
		assert.NotContains(t, wGet.Body.String(), "public_key")
		assert.NotContains(t, wGet.Body.String(), "aaguid")
		assertTwoFactorNoHTTPBodyLeaks(t, wGet.Body.String(), secrets, true, true, rawPubB64)
		assertTwoFactorNoLogSecretLeaks(t, logBuf.String(), secrets, rawPubB64)
		assert.Contains(t, logBuf.String(), `"route":"/auth/passkeys"`)

		logBuf.Reset()
		wDel := performTwoFactorLoggingRequest(router, http.MethodDelete, "/auth/passkeys", map[string]any{
			"passkey_id": 6101,
		}, secrets)
		require.Equal(t, http.StatusOK, wDel.Code, "body=%s", wDel.Body.String())
		assertTwoFactorNoHTTPBodyLeaks(t, wDel.Body.String(), secrets, true, true, rawPubB64)
		assertTwoFactorNoLogSecretLeaks(t, logBuf.String(), secrets, rawPubB64)
		assert.Contains(t, logBuf.String(), `"trace_id":"trace-2fa-passkeys-200"`)
		assert.Contains(t, logBuf.String(), `"user_id":42`)
	})

	t.Run("POST /verify-2fa/email/send 200 OK logs trace_id without leaking secrets", func(t *testing.T) {
		_, dbCleanup := test.SetupMockDB(t, mockTwoFactorDBQuery(42, "alice", "alice@example.com", secrets.PasswordHash, secrets.TOTPSecret, variables.TwoFactorBitEmail), nil)
		t.Cleanup(dbCleanup)
		seedTwoFactorUserSettingsL1(t, 42)

		require.NoError(t, cache_service.SavePreAuthSession(context.Background(), auth_models.PreAuthSession{
			Token:            "preauth-send-log-200",
			Flow:             "login",
			UserID:           42,
			Method:           variables.TwoFactorMethodEmail,
			AvailableMethods: []int{variables.TwoFactorMethodEmail},
			CreatedAt:        domain.NowMillis(),
		}))

		logBuf.Reset()
		router := buildTwoFactorLoggingRouter(nil, false, "trace-2fa-send-email-200", secrets)
		w := performTwoFactorLoggingRequest(router, http.MethodPost, "/verify-2fa/email/send", map[string]any{
			"pre_auth_token": "preauth-send-log-200",
		}, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		time.Sleep(15 * time.Millisecond)

		logs := logBuf.String()
		assertTwoFactorNoLogSecretLeaks(t, logs, secrets, "preauth-send-log-200")
		assertTwoFactorNoHTTPBodyLeaks(t, w.Body.String(), secrets, true, true)
		assert.Contains(t, logs, `"trace_id":"trace-2fa-send-email-200"`)
		assert.Contains(t, logs, `"http_request_completed"`)
		assert.Contains(t, logs, `"route":"/verify-2fa/email/send"`)
	})

	t.Run("POST /verify-2fa/email 200 OK never logs OTP code, JWT, MasterToken, or DeviceID", func(t *testing.T) {
		_, dbCleanup := test.SetupMockDB(t, mockTwoFactorDBQuery(42, "alice", "alice@example.com", secrets.PasswordHash, secrets.TOTPSecret, variables.TwoFactorBitEmail), nil)
		t.Cleanup(dbCleanup)

		require.NoError(t, cache_service.SavePreAuthSession(context.Background(), auth_models.PreAuthSession{
			Token:            "preauth-verify-email-log-200",
			Flow:             "login",
			UserID:           42,
			Method:           variables.TwoFactorMethodEmail,
			AvailableMethods: []int{variables.TwoFactorMethodEmail},
			CodeHash:         security.HashEmailOTP(secrets.EmailOTPCode),
			LoginData: auth_models.LoginInput{
				FirebaseInstallationID: secrets.DeviceID,
			},
			IPAddresses: []string{"198.51.100.42"},
			CreatedAt:   domain.NowMillis(),
		}))

		logBuf.Reset()
		router := buildTwoFactorLoggingRouter(nil, false, "trace-2fa-verify-email-200", secrets)
		w := performTwoFactorLoggingRequest(router, http.MethodPost, "/verify-2fa/email", map[string]any{
			"pre_auth_token": "preauth-verify-email-log-200",
			"code":           secrets.EmailOTPCode,
		}, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out two_factor_models.VerifyTwoFactorOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.NotEmpty(t, out.JWT)
		assert.NotEmpty(t, out.MasterToken)

		logs := logBuf.String()
		assertTwoFactorNoLogSecretLeaks(t, logs, secrets, out.JWT, out.MasterToken, "preauth-verify-email-log-200")
		assertTwoFactorNoHTTPBodyLeaks(t, w.Body.String(), secrets, true, true)
		assert.Contains(t, logs, `"trace_id":"trace-2fa-verify-email-200"`)
		assert.Contains(t, logs, `"route":"/verify-2fa/email"`)
	})

	t.Run("POST /verify-2fa/totp 200 OK never logs TOTP secret, TOTP code, JWT, MasterToken, or DeviceID", func(t *testing.T) {
		_, dbCleanup := test.SetupMockDB(t, mockTwoFactorDBQuery(42, "alice", "alice@example.com", secrets.PasswordHash, secrets.TOTPSecret, variables.TwoFactorBitTOTP), nil)
		t.Cleanup(dbCleanup)

		code := generateTestTOTPCode(t, secrets.TOTPSecret, domain.NowTime())
		require.NoError(t, cache_service.SavePreAuthSession(context.Background(), auth_models.PreAuthSession{
			Token:            "preauth-verify-totp-log-200",
			Flow:             "login",
			UserID:           42,
			Method:           variables.TwoFactorMethodTOTP,
			AvailableMethods: []int{variables.TwoFactorMethodTOTP},
			TempTOTPSecret:   secrets.TOTPSecret,
			LoginData: auth_models.LoginInput{
				FirebaseInstallationID: secrets.DeviceID,
			},
			IPAddresses: []string{"198.51.100.42"},
			CreatedAt:   domain.NowMillis(),
		}))

		logBuf.Reset()
		router := buildTwoFactorLoggingRouter(nil, false, "trace-2fa-verify-totp-200", secrets)
		w := performTwoFactorLoggingRequest(router, http.MethodPost, "/verify-2fa/totp", map[string]any{
			"pre_auth_token": "preauth-verify-totp-log-200",
			"code":           code,
		}, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out two_factor_models.VerifyTwoFactorOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.NotEmpty(t, out.JWT)
		assert.NotEmpty(t, out.MasterToken)

		logs := logBuf.String()
		assertTwoFactorNoLogSecretLeaks(t, logs, secrets, code, out.JWT, out.MasterToken, "preauth-verify-totp-log-200")
		assertTwoFactorNoHTTPBodyLeaks(t, w.Body.String(), secrets, true, true, code)
		assert.Contains(t, logs, `"trace_id":"trace-2fa-verify-totp-200"`)
		assert.Contains(t, logs, `"route":"/verify-2fa/totp"`)
	})

	t.Run("POST /verify-2fa/passkey 200 OK never logs Passkey assertion credentials, JWT, MasterToken, or DeviceID", func(t *testing.T) {
		_, dbCleanup := test.SetupMockDB(t, mockTwoFactorDBQuery(42, "alice", "alice@example.com", secrets.PasswordHash, secrets.TOTPSecret, variables.TwoFactorBitPasskey), nil)
		t.Cleanup(dbCleanup)

		pub, priv, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		pk := seedTestPasskey(t, 6102, 42, secrets.PasskeyCredID, pub, 1)
		rawPubB64 := base64.StdEncoding.EncodeToString(pk.PublicKey)

		challenge, err := security.GenerateWebAuthnChallenge()
		require.NoError(t, err)
		require.NoError(t, cache_service.SavePreAuthSession(context.Background(), auth_models.PreAuthSession{
			Token:             "preauth-verify-pk-log-200",
			Flow:              "login",
			UserID:            42,
			Method:            variables.TwoFactorMethodPasskey,
			AvailableMethods:  []int{variables.TwoFactorMethodPasskey},
			WebAuthnChallenge: challenge,
			LoginData: auth_models.LoginInput{
				FirebaseInstallationID: secrets.DeviceID,
			},
			IPAddresses: []string{"198.51.100.42"},
			CreatedAt:   domain.NowMillis(),
		}))

		clientData, authData, sig := buildTestPasskeyAssertion(t, priv, challenge, 2)

		logBuf.Reset()
		router := buildTwoFactorLoggingRouter(nil, false, "trace-2fa-verify-pk-200", secrets)
		w := performTwoFactorLoggingRequest(router, http.MethodPost, "/verify-2fa/passkey", map[string]any{
			"pre_auth_token": "preauth-verify-pk-log-200",
			"passkey_assertion": map[string]any{
				"credential_id":      secrets.PasskeyCredID,
				"client_data_json":   clientData,
				"authenticator_data": authData,
				"signature":          sig,
			},
		}, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out two_factor_models.VerifyTwoFactorOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.NotEmpty(t, out.JWT)
		assert.NotEmpty(t, out.MasterToken)

		logs := logBuf.String()
		assertTwoFactorNoLogSecretLeaks(t, logs, secrets, clientData, authData, sig, challenge, rawPubB64, out.JWT, out.MasterToken, "preauth-verify-pk-log-200")
		assertTwoFactorNoHTTPBodyLeaks(t, w.Body.String(), secrets, true, true, clientData, authData, sig, challenge, rawPubB64)
		assert.Contains(t, logs, `"trace_id":"trace-2fa-verify-pk-200"`)
		assert.Contains(t, logs, `"route":"/verify-2fa/passkey"`)
	})
}

func TestTwoFactorHandlers_ErrorPaths_StructuredLogsAndZeroSecretLeaks(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	t.Setenv("JWT_SECRET", "test-jwt-secret-key-for-2fa-logging-err")

	logBuf := captureTwoFactorTestLogger(t)
	secrets := defaultTwoFactorLoggingSecrets()

	t.Run("400 validation and malformed payload errors across all routes emit sanitized envelopes and zero secret leaks", func(t *testing.T) {
		router := buildTwoFactorLoggingRouter(int64(42), true, "trace-2fa-400", secrets)
		cases := []struct {
			method string
			path   string
			body   any
		}{
			{method: http.MethodPost, path: "/auth/2fa/setup", body: `{malformed`},
			{method: http.MethodPost, path: "/auth/2fa/setup", body: map[string]any{"method": 99}},
			{method: http.MethodPost, path: "/auth/2fa/confirm", body: `{malformed`},
			{method: http.MethodPost, path: "/auth/2fa/confirm", body: map[string]any{"setup_token": "tok"}},
			{method: http.MethodPost, path: "/auth/2fa/disable", body: `{malformed`},
			{method: http.MethodPost, path: "/auth/2fa/disable", body: map[string]any{"password_hash": secrets.PasswordHash, "method": 9}},
			{method: http.MethodDelete, path: "/auth/passkeys", body: `{malformed`},
			{method: http.MethodDelete, path: "/auth/passkeys", body: map[string]any{"passkey_id": -1}},
			{method: http.MethodPost, path: "/verify-2fa/email/send", body: `{malformed`},
			{method: http.MethodPost, path: "/verify-2fa/email/send", body: map[string]any{"pre_auth_token": ""}},
			{method: http.MethodPost, path: "/verify-2fa/email", body: `{malformed`},
			{method: http.MethodPost, path: "/verify-2fa/email", body: map[string]any{"pre_auth_token": "tok", "code": "abc"}},
			{method: http.MethodPost, path: "/verify-2fa/totp", body: `{malformed`},
			{method: http.MethodPost, path: "/verify-2fa/totp", body: map[string]any{"pre_auth_token": "tok", "code": "123"}},
			{method: http.MethodPost, path: "/verify-2fa/passkey", body: `{malformed`},
			{method: http.MethodPost, path: "/verify-2fa/passkey", body: map[string]any{"pre_auth_token": "tok"}},
		}

		for _, tc := range cases {
			logBuf.Reset()
			w := performTwoFactorLoggingRequest(router, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "method=%s path=%s body=%s", tc.method, tc.path, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-2fa-400", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertTwoFactorNoLogSecretLeaks(t, logs, secrets)
			assertTwoFactorNoHTTPBodyLeaks(t, w.Body.String(), secrets, true, true)
			assert.Contains(t, logs, `"trace_id":"trace-2fa-400"`)
			assert.Contains(t, logs, `"error_code":"INVALID_PAYLOAD"`)
		}

		// Invalid string userID on secured GET route
		logBuf.Reset()
		badUserRouter := buildTwoFactorLoggingRouter("not-a-number", true, "trace-2fa-400-uid", secrets)
		wGet := performTwoFactorLoggingRequest(badUserRouter, http.MethodGet, "/auth/passkeys", nil, secrets)
		require.Equal(t, http.StatusBadRequest, wGet.Code)
		var respGet numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wGet.Body.Bytes(), &respGet))
		assert.Equal(t, numan_error.CodeInvalidPayload, respGet.Code)
		assert.Equal(t, "trace-2fa-400-uid", respGet.TraceID)
		assertTwoFactorNoLogSecretLeaks(t, logBuf.String(), secrets)
		assertTwoFactorNoHTTPBodyLeaks(t, wGet.Body.String(), secrets, true, true)
	})

	t.Run("401 missing/corrupt userID, expired tokens, wrong password_hash, and invalid proofs emit warn logs with zero secret leaks", func(t *testing.T) {
		// 1. Missing userID on all 5 secured routes
		securedCases := []struct {
			method string
			path   string
			body   any
		}{
			{method: http.MethodPost, path: "/auth/2fa/setup", body: map[string]any{"method": 2}},
			{method: http.MethodPost, path: "/auth/2fa/confirm", body: map[string]any{"setup_token": "tok", "code": "123456"}},
			{method: http.MethodPost, path: "/auth/2fa/disable", body: map[string]any{"password_hash": secrets.PasswordHash, "method": 0}},
			{method: http.MethodGet, path: "/auth/passkeys", body: nil},
			{method: http.MethodDelete, path: "/auth/passkeys", body: map[string]any{"passkey_id": 1}},
		}
		for _, tc := range securedCases {
			logBuf.Reset()
			rNoUser := buildTwoFactorLoggingRouter(nil, false, "trace-2fa-401-missing", secrets)
			w := performTwoFactorLoggingRequest(rNoUser, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusUnauthorized, w.Code, "path=%s", tc.path)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeUserIsNotIdentified, resp.Code)
			assert.Equal(t, "trace-2fa-401-missing", resp.TraceID)

			logs := logBuf.String()
			assertTwoFactorNoLogSecretLeaks(t, logs, secrets)
			assertTwoFactorNoHTTPBodyLeaks(t, w.Body.String(), secrets, true, true)
			assert.Contains(t, logs, `"level":"warn"`)
			assert.Contains(t, logs, `"http_security_error_response"`)
			assert.Contains(t, logs, `"error_code":"USER_NOT_IDENTIFIED"`)
		}

		// 2. Corrupt userID type
		logBuf.Reset()
		rCorrupt := buildTwoFactorLoggingRouter(struct{}{}, true, "trace-2fa-401-corrupt", secrets)
		wCorrupt := performTwoFactorLoggingRequest(rCorrupt, http.MethodGet, "/auth/passkeys", nil, secrets)
		require.Equal(t, http.StatusUnauthorized, wCorrupt.Code)
		var respCorrupt numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wCorrupt.Body.Bytes(), &respCorrupt))
		assert.Equal(t, numan_error.CodeUnauthorized, respCorrupt.Code)
		assertTwoFactorNoLogSecretLeaks(t, logBuf.String(), secrets)
		assertTwoFactorNoHTTPBodyLeaks(t, wCorrupt.Body.String(), secrets, true, true)

		// 3. Expired/missing pre-auth or setup token -> 401 CodeTwoFactorExpired
		expiredCases := []struct {
			path string
			body any
		}{
			{path: "/auth/2fa/confirm", body: map[string]any{"setup_token": "expired-setup-tok", "code": secrets.EmailOTPCode}},
			{path: "/verify-2fa/email/send", body: map[string]any{"pre_auth_token": "expired-preauth-tok"}},
			{path: "/verify-2fa/email", body: map[string]any{"pre_auth_token": "expired-preauth-tok", "code": secrets.EmailOTPCode}},
			{path: "/verify-2fa/totp", body: map[string]any{"pre_auth_token": "expired-preauth-tok", "code": secrets.EmailOTPCode}},
			{path: "/verify-2fa/passkey", body: map[string]any{"pre_auth_token": "expired-preauth-tok", "passkey_assertion": map[string]any{"credential_id": secrets.PasskeyCredID, "client_data_json": "YQ", "authenticator_data": "YQ", "signature": "YQ"}}},
		}
		rAuth := buildTwoFactorLoggingRouter(int64(42), true, "trace-2fa-401-expired", secrets)
		for _, tc := range expiredCases {
			logBuf.Reset()
			w := performTwoFactorLoggingRequest(rAuth, http.MethodPost, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusUnauthorized, w.Code, "path=%s", tc.path)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeTwoFactorExpired, resp.Code)
			assertTwoFactorNoLogSecretLeaks(t, logBuf.String(), secrets)
			assertTwoFactorNoHTTPBodyLeaks(t, w.Body.String(), secrets, true, true)
		}

		// 4. Wrong password_hash on POST /auth/2fa/disable -> 401 CodeUnauthorized
		_, dbCleanup := test.SetupMockDB(t, mockTwoFactorDBQuery(42, "alice", "alice@example.com", "expected-stored-bcrypt-hash", secrets.TOTPSecret, variables.TwoFactorBitTOTP), nil)
		t.Cleanup(dbCleanup)

		logBuf.Reset()
		wWrongPW := performTwoFactorLoggingRequest(rAuth, http.MethodPost, "/auth/2fa/disable", map[string]any{
			"password_hash": secrets.PasswordHash,
			"method":        0,
		}, secrets)
		require.Equal(t, http.StatusUnauthorized, wWrongPW.Code)
		var respPW numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wWrongPW.Body.Bytes(), &respPW))
		assert.Equal(t, numan_error.CodeUnauthorized, respPW.Code)
		assertTwoFactorNoLogSecretLeaks(t, logBuf.String(), secrets, "expected-stored-bcrypt-hash")
		assertTwoFactorNoHTTPBodyLeaks(t, wWrongPW.Body.String(), secrets, true, true, "expected-stored-bcrypt-hash")

		// 5. Invalid Email OTP on /verify-2fa/email -> 401 CodeTwoFactorInvalid
		require.NoError(t, cache_service.SavePreAuthSession(context.Background(), auth_models.PreAuthSession{
			Token:            "preauth-wrong-otp-log",
			Flow:             "login",
			UserID:           42,
			Method:           variables.TwoFactorMethodEmail,
			AvailableMethods: []int{variables.TwoFactorMethodEmail},
			CodeHash:         security.HashEmailOTP("111111"),
			CreatedAt:        domain.NowMillis(),
		}))
		logBuf.Reset()
		wBadOTP := performTwoFactorLoggingRequest(rAuth, http.MethodPost, "/verify-2fa/email", map[string]any{
			"pre_auth_token": "preauth-wrong-otp-log",
			"code":           secrets.EmailOTPCode,
		}, secrets)
		require.Equal(t, http.StatusUnauthorized, wBadOTP.Code)
		var respBadOTP numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wBadOTP.Body.Bytes(), &respBadOTP))
		assert.Equal(t, numan_error.CodeTwoFactorInvalid, respBadOTP.Code)
		assertTwoFactorNoLogSecretLeaks(t, logBuf.String(), secrets)
		assertTwoFactorNoHTTPBodyLeaks(t, wBadOTP.Body.String(), secrets, true, true)
	})

	t.Run("403 forbidden, max attempts, TOTP replay, and Passkey clone alert emit warn logs with zero secret leaks", func(t *testing.T) {
		router := buildTwoFactorLoggingRouter(int64(42), true, "trace-2fa-403", secrets)

		// 1. Setup session belonging to another user -> 403 CodeForbidden
		require.NoError(t, cache_service.SavePreAuthSession(context.Background(), auth_models.PreAuthSession{
			Token:          "setup-other-user",
			Flow:           "setup",
			UserID:         9999,
			Method:         variables.TwoFactorMethodTOTP,
			TempTOTPSecret: secrets.TOTPSecret,
			CreatedAt:      domain.NowMillis(),
		}))
		logBuf.Reset()
		wOwner := performTwoFactorLoggingRequest(router, http.MethodPost, "/auth/2fa/confirm", map[string]any{
			"setup_token": "setup-other-user",
			"code":        secrets.EmailOTPCode,
		}, secrets)
		require.Equal(t, http.StatusForbidden, wOwner.Code)
		var respOwner numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wOwner.Body.Bytes(), &respOwner))
		assert.Equal(t, numan_error.CodeForbidden, respOwner.Code)
		assertTwoFactorNoLogSecretLeaks(t, logBuf.String(), secrets)
		assertTwoFactorNoHTTPBodyLeaks(t, wOwner.Body.String(), secrets, true, true)

		// 2. Method not enabled in AvailableMethods -> 403 CodeForbidden
		require.NoError(t, cache_service.SavePreAuthSession(context.Background(), auth_models.PreAuthSession{
			Token:            "preauth-only-totp",
			Flow:             "login",
			UserID:           42,
			Method:           variables.TwoFactorMethodTOTP,
			AvailableMethods: []int{variables.TwoFactorMethodTOTP},
			CreatedAt:        domain.NowMillis(),
		}))
		logBuf.Reset()
		wDisallowed := performTwoFactorLoggingRequest(router, http.MethodPost, "/verify-2fa/email/send", map[string]any{
			"pre_auth_token": "preauth-only-totp",
		}, secrets)
		require.Equal(t, http.StatusForbidden, wDisallowed.Code)
		assertTwoFactorNoLogSecretLeaks(t, logBuf.String(), secrets)
		assertTwoFactorNoHTTPBodyLeaks(t, wDisallowed.Body.String(), secrets, true, true)

		// 3. Max attempts reached -> 403 CodeForbidden
		require.NoError(t, cache_service.SavePreAuthSession(context.Background(), auth_models.PreAuthSession{
			Token:            "preauth-max-attempts",
			Flow:             "login",
			UserID:           42,
			Method:           variables.TwoFactorMethodEmail,
			AvailableMethods: []int{variables.TwoFactorMethodEmail},
			CodeHash:         security.HashEmailOTP("111111"),
			Attempts:         variables.TwoFactorMaxAttempts,
			CreatedAt:        domain.NowMillis(),
		}))
		logBuf.Reset()
		wMax := performTwoFactorLoggingRequest(router, http.MethodPost, "/verify-2fa/email", map[string]any{
			"pre_auth_token": "preauth-max-attempts",
			"code":           secrets.EmailOTPCode,
		}, secrets)
		require.Equal(t, http.StatusForbidden, wMax.Code)
		var respMax numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wMax.Body.Bytes(), &respMax))
		assert.Equal(t, numan_error.CodeForbidden, respMax.Code)
		assertTwoFactorNoLogSecretLeaks(t, logBuf.String(), secrets)
		assertTwoFactorNoHTTPBodyLeaks(t, wMax.Body.String(), secrets, true, true)

		// 4. TOTP replay -> 403 CodeTwoFactorInvalid
		replayCode := generateTestTOTPCode(t, secrets.TOTPSecret, domain.NowTime())
		consumed, err := cache_service.ConsumeTOTPCode(context.Background(), 42, replayCode)
		require.NoError(t, err)
		require.True(t, consumed)
		require.NoError(t, cache_service.SavePreAuthSession(context.Background(), auth_models.PreAuthSession{
			Token:            "preauth-totp-replay",
			Flow:             "login",
			UserID:           42,
			Method:           variables.TwoFactorMethodTOTP,
			AvailableMethods: []int{variables.TwoFactorMethodTOTP},
			TempTOTPSecret:   secrets.TOTPSecret,
			CreatedAt:        domain.NowMillis(),
		}))
		logBuf.Reset()
		wReplay := performTwoFactorLoggingRequest(router, http.MethodPost, "/verify-2fa/totp", map[string]any{
			"pre_auth_token": "preauth-totp-replay",
			"code":           replayCode,
		}, secrets)
		require.Equal(t, http.StatusForbidden, wReplay.Code)
		var respReplay numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wReplay.Body.Bytes(), &respReplay))
		assert.Equal(t, numan_error.CodeTwoFactorInvalid, respReplay.Code)
		assert.Contains(t, logBuf.String(), `"http_security_error_response"`)
		assertTwoFactorNoLogSecretLeaks(t, logBuf.String(), secrets, replayCode)
		assertTwoFactorNoHTTPBodyLeaks(t, wReplay.Body.String(), secrets, true, true, replayCode)

		// 5. Passkey clone alert (incoming signCount <= storedSignCount) -> 403 CodePasskeyCloneAlert
		pub, priv, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		seedTestPasskey(t, 6201, 42, secrets.PasskeyCredID, pub, 10)
		challenge, err := security.GenerateWebAuthnChallenge()
		require.NoError(t, err)
		require.NoError(t, cache_service.SavePreAuthSession(context.Background(), auth_models.PreAuthSession{
			Token:             "preauth-pk-clone",
			Flow:              "login",
			UserID:            42,
			Method:            variables.TwoFactorMethodPasskey,
			AvailableMethods:  []int{variables.TwoFactorMethodPasskey},
			WebAuthnChallenge: challenge,
			CreatedAt:         domain.NowMillis(),
		}))
		clientData, authData, sig := buildTestPasskeyAssertion(t, priv, challenge, 5)
		logBuf.Reset()
		wClone := performTwoFactorLoggingRequest(router, http.MethodPost, "/verify-2fa/passkey", map[string]any{
			"pre_auth_token": "preauth-pk-clone",
			"passkey_assertion": map[string]any{
				"credential_id":      secrets.PasskeyCredID,
				"client_data_json":   clientData,
				"authenticator_data": authData,
				"signature":          sig,
			},
		}, secrets)
		require.Equal(t, http.StatusForbidden, wClone.Code)
		var respClone numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wClone.Body.Bytes(), &respClone))
		assert.Equal(t, numan_error.CodePasskeyCloneAlert, respClone.Code)
		assert.Contains(t, logBuf.String(), `"error_code":"PASSKEY_CLONE_DETECTED"`)
		assertTwoFactorNoLogSecretLeaks(t, logBuf.String(), secrets, clientData, authData, sig, challenge)
		assertTwoFactorNoHTTPBodyLeaks(t, wClone.Body.String(), secrets, true, true, clientData, authData, sig, challenge)
	})

	t.Run("404 not found errors (missing passkey, missing user) emit trace_id without leaking secrets", func(t *testing.T) {
		router := buildTwoFactorLoggingRouter(int64(42), true, "trace-2fa-404", secrets)

		// Missing passkey_id on DELETE /auth/passkeys
		pub, _, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		seedTestPasskey(t, 6301, 42, secrets.PasskeyCredID, pub, 1)

		logBuf.Reset()
		wDel404 := performTwoFactorLoggingRequest(router, http.MethodDelete, "/auth/passkeys", map[string]any{
			"passkey_id": 999999,
		}, secrets)
		require.Equal(t, http.StatusNotFound, wDel404.Code)
		var respDel numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wDel404.Body.Bytes(), &respDel))
		assert.Equal(t, numan_error.CodeNotFound, respDel.Code)
		assert.Equal(t, "trace-2fa-404", respDel.TraceID)
		assertTwoFactorNoLogSecretLeaks(t, logBuf.String(), secrets)
		assertTwoFactorNoHTTPBodyLeaks(t, wDel404.Body.String(), secrets, true, true)

		// Missing user in L1/L2/L3 on POST /auth/2fa/setup
		require.NoError(t, cache_service.InvalidateUserAuthCache(context.Background(), 42))
		_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)
		t.Cleanup(dbCleanup)

		logBuf.Reset()
		wUser404 := performTwoFactorLoggingRequest(router, http.MethodPost, "/auth/2fa/setup", map[string]any{
			"method": variables.TwoFactorMethodTOTP,
		}, secrets)
		require.Equal(t, http.StatusNotFound, wUser404.Code)
		var respUser numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wUser404.Body.Bytes(), &respUser))
		assert.Equal(t, numan_error.CodeNotFound, respUser.Code)
		assertTwoFactorNoLogSecretLeaks(t, logBuf.String(), secrets)
		assertTwoFactorNoHTTPBodyLeaks(t, wUser404.Body.String(), secrets, true, true)
	})

	t.Run("500 internal DB & Redis errors emit error logs with trace_id and user_id and never leak DSN or secrets", func(t *testing.T) {
		require.NoError(t, cache_service.InvalidateUserAuthCache(context.Background(), 42))
		_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New(secrets.DBInternal)
		}, nil)
		t.Cleanup(dbCleanup)

		// 1. Secured route DB failure: POST /auth/2fa/setup
		logBuf.Reset()
		securedRouter := buildTwoFactorLoggingRouter(int64(42), true, "trace-2fa-500-db", secrets)
		wSetup500 := performTwoFactorLoggingRequest(securedRouter, http.MethodPost, "/auth/2fa/setup", map[string]any{
			"method": variables.TwoFactorMethodTOTP,
		}, secrets)
		require.Equal(t, http.StatusInternalServerError, wSetup500.Code)
		var respSetup numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wSetup500.Body.Bytes(), &respSetup))
		assert.Equal(t, numan_error.CodeDatabaseError, respSetup.Code)
		assert.Equal(t, "trace-2fa-500-db", respSetup.TraceID)
		assertTwoFactorNoHTTPBodyLeaks(t, wSetup500.Body.String(), secrets, true, true)
		assertTwoFactorNoLogSecretLeaks(t, logBuf.String(), secrets)

		var sawSetupErr bool
		for _, entry := range parseTwoFactorLogEntries(t, logBuf.String()) {
			if entry["message"] == "http_error_response" {
				sawSetupErr = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-2fa-500-db", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeDatabaseError, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawSetupErr, "expected http_error_response log for POST /auth/2fa/setup 500")

		// 2. Secured route DB failure on cache miss: GET /auth/passkeys
		logBuf.Reset()
		_ = redis.Passkeys.DeleteObject(context.Background(), "user:42")
		wPasskeys500 := performTwoFactorLoggingRequest(securedRouter, http.MethodGet, "/auth/passkeys", nil, secrets)
		require.Equal(t, http.StatusInternalServerError, wPasskeys500.Code)
		var respPK numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wPasskeys500.Body.Bytes(), &respPK))
		assert.Equal(t, numan_error.CodeDatabaseError, respPK.Code)
		assert.Equal(t, "trace-2fa-500-db", respPK.TraceID)
		assertTwoFactorNoHTTPBodyLeaks(t, wPasskeys500.Body.String(), secrets, true, true)
		assertTwoFactorNoLogSecretLeaks(t, logBuf.String(), secrets)

		// 3. Public route DB failure: POST /verify-2fa/totp (distinct userID 4242 to avoid TOTP replay cache hit from 403 subtest)
		code := generateTestTOTPCode(t, secrets.TOTPSecret, domain.NowTime())
		require.NoError(t, cache_service.SavePreAuthSession(context.Background(), auth_models.PreAuthSession{
			Token:            "preauth-totp-db-500",
			Flow:             "login",
			UserID:           4242,
			Method:           variables.TwoFactorMethodTOTP,
			AvailableMethods: []int{variables.TwoFactorMethodTOTP},
			TempTOTPSecret:   secrets.TOTPSecret,
			CreatedAt:        domain.NowMillis(),
		}))
		logBuf.Reset()
		pubRouter := buildTwoFactorLoggingRouter(nil, false, "trace-2fa-500-pub", secrets)
		wTOTP500 := performTwoFactorLoggingRequest(pubRouter, http.MethodPost, "/verify-2fa/totp", map[string]any{
			"pre_auth_token": "preauth-totp-db-500",
			"code":           code,
		}, secrets)
		require.Equal(t, http.StatusInternalServerError, wTOTP500.Code)
		var respTOTP numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wTOTP500.Body.Bytes(), &respTOTP))
		assert.Equal(t, numan_error.CodeDatabaseError, respTOTP.Code)
		assert.Equal(t, "trace-2fa-500-pub", respTOTP.TraceID)
		assertTwoFactorNoHTTPBodyLeaks(t, wTOTP500.Body.String(), secrets, true, true, code)
		assertTwoFactorNoLogSecretLeaks(t, logBuf.String(), secrets, code)

		// 4. Redis unavailable on POST /auth/2fa/disable (Write-Behind EnqueueDB failure) -> 500
		_, dbCleanupOK := test.SetupMockDB(t, mockTwoFactorDBQuery(42, "alice", "alice@example.com", secrets.PasswordHash, secrets.TOTPSecret, variables.TwoFactorBitTOTP), nil)
		t.Cleanup(dbCleanupOK)
		restoreRedis := test.DisableTestRedis(t)
		defer restoreRedis()

		logBuf.Reset()
		redisRouter := buildTwoFactorLoggingRouter(int64(42), true, "trace-2fa-500-redis", secrets)
		wDisable500 := performTwoFactorLoggingRequest(redisRouter, http.MethodPost, "/auth/2fa/disable", map[string]any{
			"password_hash": secrets.PasswordHash,
			"method":        0,
		}, secrets)
		require.Equal(t, http.StatusInternalServerError, wDisable500.Code)
		var respDisable numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wDisable500.Body.Bytes(), &respDisable))
		assert.Equal(t, "trace-2fa-500-redis", respDisable.TraceID)
		assertTwoFactorNoHTTPBodyLeaks(t, wDisable500.Body.String(), secrets, true, true)
		assertTwoFactorNoLogSecretLeaks(t, logBuf.String(), secrets)

		var sawRedisErr bool
		for _, entry := range parseTwoFactorLogEntries(t, logBuf.String()) {
			if entry["message"] == "http_error_response" {
				sawRedisErr = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-2fa-500-redis", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawRedisErr, "expected http_error_response log for POST /auth/2fa/disable 500")
	})
}
