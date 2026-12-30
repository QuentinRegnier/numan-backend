package auth_handlers_test

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/auth_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type authLoggingSecrets struct {
	JWT          string
	HMACSig      string
	XSecret      string
	PasswordHash string
	TOTPSecret   string
	DeviceID     string
	DBInternal   string
}

func defaultAuthLoggingSecrets() authLoggingSecrets {
	return authLoggingSecrets{
		JWT:          "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.SENTINEL_JWT_AUTH_PAYLOAD.sentinel_sig",
		HMACSig:      "deadbeef_SENTINEL_HMAC_SIG_AUTH_99887766",
		XSecret:      "SENTINEL_X_SECRET_AUTH_RATCHET_SHARED_12345",
		PasswordHash: "SENTINEL_PASSWORD_HASH_BCRYPT_DO_NOT_LOG_99",
		TOTPSecret:   "SENTINEL_TOTP_BASE32_SECRET_AUTH_DO_NOT_LOG",
		DeviceID:     "SENTINEL_FIREBASE_DEVICE_ID_AUTH_987654",
		DBInternal:   "pq: password=SENTINEL_DB_PASS_AUTH host=10.0.0.99 dbname=numan",
	}
}

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncLogBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncLogBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func (s *syncLogBuffer) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf.Reset()
}

func captureAuthTestLogger(t *testing.T) *syncLogBuffer {
	t.Helper()
	sb := &syncLogBuffer{}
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

func buildAuthLoggingRouter(callerID any, hasUser bool, firebaseID string, traceID string, secrets authLoggingSecrets) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(middleware.AccessLogMiddleware())
	r.Use(func(c *gin.Context) {
		if traceID != "" {
			c.Set(numan_log.LogKeyTraceID, traceID)
			c.Request = c.Request.WithContext(numan_log.WithTraceID(c.Request.Context(), traceID))
		}
		c.Set("hmac_secret", secrets.XSecret)
		c.Next()
	})

	r.POST("/signup", auth_handlers.SignUpHandler)
	r.POST("/login", auth_handlers.LoginHandler)

	secured := r.Group("/")
	secured.Use(func(c *gin.Context) {
		if hasUser && callerID != nil {
			c.Set("userID", callerID)
			if id, ok := callerID.(int64); ok && id > 0 {
				c.Request = c.Request.WithContext(numan_log.WithUserID(c.Request.Context(), id))
			}
		}
		if firebaseID != "" {
			c.Set("firebase_installation_id", firebaseID)
		}
		c.Next()
	})
	secured.POST("/logout", auth_handlers.LogoutHandler)
	secured.GET("/session/get", auth_handlers.GetSessionsHandler)
	secured.DELETE("/session/delete", auth_handlers.DeleteSessionHandler)
	secured.POST("/certification", auth_handlers.AddCertificationHandler)
	return r
}

func performAuthLoggingRequest(r *gin.Engine, method, path string, body []byte, secrets authLoggingSecrets) *httptest.ResponseRecorder {
	var reader *bytes.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, reader)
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

func assertAuthNoLogSecretLeaks(t *testing.T, logs string, secrets authLoggingSecrets) {
	t.Helper()
	for _, secret := range []string{
		secrets.JWT,
		secrets.HMACSig,
		secrets.XSecret,
		secrets.PasswordHash,
		secrets.TOTPSecret,
		secrets.DeviceID,
	} {
		assert.NotContains(t, logs, secret, "structured logs must never leak secret %q", secret)
	}
}

func assertAuthNoHTTPBodyLeaks(t *testing.T, respBody string, secrets authLoggingSecrets, checkJWT bool) {
	t.Helper()
	for _, secret := range []string{
		secrets.HMACSig,
		secrets.XSecret,
		secrets.PasswordHash,
		secrets.TOTPSecret,
		secrets.DeviceID,
		secrets.DBInternal,
		"SENTINEL_DB_PASS_AUTH",
		"10.0.0.99",
	} {
		assert.NotContains(t, respBody, secret, "HTTP response must never leak secret %q", secret)
	}
	if checkJWT {
		assert.NotContains(t, respBody, secrets.JWT, "HTTP response must never echo request JWT")
	}
	for _, internalLeak := range []string{"strconv.ParseInt", "sql:", "mongo:", "invalid character", "redis client is nil", "pq:"} {
		assert.NotContains(t, respBody, internalLeak, "HTTP response must never leak internal error detail %q", internalLeak)
	}
}

func parseStructuredLogEntries(t *testing.T, logs string) []map[string]any {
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

func TestAuthHandlers_NominalPaths_StructuredLogsAndZeroSecretLeaks(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	t.Setenv("JWT_SECRET", "test-jwt-secret-key-for-auth-logging")
	t.Setenv("NUMAN_IDENTITY_HMAC_SECRET", "test-hmac-secret-key-for-auth-logging")

	logBuf := captureAuthTestLogger(t)
	secrets := defaultAuthLoggingSecrets()

	t.Run("POST /signup 200 OK logs trace_id without leaking secrets", func(t *testing.T) {
		logBuf.Reset()
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"exists"}, [][]driver.Value{{false}}), nil
		}, func(query string, args []driver.NamedValue) (driver.Result, error) {
			return driver.RowsAffected(1), nil
		})

		router := buildAuthLoggingRouter(nil, false, "", "trace-auth-signup-200", secrets)
		body, err := json.Marshal(auth_models.SignUpInput{
			Username:               "LogAuditSignup1",
			Email:                  "log.audit.signup1@numan.app",
			Phone:                  "+33622334455",
			PasswordHash:           secrets.PasswordHash,
			FirstName:              "Log",
			LastName:               "Audit",
			Birthdate:              "15051995",
			Gender:                 1,
			FirebaseInstallationID: secrets.DeviceID,
		})
		require.NoError(t, err)

		w := performAuthLoggingRequest(router, http.MethodPost, "/signup", body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out auth_models.SignUpResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Greater(t, out.UserID, int64(0))
		assert.NotEmpty(t, out.JWT)
		assert.NotEmpty(t, out.MasterToken)

		logs := logBuf.String()
		assertAuthNoLogSecretLeaks(t, logs, secrets)
		assertAuthNoHTTPBodyLeaks(t, w.Body.String(), secrets, true)
		assert.Contains(t, logs, `"trace_id":"trace-auth-signup-200"`)
		assert.Contains(t, logs, `"user_signup_started"`)
		assert.Contains(t, logs, `"http_request_completed"`)
		assert.Contains(t, logs, `"route":"/signup"`)
	})

	t.Run("POST /login 200 OK logs trace_id without leaking password or device ID", func(t *testing.T) {
		logBuf.Reset()
		setupAuthMockDBForLogin(t, 3001, "log.audit.login@numan.app", secrets.PasswordHash, false, false)

		router := buildAuthLoggingRouter(nil, false, "", "trace-auth-login-200", secrets)
		body, err := json.Marshal(auth_models.LoginInput{
			Email:                  "log.audit.login@numan.app",
			PasswordHash:           secrets.PasswordHash,
			FirebaseInstallationID: secrets.DeviceID,
		})
		require.NoError(t, err)

		w := performAuthLoggingRequest(router, http.MethodPost, "/login", body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out auth_models.LoginResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, int64(3001), out.UserID)

		logs := logBuf.String()
		assertAuthNoLogSecretLeaks(t, logs, secrets)
		assertAuthNoHTTPBodyLeaks(t, w.Body.String(), secrets, true)
		assert.Contains(t, logs, `"trace_id":"trace-auth-login-200"`)
		assert.Contains(t, logs, `"login_attempt_received"`)
		assert.Contains(t, logs, `"http_request_completed"`)
		assert.Contains(t, logs, `"route":"/login"`)
	})

	t.Run("POST /logout 200 OK logs trace_id and user_id without leaking secrets", func(t *testing.T) {
		logBuf.Reset()
		now := domain.NowMillis()
		require.NoError(t, cache_service.SetSessionInCache(context.Background(), auth_models.SessionsPayload{
			ID:                     8801,
			UserID:                 3001,
			FirebaseInstallationID: secrets.DeviceID,
			CreatedAt:              now,
			ExpiresAt:              now + int64(time.Hour/time.Millisecond),
		}))

		router := buildAuthLoggingRouter(int64(3001), true, secrets.DeviceID, "trace-auth-logout-200", secrets)
		w := performAuthLoggingRequest(router, http.MethodPost, "/logout", nil, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		logs := logBuf.String()
		assertAuthNoLogSecretLeaks(t, logs, secrets)
		assertAuthNoHTTPBodyLeaks(t, w.Body.String(), secrets, true)
		assert.Contains(t, logs, `"trace_id":"trace-auth-logout-200"`)
		assert.Contains(t, logs, `"user_id":3001`)
		assert.Contains(t, logs, `"http_request_completed"`)
		assert.Contains(t, logs, `"route":"/logout"`)
	})

	t.Run("GET /session/get 200 OK logs trace_id and user_id without leaking secrets", func(t *testing.T) {
		logBuf.Reset()
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return mockSessionViewRows(5509), nil
		}, nil)

		router := buildAuthLoggingRouter(int64(3001), true, secrets.DeviceID, "trace-auth-sess-get-200", secrets)
		w := performAuthLoggingRequest(router, http.MethodGet, "/session/get", nil, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		assert.NotContains(t, w.Body.String(), "master_token")
		assert.NotContains(t, w.Body.String(), "current_secret")
		assert.NotContains(t, w.Body.String(), "firebase_installation_id")

		logs := logBuf.String()
		assertAuthNoLogSecretLeaks(t, logs, secrets)
		assertAuthNoHTTPBodyLeaks(t, w.Body.String(), secrets, true)
		assert.Contains(t, logs, `"trace_id":"trace-auth-sess-get-200"`)
		assert.Contains(t, logs, `"user_id":3001`)
		assert.Contains(t, logs, `"http_request_completed"`)
		assert.Contains(t, logs, `"route":"/session/get"`)
	})

	t.Run("DELETE /session/delete 200 OK logs trace_id and user_id without leaking secrets", func(t *testing.T) {
		logBuf.Reset()
		now := domain.NowMillis()
		require.NoError(t, cache_service.SetSessionInCache(context.Background(), auth_models.SessionsPayload{
			ID:                     8802,
			UserID:                 3001,
			FirebaseInstallationID: secrets.DeviceID,
			CreatedAt:              now,
			ExpiresAt:              now + int64(time.Hour/time.Millisecond),
		}))

		router := buildAuthLoggingRouter(int64(3001), true, secrets.DeviceID, "trace-auth-sess-del-200", secrets)
		body, err := json.Marshal(auth_models.DeleteSessionInput{SessionID: 8802})
		require.NoError(t, err)

		w := performAuthLoggingRequest(router, http.MethodDelete, "/session/delete", body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		logs := logBuf.String()
		assertAuthNoLogSecretLeaks(t, logs, secrets)
		assertAuthNoHTTPBodyLeaks(t, w.Body.String(), secrets, true)
		assert.Contains(t, logs, `"trace_id":"trace-auth-sess-del-200"`)
		assert.Contains(t, logs, `"user_id":3001`)
		assert.Contains(t, logs, `"http_request_completed"`)
		assert.Contains(t, logs, `"route":"/session/delete"`)
	})

	t.Run("POST /certification 200 OK logs certification_granted with trace_id and user_id without leaking secrets", func(t *testing.T) {
		logBuf.Reset()
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return mockUserRows(3001, "loguser", "log.audit@numan.app", secrets.PasswordHash, false, false), nil
		}, nil)

		router := buildAuthLoggingRouter(int64(3001), true, secrets.DeviceID, "trace-auth-cert-200", secrets)
		body, err := json.Marshal(auth_models.AddCertificationInput{
			Prestataire:     "federation_francaise",
			CertificationID: "LIC-LOG-12345",
		})
		require.NoError(t, err)

		w := performAuthLoggingRequest(router, http.MethodPost, "/certification", body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		logs := logBuf.String()
		assertAuthNoLogSecretLeaks(t, logs, secrets)
		assertAuthNoHTTPBodyLeaks(t, w.Body.String(), secrets, true)
		assert.Contains(t, logs, `"trace_id":"trace-auth-cert-200"`)
		assert.Contains(t, logs, `"user_id":3001`)
		assert.Contains(t, logs, `"certification_granted"`)
		assert.Contains(t, logs, `"http_request_completed"`)
		assert.Contains(t, logs, `"route":"/certification"`)
	})
}

func TestAuthHandlers_ErrorPaths_StructuredLogsAndZeroSecretLeaks(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	t.Setenv("JWT_SECRET", "test-jwt-secret-key-for-auth-logging-err")
	t.Setenv("NUMAN_IDENTITY_HMAC_SECRET", "test-hmac-secret-key-for-auth-logging-err")

	logBuf := captureAuthTestLogger(t)
	secrets := defaultAuthLoggingSecrets()

	t.Run("401 missing userID on secured routes emits warn log with trace_id and zero secret leaks", func(t *testing.T) {
		securedCases := []struct {
			method string
			path   string
			body   []byte
		}{
			{method: http.MethodPost, path: "/logout", body: nil},
			{method: http.MethodGet, path: "/session/get", body: nil},
			{method: http.MethodDelete, path: "/session/delete", body: []byte(`{"session_id":1}`)},
			{method: http.MethodPost, path: "/certification", body: []byte(`{"prestataire":"federation_francaise","certification_id":"LIC-1"}`)},
		}

		for _, tc := range securedCases {
			logBuf.Reset()
			router := buildAuthLoggingRouter(nil, false, secrets.DeviceID, "trace-auth-401-missing", secrets)
			w := performAuthLoggingRequest(router, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusUnauthorized, w.Code, "path=%s", tc.path)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeUserIsNotIdentified, resp.Code)
			assert.Equal(t, "trace-auth-401-missing", resp.TraceID)

			logs := logBuf.String()
			assertAuthNoLogSecretLeaks(t, logs, secrets)
			assertAuthNoHTTPBodyLeaks(t, w.Body.String(), secrets, true)
			assert.Contains(t, logs, `"level":"warn"`)
			assert.Contains(t, logs, `"trace_id":"trace-auth-401-missing"`)
			assert.Contains(t, logs, `"error_code":"USER_NOT_IDENTIFIED"`)
			assert.Contains(t, logs, `"http_security_error_response"`)
		}
	})

	t.Run("401 wrong password on /login emits warn log without leaking password or device ID", func(t *testing.T) {
		logBuf.Reset()
		setupAuthMockDBForLogin(t, 3001, "log.audit@numan.app", "ExpectedStoredHash123", false, false)

		router := buildAuthLoggingRouter(nil, false, "", "trace-auth-login-401", secrets)
		body, err := json.Marshal(auth_models.LoginInput{
			Email:                  "log.audit@numan.app",
			PasswordHash:           secrets.PasswordHash,
			FirebaseInstallationID: secrets.DeviceID,
		})
		require.NoError(t, err)

		w := performAuthLoggingRequest(router, http.MethodPost, "/login", body, secrets)
		require.Equal(t, http.StatusUnauthorized, w.Code)

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeUnauthorized, resp.Code)
		assert.Equal(t, "trace-auth-login-401", resp.TraceID)

		logs := logBuf.String()
		assertAuthNoLogSecretLeaks(t, logs, secrets)
		assertAuthNoHTTPBodyLeaks(t, w.Body.String(), secrets, true)
		assert.Contains(t, logs, `"level":"warn"`)
		assert.Contains(t, logs, `"error_code":"UNAUTHORIZED"`)
		assert.Contains(t, logs, `"http_security_error_response"`)
	})

	t.Run("403 hard-ban evasion on /signup logs warning without leaking DeviceID or PasswordHash", func(t *testing.T) {
		logBuf.Reset()
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			q := strings.ToLower(query)
			if strings.Contains(q, "banned") {
				return test.NewMockRows([]string{"exists"}, [][]driver.Value{{true}}), nil
			}
			return test.NewMockRows([]string{"exists"}, [][]driver.Value{{false}}), nil
		}, nil)

		router := buildAuthLoggingRouter(nil, false, "", "trace-auth-signup-403", secrets)
		body, err := json.Marshal(auth_models.SignUpInput{
			Username:               "BannedDeviceUser",
			Email:                  "banned.device@numan.app",
			Phone:                  "+33633445566",
			PasswordHash:           secrets.PasswordHash,
			FirstName:              "Ban",
			LastName:               "Test",
			Birthdate:              "15051995",
			Gender:                 1,
			FirebaseInstallationID: secrets.DeviceID,
		})
		require.NoError(t, err)

		w := performAuthLoggingRequest(router, http.MethodPost, "/signup", body, secrets)
		require.Equal(t, http.StatusForbidden, w.Code)

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeUserBanned, resp.Code)
		assert.Equal(t, "trace-auth-signup-403", resp.TraceID)

		logs := logBuf.String()
		assertAuthNoLogSecretLeaks(t, logs, secrets)
		assertAuthNoHTTPBodyLeaks(t, w.Body.String(), secrets, true)
		assert.Contains(t, logs, `"signup_blocked_hard_ban_evasion"`)
		assert.Contains(t, logs, `"http_security_error_response"`)
		assert.Contains(t, logs, `"error_code":"USER_BANNED"`)
	})

	t.Run("400 validation errors across JSON and context inputs emit sanitized envelopes and zero secret leaks", func(t *testing.T) {
		router := buildAuthLoggingRouter(int64(3001), true, secrets.DeviceID, "trace-auth-400", secrets)
		cases := []struct {
			method string
			path   string
			body   []byte
		}{
			{method: http.MethodPost, path: "/signup", body: []byte(`{malformed-json`)},
			{method: http.MethodPost, path: "/login", body: []byte(`{"email":"bad"}`)},
			{method: http.MethodDelete, path: "/session/delete", body: []byte(`{}`)},
			{method: http.MethodPost, path: "/certification", body: []byte(`{"prestataire":""}`)},
		}

		for _, tc := range cases {
			logBuf.Reset()
			w := performAuthLoggingRequest(router, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "path=%s", tc.path)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-auth-400", resp.TraceID)

			logs := logBuf.String()
			assertAuthNoLogSecretLeaks(t, logs, secrets)
			assertAuthNoHTTPBodyLeaks(t, w.Body.String(), secrets, true)
			assert.Contains(t, logs, `"trace_id":"trace-auth-400"`)
			assert.Contains(t, logs, `"error_code":"INVALID_PAYLOAD"`)
		}
	})

	t.Run("404 and 409 business errors on /session/delete and /certification preserve trace_id and leak no secrets", func(t *testing.T) {
		logBuf.Reset()
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)

		router := buildAuthLoggingRouter(int64(3001), true, secrets.DeviceID, "trace-auth-404-409", secrets)
		w404 := performAuthLoggingRequest(router, http.MethodDelete, "/session/delete", []byte(`{"session_id":999991}`), secrets)
		require.Equal(t, http.StatusNotFound, w404.Code)

		var resp404 numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w404.Body.Bytes(), &resp404))
		assert.Equal(t, numan_error.CodeNotFound, resp404.Code)
		assert.Equal(t, "trace-auth-404-409", resp404.TraceID)

		// Evict any cached UsersAuth entry from earlier subtests so GetUserAuthCascade loads the mocked badge row
		_ = cache_service.InvalidateUserAuthCache(context.Background(), int64(3001))

		now := domain.NowTime()
		futureExp := now.Add(24 * time.Hour)
		badgesJSON, err := json.Marshal(auth_models.UserBadges{
			"certification_federation_francaise": {
				IssuedAt:  now,
				ExpiresAt: &futureExp,
				CertHash:  "hash-existing",
			},
		})
		require.NoError(t, err)

		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(
				[]string{
					"id", "username", "email", "email_verified", "phone", "phone_verified",
					"password_hash", "first_name", "last_name", "birthdate", "sex", "bio",
					"profile_picture_id", "grade", "location", "school", "work", "badges",
					"desactivated", "banned", "ban_reason", "ban_expires_at", "created_at", "updated_at",
					"two_factor_enabled", "two_factor_method", "totp_secret", "trust_score", "last_infraction_at",
				},
				[][]driver.Value{{
					int64(3001), "loguser", "log.audit@numan.app", true, "+33612345678", true,
					secrets.PasswordHash, "Alice", "Dupont", "2000-01-01T00:00:00Z", 1, "Bio",
					nil, 0, "Paris", nil, nil, string(badgesJSON),
					false, false, nil, nil, now, now,
					false, 0, secrets.TOTPSecret, 0.80, int64(0),
				}},
			), nil
		}, nil)

		w409 := performAuthLoggingRequest(router, http.MethodPost, "/certification", []byte(`{"prestataire":"federation_francaise","certification_id":"LIC-98765"}`), secrets)
		require.Equal(t, http.StatusConflict, w409.Code)

		var resp409 numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w409.Body.Bytes(), &resp409))
		assert.Equal(t, numan_error.CodeConflict, resp409.Code)
		assert.Equal(t, "trace-auth-404-409", resp409.TraceID)

		logs := logBuf.String()
		assertAuthNoLogSecretLeaks(t, logs, secrets)
		assertAuthNoHTTPBodyLeaks(t, w404.Body.String()+w409.Body.String(), secrets, true)
	})

	t.Run("500 internal DB error on GET /session/get and POST /login emits error log with trace_id and never leaks DSN to HTTP client", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New(secrets.DBInternal)
		}, nil)

		// Authenticated route: GET /session/get
		logBuf.Reset()
		authRouter := buildAuthLoggingRouter(int64(3001), true, secrets.DeviceID, "trace-auth-500-sess", secrets)
		wSess := performAuthLoggingRequest(authRouter, http.MethodGet, "/session/get", nil, secrets)
		require.Equal(t, http.StatusInternalServerError, wSess.Code)

		var respSess numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wSess.Body.Bytes(), &respSess))
		assert.Equal(t, numan_error.CodeDatabaseError, respSess.Code)
		assert.Equal(t, "trace-auth-500-sess", respSess.TraceID)
		assertAuthNoHTTPBodyLeaks(t, wSess.Body.String(), secrets, true)

		logsSess := logBuf.String()
		assertAuthNoLogSecretLeaks(t, logsSess, secrets)
		entriesSess := parseStructuredLogEntries(t, logsSess)
		var sawSessError bool
		for _, entry := range entriesSess {
			if entry["message"] == "http_error_response" {
				sawSessError = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-auth-500-sess", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(3001), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeDatabaseError, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawSessError, "expected http_error_response log for GET /session/get 500")

		// Public route: POST /login
		logBuf.Reset()
		pubRouter := buildAuthLoggingRouter(nil, false, "", "trace-auth-500-login", secrets)
		loginBody, err := json.Marshal(auth_models.LoginInput{
			Email:                  "db.fail@numan.app",
			PasswordHash:           secrets.PasswordHash,
			FirebaseInstallationID: secrets.DeviceID,
		})
		require.NoError(t, err)

		wLogin := performAuthLoggingRequest(pubRouter, http.MethodPost, "/login", loginBody, secrets)
		require.Equal(t, http.StatusInternalServerError, wLogin.Code)

		var respLogin numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wLogin.Body.Bytes(), &respLogin))
		assert.Equal(t, numan_error.CodeDatabaseError, respLogin.Code)
		assert.Equal(t, "trace-auth-500-login", respLogin.TraceID)
		assertAuthNoHTTPBodyLeaks(t, wLogin.Body.String(), secrets, true)

		logsLogin := logBuf.String()
		assertAuthNoLogSecretLeaks(t, logsLogin, secrets)
		entriesLogin := parseStructuredLogEntries(t, logsLogin)
		var sawLoginError bool
		for _, entry := range entriesLogin {
			if entry["message"] == "http_error_response" {
				sawLoginError = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-auth-500-login", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, numan_error.CodeDatabaseError, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawLoginError, "expected http_error_response log for POST /login 500")
	})

	t.Run("500 Redis unavailable on POST /certification emits error log with trace_id and user_id without leaking secrets", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return mockUserRows(3001, "loguser", "log.audit@numan.app", secrets.PasswordHash, false, false), nil
		}, nil)
		restoreRedis := test.DisableTestRedis(t)
		defer restoreRedis()

		logBuf.Reset()
		router := buildAuthLoggingRouter(int64(3001), true, secrets.DeviceID, "trace-auth-500-redis", secrets)
		body, err := json.Marshal(auth_models.AddCertificationInput{
			Prestataire:     "federation_francaise",
			CertificationID: "LIC-REDIS-FAIL",
		})
		require.NoError(t, err)

		w := performAuthLoggingRequest(router, http.MethodPost, "/certification", body, secrets)
		require.Equal(t, http.StatusInternalServerError, w.Code)

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeInternalError, resp.Code)
		assert.Equal(t, "trace-auth-500-redis", resp.TraceID)
		assertAuthNoHTTPBodyLeaks(t, w.Body.String(), secrets, true)

		logs := logBuf.String()
		assertAuthNoLogSecretLeaks(t, logs, secrets)
		entries := parseStructuredLogEntries(t, logs)
		var sawErrorLog bool
		for _, entry := range entries {
			if entry["message"] == "http_error_response" {
				sawErrorLog = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-auth-500-redis", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(3001), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeInternalError, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawErrorLog, "expected http_error_response log for POST /certification 500")
	})
}
