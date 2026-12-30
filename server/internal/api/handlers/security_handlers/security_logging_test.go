package security_handlers_test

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

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/security_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/security_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type securityLoggingSecrets struct {
	OldJWT      string
	MasterToken string
	XSecret     string
	HMACSig     string
	DeviceID    string
	DBInternal  string
}

func defaultSecurityLoggingSecrets(t *testing.T, userID int64) securityLoggingSecrets {
	t.Helper()
	deviceID := "SENTINEL_FIREBASE_DEVICE_ID_SEC_987654"
	oldJWT, err := pkg.GenerateToken(userID, deviceID, 3600)
	require.NoError(t, err)
	return securityLoggingSecrets{
		OldJWT:      oldJWT,
		MasterToken: "SENTINEL_MASTER_TOKEN_DO_NOT_LOG_112233",
		XSecret:     "SENTINEL_X_SECRET_RATCHET_DO_NOT_LOG_445566",
		HMACSig:     "deadbeef_SENTINEL_HMAC_SIG_DO_NOT_LOG_778899",
		DeviceID:    deviceID,
		DBInternal:  "pq: password=SENTINEL_DB_PASS_SEC host=10.0.0.99 dbname=numan",
	}
}

type syncSecurityLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncSecurityLogBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncSecurityLogBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func (s *syncSecurityLogBuffer) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf.Reset()
}

func captureSecurityTestLogger(t *testing.T) *syncSecurityLogBuffer {
	t.Helper()
	sb := &syncSecurityLogBuffer{}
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

func buildSecurityLoggingRouter(traceID string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(middleware.AccessLogMiddleware())
	r.Use(func(c *gin.Context) {
		if traceID != "" {
			c.Set(numan_log.LogKeyTraceID, traceID)
			c.Request = c.Request.WithContext(numan_log.WithTraceID(c.Request.Context(), traceID))
		}
		c.Next()
	})
	r.POST("/refresh/jwt", security_handlers.RefreshJWT)
	r.POST("/refresh/master", security_handlers.RefreshMaster)
	return r
}

func parseSecurityLogEntries(t *testing.T, logs string) []map[string]any {
	t.Helper()
	trimmed := strings.TrimSpace(logs)
	if trimmed == "" {
		return nil
	}
	var entries []map[string]any
	for _, line := range strings.Split(trimmed, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry), "invalid JSON log line: %s", line)
		entries = append(entries, entry)
	}
	return entries
}

func assertSecurityNoLogLeaks(t *testing.T, logs string, secrets securityLoggingSecrets, extraSecrets ...string) {
	t.Helper()
	candidates := []string{
		secrets.OldJWT,
		secrets.MasterToken,
		secrets.XSecret,
		secrets.HMACSig,
		secrets.DeviceID,
	}
	candidates = append(candidates, extraSecrets...)
	for _, secret := range candidates {
		if secret == "" {
			continue
		}
		assert.NotContains(t, logs, secret, "structured logs must never leak secret %q", secret)
	}
}

func assertSecurityNoHTTPBodyLeaks(t *testing.T, respBody string, secrets securityLoggingSecrets, extraForbidden ...string) {
	t.Helper()
	candidates := []string{
		secrets.OldJWT,
		secrets.XSecret,
		secrets.HMACSig,
		secrets.DeviceID,
		secrets.DBInternal,
		"SENTINEL_DB_PASS_SEC",
		"10.0.0.99",
		"JWT_SECRET",
	}
	candidates = append(candidates, extraForbidden...)
	for _, secret := range candidates {
		if secret == "" {
			continue
		}
		assert.NotContains(t, respBody, secret, "HTTP response must never leak secret %q", secret)
	}
	for _, internalLeak := range []string{
		"strconv.ParseInt",
		"sql:",
		"mongo:",
		"invalid character",
		"redis client is nil",
		"pq:",
		"token contains an invalid number of segments",
		"tombstone",
	} {
		assert.NotContains(t, respBody, internalLeak, "HTTP response must never leak internal error detail %q", internalLeak)
	}
}

func TestSecurityHandlers_NominalPaths_StructuredLogsAndZeroSecretLeaks(t *testing.T) {
	t.Setenv("JWT_SECRET", "test-jwt-secret-security-logging-200")
	_ = test.SetupTestRedis(t)
	t.Cleanup(test.ResetCollections())
	require.NoError(t, pkg.InitSnowflake(1))

	logBuf := captureSecurityTestLogger(t)
	const userID = int64(7101)
	secrets := defaultSecurityLoggingSecrets(t, userID)

	t.Run("POST /refresh/jwt 200 OK logs trace_id without leaking JWT, MasterToken, X-Secret, HMAC or DeviceID", func(t *testing.T) {
		logBuf.Reset()
		sess := makeTestSession(9201, userID, secrets.DeviceID, secrets.MasterToken, secrets.XSecret)
		require.NoError(t, cache_service.SetSessionInCache(context.Background(), sess))

		router := buildSecurityLoggingRouter("trace-sec-jwt-200")
		body := []byte(`{}`)
		ts := nowTimestampStr(t)
		req := httptest.NewRequest(http.MethodPost, "/refresh/jwt", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+secrets.OldJWT)
		req.Header.Set("X-Secret", secrets.XSecret)
		req.Header.Set("X-Timestamp", ts)
		reqSig := signSecurityRequest(req, body, ts, secrets.XSecret)
		req.Header.Set("X-Signature", reqSig)
		req.RemoteAddr = "198.51.100.10:50000"

		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		respSig := w.Header().Get("X-Signature")
		assert.NotEmpty(t, respSig)
		assert.NotEmpty(t, w.Header().Get("X-Timestamp"))

		var resp security_models.RefreshJWTResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.NotEmpty(t, resp.Token)
		assert.NotEqual(t, secrets.OldJWT, resp.Token)

		logs := logBuf.String()
		assertSecurityNoLogLeaks(t, logs, secrets, reqSig, respSig, resp.Token)
		assertSecurityNoHTTPBodyLeaks(t, w.Body.String(), secrets, secrets.MasterToken, reqSig, respSig)

		entries := parseSecurityLogEntries(t, logs)
		var sawCompleted bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawCompleted = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-sec-jwt-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, http.MethodPost, entry[numan_log.LogKeyMethod])
				assert.Equal(t, "/refresh/jwt", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawCompleted, "expected http_request_completed structured log for POST /refresh/jwt")
	})

	t.Run("POST /refresh/master 200 OK logs trace_id without leaking secrets", func(t *testing.T) {
		logBuf.Reset()
		now := domain.NowTime().UTC()
		_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(
				[]string{"id", "user_id", "master_token", "firebase_installation_id", "device_info", "ip_history", "created_at", "expires_at"},
				[][]driver.Value{{
					int64(9202), userID, secrets.MasterToken, secrets.DeviceID, []byte(`{}`), `{}`,
					domain.TimeToMillis(now), domain.TimeToMillis(now.Add(24 * time.Hour)),
				}},
			), nil
		}, nil)
		t.Cleanup(dbCleanup)

		sess := makeTestSession(9202, userID, secrets.DeviceID, secrets.MasterToken, secrets.XSecret)
		require.NoError(t, cache_service.SetSessionInCache(context.Background(), sess))

		router := buildSecurityLoggingRouter("trace-sec-master-200")
		body, err := json.Marshal(security_models.RefreshMasterInput{
			UserID:      userID,
			MasterToken: secrets.MasterToken,
			Username:    "alice_sec",
		})
		require.NoError(t, err)

		ts := nowTimestampStr(t)
		req := httptest.NewRequest(http.MethodPost, "/refresh/master", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+secrets.OldJWT)
		req.Header.Set("X-Timestamp", ts)
		reqSig := signSecurityRequest(req, body, ts, secrets.MasterToken)
		req.Header.Set("X-Signature", reqSig)
		req.RemoteAddr = "198.51.100.11:50001"

		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		respSig := w.Header().Get("X-Signature")
		assert.NotEmpty(t, respSig)

		var resp security_models.RefreshMasterResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.NotEmpty(t, resp.MasterToken)
		assert.NotEmpty(t, resp.Token)
		assert.NotEqual(t, secrets.MasterToken, resp.MasterToken)

		logs := logBuf.String()
		assertSecurityNoLogLeaks(t, logs, secrets, reqSig, respSig, resp.MasterToken, resp.Token)
		assertSecurityNoHTTPBodyLeaks(t, w.Body.String(), secrets, secrets.MasterToken, reqSig, respSig)

		entries := parseSecurityLogEntries(t, logs)
		var sawCompleted bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawCompleted = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-sec-master-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, http.MethodPost, entry[numan_log.LogKeyMethod])
				assert.Equal(t, "/refresh/master", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawCompleted, "expected http_request_completed structured log for POST /refresh/master")
	})

	t.Run("POST /refresh/master 200 OK (L3 Postgres fallback) heals L1/L2 without leaking secrets", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		logBuf.Reset()

		const l3UserID = int64(7102)
		now := domain.NowTime().UTC()
		_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(
				[]string{"id", "user_id", "master_token", "firebase_installation_id", "device_info", "ip_history", "created_at", "expires_at"},
				[][]driver.Value{{
					int64(9203), l3UserID, secrets.MasterToken, secrets.DeviceID, []byte(`{}`), `{}`,
					domain.TimeToMillis(now), domain.TimeToMillis(now.Add(24 * time.Hour)),
				}},
			), nil
		}, nil)
		t.Cleanup(dbCleanup)

		router := buildSecurityLoggingRouter("trace-sec-master-l3-200")
		body, err := json.Marshal(security_models.RefreshMasterInput{
			UserID:      l3UserID,
			MasterToken: secrets.MasterToken,
			Username:    "alice_l3",
		})
		require.NoError(t, err)

		ts := nowTimestampStr(t)
		req := httptest.NewRequest(http.MethodPost, "/refresh/master", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+secrets.OldJWT)
		req.Header.Set("X-Timestamp", ts)
		reqSig := signSecurityRequest(req, body, ts, secrets.MasterToken)
		req.Header.Set("X-Signature", reqSig)

		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		var resp security_models.RefreshMasterResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))

		logs := logBuf.String()
		assertSecurityNoLogLeaks(t, logs, secrets, reqSig, w.Header().Get("X-Signature"), resp.MasterToken, resp.Token)
		assertSecurityNoHTTPBodyLeaks(t, w.Body.String(), secrets, secrets.MasterToken, reqSig)
		assert.Contains(t, logs, `"trace_id":"trace-sec-master-l3-200"`)
		assert.Contains(t, logs, `"http_request_completed"`)
	})
}

func TestSecurityHandlers_ErrorPaths_StructuredLogsAndZeroSecretLeaks(t *testing.T) {
	t.Setenv("JWT_SECRET", "test-jwt-secret-security-logging-err")
	_ = test.SetupTestRedis(t)
	t.Cleanup(test.ResetCollections())
	require.NoError(t, pkg.InitSnowflake(1))

	logBuf := captureSecurityTestLogger(t)
	const userID = int64(7201)
	secrets := defaultSecurityLoggingSecrets(t, userID)

	// Note: POST /refresh/jwt and POST /refresh/master are mounted as public cryptographic routes in
	// routes.go (lines 98-99) without JWTMiddleware, so credential/validation failures map to 400/403/404/500.

	t.Run("400 validation and header errors on both routes emit debug logs with trace_id and zero secret leaks", func(t *testing.T) {
		badSubJWT := makeTestJWT(t, jwt.MapClaims{"sub": "not-an-int", "dev": secrets.DeviceID})
		missingDevJWT := makeTestJWT(t, jwt.MapClaims{"sub": "7201"})

		cases := []struct {
			name    string
			path    string
			traceID string
			body    []byte
			headers map[string]string
		}{
			{
				name:    "refresh_jwt_missing_headers",
				path:    "/refresh/jwt",
				traceID: "trace-sec-400-jwt-hdr",
				body:    []byte(`{}`),
				headers: map[string]string{
					"Authorization": "Bearer " + secrets.OldJWT,
				},
			},
			{
				name:    "refresh_jwt_malformed_jwt",
				path:    "/refresh/jwt",
				traceID: "trace-sec-400-jwt-malformed",
				body:    []byte(`{}`),
				headers: map[string]string{
					"Authorization": "Bearer malformed-not-jwt",
					"X-Secret":      secrets.XSecret,
					"X-Signature":   secrets.HMACSig,
					"X-Timestamp":   "1700000000",
				},
			},
			{
				name:    "refresh_jwt_invalid_subject",
				path:    "/refresh/jwt",
				traceID: "trace-sec-400-jwt-sub",
				body:    []byte(`{}`),
				headers: map[string]string{
					"Authorization": "Bearer " + badSubJWT,
					"X-Secret":      secrets.XSecret,
					"X-Signature":   secrets.HMACSig,
					"X-Timestamp":   "1700000000",
				},
			},
			{
				name:    "refresh_jwt_missing_device_id",
				path:    "/refresh/jwt",
				traceID: "trace-sec-400-jwt-dev",
				body:    []byte(`{}`),
				headers: map[string]string{
					"Authorization": "Bearer " + missingDevJWT,
					"X-Secret":      secrets.XSecret,
					"X-Signature":   secrets.HMACSig,
					"X-Timestamp":   "1700000000",
				},
			},
			{
				name:    "refresh_master_empty_body",
				path:    "/refresh/master",
				traceID: "trace-sec-400-master-empty",
				body:    nil,
				headers: map[string]string{
					"Authorization": "Bearer " + secrets.OldJWT,
					"X-Signature":   secrets.HMACSig,
					"X-Timestamp":   "1700000000",
				},
			},
			{
				name:    "refresh_master_malformed_json",
				path:    "/refresh/master",
				traceID: "trace-sec-400-master-json",
				body:    []byte(`{bad-json`),
				headers: map[string]string{
					"Authorization": "Bearer " + secrets.OldJWT,
					"X-Signature":   secrets.HMACSig,
					"X-Timestamp":   "1700000000",
				},
			},
			{
				name:    "refresh_master_invalid_payload",
				path:    "/refresh/master",
				traceID: "trace-sec-400-master-val",
				body:    []byte(`{"id_user":-5,"master_token":"` + secrets.MasterToken + `","username":"alice"}`),
				headers: map[string]string{
					"Authorization": "Bearer " + secrets.OldJWT,
					"X-Signature":   secrets.HMACSig,
					"X-Timestamp":   "1700000000",
				},
			},
			{
				name:    "refresh_master_missing_hmac_headers",
				path:    "/refresh/master",
				traceID: "trace-sec-400-master-hdr",
				body:    []byte(`{"id_user":7201,"master_token":"` + secrets.MasterToken + `","username":"alice"}`),
				headers: map[string]string{
					"Authorization": "Bearer " + secrets.OldJWT,
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				logBuf.Reset()
				router := buildSecurityLoggingRouter(tc.traceID)
				req := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(tc.body))
				req.Header.Set("Content-Type", "application/json")
				for k, v := range tc.headers {
					req.Header.Set(k, v)
				}

				w := httptest.NewRecorder()
				router.ServeHTTP(w, req)

				require.Equal(t, http.StatusBadRequest, w.Code)
				var resp numan_error.PublicErrorResponse
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
				assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
				assert.Equal(t, tc.traceID, resp.TraceID)

				logs := logBuf.String()
				assertSecurityNoLogLeaks(t, logs, secrets, badSubJWT, missingDevJWT)
				assertSecurityNoHTTPBodyLeaks(t, w.Body.String(), secrets, secrets.MasterToken, badSubJWT, missingDevJWT)

				entries := parseSecurityLogEntries(t, logs)
				var sawClientErr bool
				for _, entry := range entries {
					assert.Equal(t, tc.traceID, entry[numan_log.LogKeyTraceID])
					if entry["message"] == "http_client_error_response" {
						sawClientErr = true
						assert.Equal(t, "debug", entry["level"])
						assert.Equal(t, numan_error.CodeInvalidPayload, entry[numan_log.LogKeyErrorCode])
						assert.Equal(t, float64(http.StatusBadRequest), entry[numan_log.LogKeyHTTPStatus])
					}
				}
				assert.True(t, sawClientErr, "expected http_client_error_response log")
			})
		}
	})

	t.Run("403 security rejections emit warn logs with trace_id and zero secret leaks", func(t *testing.T) {
		t.Run("refresh_jwt_invalid_hmac", func(t *testing.T) {
			logBuf.Reset()
			router := buildSecurityLoggingRouter("trace-sec-403-jwt-hmac")
			req := httptest.NewRequest(http.MethodPost, "/refresh/jwt", bytes.NewBufferString(`{}`))
			req.Header.Set("Authorization", "Bearer "+secrets.OldJWT)
			req.Header.Set("X-Secret", secrets.XSecret)
			req.Header.Set("X-Timestamp", nowTimestampStr(t))
			req.Header.Set("X-Signature", secrets.HMACSig)

			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			require.Equal(t, http.StatusForbidden, w.Code)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeForbidden, resp.Code)
			assert.Equal(t, "trace-sec-403-jwt-hmac", resp.TraceID)

			logs := logBuf.String()
			assertSecurityNoLogLeaks(t, logs, secrets)
			assertSecurityNoHTTPBodyLeaks(t, w.Body.String(), secrets, secrets.MasterToken)
			assert.Contains(t, logs, `"level":"warn"`)
			assert.Contains(t, logs, `"http_security_error_response"`)
			assert.Contains(t, logs, `"error_code":"FORBIDDEN_ACCESS"`)
		})

		t.Run("refresh_jwt_revoked_session_tombstone", func(t *testing.T) {
			logBuf.Reset()
			require.NoError(t, redis.SessionBlacklist.SetPrimitive(context.Background(), "7201:"+secrets.DeviceID, "1"))

			router := buildSecurityLoggingRouter("trace-sec-403-jwt-revoked")
			body := []byte(`{}`)
			ts := nowTimestampStr(t)
			req := httptest.NewRequest(http.MethodPost, "/refresh/jwt", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+secrets.OldJWT)
			req.Header.Set("X-Secret", secrets.XSecret)
			req.Header.Set("X-Timestamp", ts)
			reqSig := signSecurityRequest(req, body, ts, secrets.XSecret)
			req.Header.Set("X-Signature", reqSig)

			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			require.Equal(t, http.StatusForbidden, w.Code)
			logs := logBuf.String()
			assertSecurityNoLogLeaks(t, logs, secrets, reqSig)
			assertSecurityNoHTTPBodyLeaks(t, w.Body.String(), secrets, secrets.MasterToken, reqSig)
			assert.Contains(t, logs, `"http_security_error_response"`)
		})

		t.Run("refresh_jwt_ratchet_desync", func(t *testing.T) {
			_ = test.SetupTestRedis(t)
			logBuf.Reset()
			sess := makeTestSession(9301, userID, secrets.DeviceID, secrets.MasterToken, "expected-server-secret-different")
			require.NoError(t, cache_service.SetSessionInCache(context.Background(), sess))

			router := buildSecurityLoggingRouter("trace-sec-403-jwt-desync")
			body := []byte(`{}`)
			ts := nowTimestampStr(t)
			req := httptest.NewRequest(http.MethodPost, "/refresh/jwt", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+secrets.OldJWT)
			req.Header.Set("X-Secret", secrets.XSecret)
			req.Header.Set("X-Timestamp", ts)
			reqSig := signSecurityRequest(req, body, ts, secrets.XSecret)
			req.Header.Set("X-Signature", reqSig)

			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			require.Equal(t, http.StatusForbidden, w.Code)
			logs := logBuf.String()
			assertSecurityNoLogLeaks(t, logs, secrets, reqSig, "expected-server-secret-different")
			assertSecurityNoHTTPBodyLeaks(t, w.Body.String(), secrets, secrets.MasterToken, reqSig, "expected-server-secret-different")
			assert.Contains(t, logs, `"http_security_error_response"`)
		})

		t.Run("refresh_master_session_not_found_and_invalid_hmac", func(t *testing.T) {
			_ = test.SetupTestRedis(t)
			_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
				return test.NewMockRows([]string{}, nil), nil
			}, nil)
			t.Cleanup(dbCleanup)

			// Session not found -> 403
			logBuf.Reset()
			router := buildSecurityLoggingRouter("trace-sec-403-master-nosess")
			body := []byte(`{"id_user":7201,"master_token":"` + secrets.MasterToken + `","username":"alice"}`)
			ts := nowTimestampStr(t)
			req := httptest.NewRequest(http.MethodPost, "/refresh/master", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+secrets.OldJWT)
			req.Header.Set("X-Timestamp", ts)
			reqSig := signSecurityRequest(req, body, ts, secrets.MasterToken)
			req.Header.Set("X-Signature", reqSig)

			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			require.Equal(t, http.StatusForbidden, w.Code)

			logs := logBuf.String()
			assertSecurityNoLogLeaks(t, logs, secrets, reqSig)
			assertSecurityNoHTTPBodyLeaks(t, w.Body.String(), secrets, secrets.MasterToken, reqSig)
			assert.Contains(t, logs, `"http_security_error_response"`)

			// Invalid HMAC with L3 session hit -> reaches CheckHMAC and returns 403
			logBuf.Reset()
			now := domain.NowTime().UTC()
			_, dbCleanupHMAC := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
				return test.NewMockRows(
					[]string{"id", "user_id", "master_token", "firebase_installation_id", "device_info", "ip_history", "created_at", "expires_at"},
					[][]driver.Value{{
						int64(9302), userID, secrets.MasterToken, secrets.DeviceID, []byte(`{}`), `{}`,
						domain.TimeToMillis(now), domain.TimeToMillis(now.Add(24 * time.Hour)),
					}},
				), nil
			}, nil)
			t.Cleanup(dbCleanupHMAC)

			routerBadHMAC := buildSecurityLoggingRouter("trace-sec-403-master-hmac")
			reqBad := httptest.NewRequest(http.MethodPost, "/refresh/master", bytes.NewReader(body))
			reqBad.Header.Set("Content-Type", "application/json")
			reqBad.Header.Set("Authorization", "Bearer "+secrets.OldJWT)
			reqBad.Header.Set("X-Timestamp", ts)
			reqBad.Header.Set("X-Signature", secrets.HMACSig)

			wBad := httptest.NewRecorder()
			routerBadHMAC.ServeHTTP(wBad, reqBad)
			require.Equal(t, http.StatusForbidden, wBad.Code)
			var respBad numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wBad.Body.Bytes(), &respBad))
			assert.Contains(t, respBad.Error, "Signature HMAC invalide")

			logsBad := logBuf.String()
			assertSecurityNoLogLeaks(t, logsBad, secrets)
			assertSecurityNoHTTPBodyLeaks(t, wBad.Body.String(), secrets, secrets.MasterToken)
			assert.Contains(t, logsBad, `"http_security_error_response"`)
		})
	})

	t.Run("404 session not found across L1/L2/L3 on POST /refresh/jwt emits structured log without leaking secrets", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{}, nil), nil
		}, nil)
		t.Cleanup(dbCleanup)

		logBuf.Reset()
		router := buildSecurityLoggingRouter("trace-sec-404-jwt")
		body := []byte(`{}`)
		ts := nowTimestampStr(t)
		req := httptest.NewRequest(http.MethodPost, "/refresh/jwt", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+secrets.OldJWT)
		req.Header.Set("X-Secret", secrets.XSecret)
		req.Header.Set("X-Timestamp", ts)
		reqSig := signSecurityRequest(req, body, ts, secrets.XSecret)
		req.Header.Set("X-Signature", reqSig)

		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		require.Equal(t, http.StatusNotFound, w.Code, "body=%s", w.Body.String())
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeNotFound, resp.Code)
		assert.Equal(t, "trace-sec-404-jwt", resp.TraceID)

		logs := logBuf.String()
		assertSecurityNoLogLeaks(t, logs, secrets, reqSig)
		assertSecurityNoHTTPBodyLeaks(t, w.Body.String(), secrets, secrets.MasterToken, reqSig)
		assert.Contains(t, logs, `"trace_id":"trace-sec-404-jwt"`)
		assert.Contains(t, logs, `"error_code":"RESOURCE_NOT_FOUND"`)
		assert.Contains(t, logs, `"http_client_error_response"`)
	})

	t.Run("500 internal errors (JWT_SECRET missing, Postgres DSN failure, Redis unavailable) emit error logs with trace_id and zero secret/DSN leaks", func(t *testing.T) {
		t.Run("refresh_jwt_missing_jwt_secret", func(t *testing.T) {
			t.Setenv("JWT_SECRET", "")
			logBuf.Reset()

			router := buildSecurityLoggingRouter("trace-sec-500-jwt-env")
			body := []byte(`{}`)
			ts := nowTimestampStr(t)
			req := httptest.NewRequest(http.MethodPost, "/refresh/jwt", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+secrets.OldJWT)
			req.Header.Set("X-Secret", secrets.XSecret)
			req.Header.Set("X-Timestamp", ts)
			reqSig := signSecurityRequest(req, body, ts, secrets.XSecret)
			req.Header.Set("X-Signature", reqSig)

			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			require.Equal(t, http.StatusInternalServerError, w.Code)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInternalError, resp.Code)
			assert.Equal(t, "trace-sec-500-jwt-env", resp.TraceID)

			logs := logBuf.String()
			assertSecurityNoLogLeaks(t, logs, secrets, reqSig)
			assertSecurityNoHTTPBodyLeaks(t, w.Body.String(), secrets, secrets.MasterToken, reqSig)
			assert.Contains(t, logs, `"level":"error"`)
			assert.Contains(t, logs, `"http_error_response"`)
		})

		t.Run("refresh_jwt_internal_postgres_dsn_error", func(t *testing.T) {
			_ = test.SetupTestRedis(t)
			_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
				return nil, numan_error.New(secrets.DBInternal)
			}, nil)
			t.Cleanup(dbCleanup)

			logBuf.Reset()
			router := buildSecurityLoggingRouter("trace-sec-500-jwt-db")
			body := []byte(`{}`)
			ts := nowTimestampStr(t)
			req := httptest.NewRequest(http.MethodPost, "/refresh/jwt", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+secrets.OldJWT)
			req.Header.Set("X-Secret", secrets.XSecret)
			req.Header.Set("X-Timestamp", ts)
			reqSig := signSecurityRequest(req, body, ts, secrets.XSecret)
			req.Header.Set("X-Signature", reqSig)

			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			require.Equal(t, http.StatusInternalServerError, w.Code)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeDatabaseError, resp.Code)
			assert.Equal(t, "trace-sec-500-jwt-db", resp.TraceID)

			logs := logBuf.String()
			assertSecurityNoLogLeaks(t, logs, secrets, reqSig)
			assertSecurityNoHTTPBodyLeaks(t, w.Body.String(), secrets, secrets.MasterToken, reqSig)

			entries := parseSecurityLogEntries(t, logs)
			var sawErr bool
			for _, entry := range entries {
				if entry["message"] == "http_error_response" {
					sawErr = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, "trace-sec-500-jwt-db", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, numan_error.CodeDatabaseError, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawErr, "expected http_error_response log for POST /refresh/jwt DB error")
		})

		t.Run("refresh_jwt_redis_unavailable", func(t *testing.T) {
			restoreRedis := test.DisableTestRedis(t)
			defer restoreRedis()

			logBuf.Reset()
			router := buildSecurityLoggingRouter("trace-sec-500-jwt-redis")
			body := []byte(`{}`)
			ts := nowTimestampStr(t)
			req := httptest.NewRequest(http.MethodPost, "/refresh/jwt", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+secrets.OldJWT)
			req.Header.Set("X-Secret", secrets.XSecret)
			req.Header.Set("X-Timestamp", ts)
			reqSig := signSecurityRequest(req, body, ts, secrets.XSecret)
			req.Header.Set("X-Signature", reqSig)

			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			// NL-10 fail-closed: when Redis Core is unavailable, security check MUST reject with 503.
			require.Equal(t, http.StatusServiceUnavailable, w.Code)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeServiceUnavailable, resp.Code)
			assert.Equal(t, "trace-sec-500-jwt-redis", resp.TraceID)

			logs := logBuf.String()
			assertSecurityNoLogLeaks(t, logs, secrets, reqSig)
			assertSecurityNoHTTPBodyLeaks(t, w.Body.String(), secrets, secrets.MasterToken, reqSig)
			assert.Contains(t, logs, `"http_error_response"`)
		})

		t.Run("refresh_master_missing_jwt_secret", func(t *testing.T) {
			_ = test.SetupTestRedis(t)
			t.Setenv("JWT_SECRET", "")
			now := domain.NowTime().UTC()
			_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
				return test.NewMockRows(
					[]string{"id", "user_id", "master_token", "firebase_installation_id", "device_info", "ip_history", "created_at", "expires_at"},
					[][]driver.Value{{
						int64(9401), userID, secrets.MasterToken, secrets.DeviceID, []byte(`{}`), `{}`,
						domain.TimeToMillis(now), domain.TimeToMillis(now.Add(24 * time.Hour)),
					}},
				), nil
			}, nil)
			t.Cleanup(dbCleanup)

			logBuf.Reset()
			router := buildSecurityLoggingRouter("trace-sec-500-master-env")
			body, err := json.Marshal(security_models.RefreshMasterInput{
				UserID:      userID,
				MasterToken: secrets.MasterToken,
				Username:    "alice",
			})
			require.NoError(t, err)
			ts := nowTimestampStr(t)
			req := httptest.NewRequest(http.MethodPost, "/refresh/master", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+secrets.OldJWT)
			req.Header.Set("X-Timestamp", ts)
			reqSig := signSecurityRequest(req, body, ts, secrets.MasterToken)
			req.Header.Set("X-Signature", reqSig)

			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			require.Equal(t, http.StatusInternalServerError, w.Code)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInternalError, resp.Code)
			assert.Equal(t, "trace-sec-500-master-env", resp.TraceID)

			logs := logBuf.String()
			assertSecurityNoLogLeaks(t, logs, secrets, reqSig)
			assertSecurityNoHTTPBodyLeaks(t, w.Body.String(), secrets, secrets.MasterToken, reqSig)
			assert.Contains(t, logs, `"http_error_response"`)
		})

		t.Run("refresh_master_l3_hit_with_redis_unavailable_logs_warn_and_500_without_leaks", func(t *testing.T) {
			now := domain.NowTime().UTC()
			_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
				return test.NewMockRows(
					[]string{"id", "user_id", "master_token", "firebase_installation_id", "device_info", "ip_history", "created_at", "expires_at"},
					[][]driver.Value{{
						int64(9402), userID, secrets.MasterToken, secrets.DeviceID, []byte(`{}`), `{}`,
						domain.TimeToMillis(now), domain.TimeToMillis(now.Add(24 * time.Hour)),
					}},
				), nil
			}, nil)
			t.Cleanup(dbCleanup)
			restoreRedis := test.DisableTestRedis(t)
			defer restoreRedis()

			logBuf.Reset()
			router := buildSecurityLoggingRouter("trace-sec-500-master-redis")
			body, err := json.Marshal(security_models.RefreshMasterInput{
				UserID:      userID,
				MasterToken: secrets.MasterToken,
				Username:    "alice",
			})
			require.NoError(t, err)
			ts := nowTimestampStr(t)
			req := httptest.NewRequest(http.MethodPost, "/refresh/master", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+secrets.OldJWT)
			req.Header.Set("X-Timestamp", ts)
			reqSig := signSecurityRequest(req, body, ts, secrets.MasterToken)
			req.Header.Set("X-Signature", reqSig)

			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			// NL-10 fail-closed: when Redis Core is unavailable, RefreshMaster MUST fail closed with 503
			// before reading or promoting any session.
			require.Equal(t, http.StatusServiceUnavailable, w.Code)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeServiceUnavailable, resp.Code)
			assert.Equal(t, "trace-sec-500-master-redis", resp.TraceID)

			logs := logBuf.String()
			assertSecurityNoLogLeaks(t, logs, secrets, reqSig)
			assertSecurityNoHTTPBodyLeaks(t, w.Body.String(), secrets, secrets.MasterToken, reqSig)
			assert.Contains(t, logs, `"http_error_response"`)
		})

		t.Run("refresh_master_postgres_dsn_error_never_leaks_dsn", func(t *testing.T) {
			_ = test.SetupTestRedis(t)
			_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
				return nil, numan_error.New(secrets.DBInternal)
			}, nil)
			t.Cleanup(dbCleanup)

			logBuf.Reset()
			router := buildSecurityLoggingRouter("trace-sec-403-master-dberr")
			body, err := json.Marshal(security_models.RefreshMasterInput{
				UserID:      userID,
				MasterToken: secrets.MasterToken,
				Username:    "alice",
			})
			require.NoError(t, err)
			ts := nowTimestampStr(t)
			req := httptest.NewRequest(http.MethodPost, "/refresh/master", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+secrets.OldJWT)
			req.Header.Set("X-Timestamp", ts)
			reqSig := signSecurityRequest(req, body, ts, secrets.MasterToken)
			req.Header.Set("X-Signature", reqSig)

			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			require.Equal(t, http.StatusForbidden, w.Code)
			logs := logBuf.String()
			assertSecurityNoLogLeaks(t, logs, secrets, reqSig)
			assertSecurityNoHTTPBodyLeaks(t, w.Body.String(), secrets, secrets.MasterToken, reqSig)
		})
	})
}
