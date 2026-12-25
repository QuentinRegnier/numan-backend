package gdpr_handlers

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/gdpr_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type gdprTestSecrets struct {
	JWT        string
	HMACSig    string
	HMACSecret string
	Password   string
	TOTP       string
	DeviceID   string
	DBInternal string
}

func defaultGDPRTestSecrets() gdprTestSecrets {
	return gdprTestSecrets{
		JWT:        "eyJhbGciOiJIUzI1NiJ9.SENTINEL_GDPR_JWT_TOKEN.sig",
		HMACSig:    "SENTINEL_GDPR_HMAC_SIG_9988776655",
		HMACSecret: "SENTINEL_GDPR_HMAC_SECRET_XYZ_123",
		Password:   "SENTINEL_GDPR_PASSWORD_HASH_BCRYPT",
		TOTP:       "SENTINEL_GDPR_TOTP_BASE32_SECRET",
		DeviceID:   "SENTINEL_GDPR_FIREBASE_DEVICE_ID_001",
		DBInternal: "pq: password=SENTINEL_GDPR_DB_PASS host=10.0.0.99 sslmode=disable",
	}
}

func captureGDPRTestLogger(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	origLog := logger.Log
	origLevel := zerolog.GlobalLevel()
	zerolog.SetGlobalLevel(zerolog.DebugLevel)
	logger.Log = zerolog.New(&buf)
	t.Cleanup(func() {
		logger.Log = origLog
		zerolog.SetGlobalLevel(origLevel)
	})
	return &buf
}

func buildGDPRLoggingRouter(userIDVal any, hasUser bool, traceID string, secrets gdprTestSecrets) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(middleware.AccessLogMiddleware())
	r.Use(func(c *gin.Context) {
		if traceID != "" {
			c.Set(numan_log.LogKeyTraceID, traceID)
			c.Request = c.Request.WithContext(numan_log.WithTraceID(c.Request.Context(), traceID))
		}
		if hasUser {
			c.Set("userID", userIDVal)
			if id, ok := userIDVal.(int64); ok && id > 0 {
				c.Request = c.Request.WithContext(numan_log.WithUserID(c.Request.Context(), id))
			}
		}
		c.Set("firebaseInstallationID", secrets.DeviceID)
		c.Set("hmac_secret", secrets.HMACSecret)
		c.Next()
	})
	r.DELETE("/users/me", RequestAccountDeletionHandler)
	r.POST("/users/me/delete-request", RequestAccountDeletionHandler)
	r.POST("/users/me/cancel-deletion", CancelAccountDeletionHandler)
	r.GET("/users/me/deletion-status", GetDeletionStatusHandler)
	return r
}

func performGDPRRequest(r *gin.Engine, method, path string, body []byte, secrets gdprTestSecrets) *httptest.ResponseRecorder {
	var bodyReader *bytes.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	} else {
		bodyReader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, bodyReader)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+secrets.JWT)
	req.Header.Set("X-Signature", secrets.HMACSig)
	req.Header.Set("X-Secret", secrets.HMACSecret)
	req.Header.Set("X-Device-ID", secrets.DeviceID)
	req.Header.Set("X-Password-Hash", secrets.Password)
	req.Header.Set("X-TOTP-Secret", secrets.TOTP)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func mockGDPRUserRowsWithSecrets(userID int64, secrets gdprTestSecrets) driver.Rows {
	now := time.Now().UTC()
	cols := []string{
		"id", "username", "email", "email_verified", "phone", "phone_verified",
		"password_hash", "first_name", "last_name", "birthdate", "sex", "bio",
		"profile_picture_id", "grade", "location", "school", "work", "badges",
		"desactivated", "banned", "ban_reason", "ban_expires_at", "created_at", "updated_at",
		"two_factor_enabled", "two_factor_method", "totp_secret",
		"trust_score", "last_infraction_at",
	}
	return test.NewMockRows(cols, [][]driver.Value{{
		userID, "bob", "bob@numan.test", true, "+33600000001", true,
		secrets.Password, "Bob", "Martin", "1992-05-05T00:00:00Z", int64(0), "",
		nil, int64(0), "", "", "", []byte("{}"),
		false, false, nil, nil, now, now,
		false, int64(0), secrets.TOTP,
		float64(1.0), int64(0),
	}})
}

func mockGDPRSessionRowsWithSecrets(userID int64, secrets gdprTestSecrets) driver.Rows {
	now := time.Now().UTC()
	cols := []string{
		"id", "user_id", "master_token", "firebase_installation_id",
		"device_info", "ip_history", "created_at", "expires_at",
	}
	return test.NewMockRows(cols, [][]driver.Value{{
		int64(9001), userID, secrets.JWT, secrets.DeviceID,
		[]byte(`{"model":"Pixel"}`), nil, now, now.Add(24 * time.Hour),
	}})
}

func mockGDPRErasureRows(userID int64, state string, graceUntilMs int64) driver.Rows {
	nowMs := domain.NowMillis()
	cols := []string{
		"id", "user_id", "email_sha256", "request_type", "state", "grace_until_ms", "requested_by",
		"reason", "progress_json", "report_json", "last_error", "created_at", "updated_at", "completed_at",
	}
	return test.NewMockRows(cols, [][]driver.Value{{
		int64(77), userID, strings.Repeat("a", 64), int64(0), state, graceUntilMs, userID,
		"", []byte(`{}`), []byte(`{}`), "", nowMs, nowMs, int64(0),
	}})
}

func assertGDPRNoSecretLeaks(t *testing.T, logs string, respBody string, secrets gdprTestSecrets) {
	t.Helper()
	for _, secret := range []string{
		secrets.JWT,
		secrets.HMACSig,
		secrets.HMACSecret,
		secrets.Password,
		secrets.TOTP,
		secrets.DeviceID,
	} {
		assert.NotContains(t, logs, secret, "structured logs must never leak secret %q", secret)
		assert.NotContains(t, respBody, secret, "HTTP response must never leak secret %q", secret)
	}
	for _, internalLeak := range []string{
		secrets.DBInternal,
		"pq:",
		"strconv.ParseInt",
		"struct {}",
		"invalid character",
		"clé 'userID' introuvable",
	} {
		assert.NotContains(t, respBody, internalLeak, "HTTP response must never leak internal error detail %q", internalLeak)
	}
}

func parseGDPRLogLines(t *testing.T, logs string) []map[string]any {
	t.Helper()
	var entries []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry))
		entries = append(entries, entry)
	}
	return entries
}

func TestGDPRHandlers_NominalStructuredLoggingAndZeroSecretLeaks(t *testing.T) {
	test.SetupTestRedis(t)
	logBuf := captureGDPRTestLogger(t)
	secrets := defaultGDPRTestSecrets()

	t.Run("DELETE /users/me and POST /users/me/delete-request emit structured logs and leak no secrets", func(t *testing.T) {
		for _, tc := range []struct {
			method  string
			path    string
			traceID string
		}{
			{method: http.MethodDelete, path: "/users/me", traceID: "trace-gdpr-del-200"},
			{method: http.MethodPost, path: "/users/me/delete-request", traceID: "trace-gdpr-alias-200"},
		} {
			test.SetupMockDB(t,
				func(query string, args []driver.NamedValue) (driver.Rows, error) {
					if strings.Contains(query, "auth.func_load_user") {
						return mockGDPRUserRowsWithSecrets(42, secrets), nil
					}
					if strings.Contains(query, "auth.func_load_sessions") {
						return mockGDPRSessionRowsWithSecrets(42, secrets), nil
					}
					return test.NewMockRows(nil, nil), nil
				},
				func(query string, args []driver.NamedValue) (driver.Result, error) {
					return driver.RowsAffected(1), nil
				},
			)

			logBuf.Reset()
			router := buildGDPRLoggingRouter(int64(42), true, tc.traceID, secrets)
			body := []byte(`{"password_hash":"` + secrets.Password + `","acknowledge_dm_retention":true,"reason":"leaving"}`)
			w := performGDPRRequest(router, tc.method, tc.path, body, secrets)
			require.Equal(t, http.StatusOK, w.Code)

			var out gdpr_models.DeleteAccountRequestOutput
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
			assert.Greater(t, out.RequestID, int64(0))
			assert.GreaterOrEqual(t, out.SessionsRevoked, 1)

			logs := logBuf.String()
			assertGDPRNoSecretLeaks(t, logs, w.Body.String(), secrets)

			entries := parseGDPRLogLines(t, logs)
			var sawServiceInfo, sawHTTPCompleted bool
			for _, entry := range entries {
				assert.Equal(t, tc.traceID, entry[numan_log.LogKeyTraceID])
				switch entry["message"] {
				case "gdpr_account_deletion_requested":
					sawServiceInfo = true
					assert.Equal(t, "info", entry["level"])
					assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
					assert.Equal(t, float64(42), entry[numan_log.LogKeyTargetUserID])
				case "http_request_completed":
					sawHTTPCompleted = true
					assert.Equal(t, "info", entry["level"])
					assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
					assert.Equal(t, tc.method, entry[numan_log.LogKeyMethod])
					assert.Equal(t, tc.path, entry[numan_log.LogKeyRoute])
					assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawServiceInfo, "expected gdpr_account_deletion_requested log for %s %s", tc.method, tc.path)
			assert.True(t, sawHTTPCompleted, "expected http_request_completed log for %s %s", tc.method, tc.path)
		}
	})

	t.Run("POST /users/me/cancel-deletion emits structured logs and leaks no secrets", func(t *testing.T) {
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "SET state = 'CANCELED'") {
					return mockGDPRErasureRows(42, "CANCELED", domain.NowMillis()+100000), nil
				}
				return mockGDPRUserRowsWithSecrets(42, secrets), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				return driver.RowsAffected(1), nil
			},
		)

		logBuf.Reset()
		router := buildGDPRLoggingRouter(int64(42), true, "trace-gdpr-cancel-200", secrets)
		w := performGDPRRequest(router, http.MethodPost, "/users/me/cancel-deletion", []byte(`{"reason":"changed my mind"}`), secrets)
		require.Equal(t, http.StatusOK, w.Code)

		var out gdpr_models.CancelDeletionOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, int64(77), out.RequestID)
		assert.Equal(t, "CANCELED", out.State)

		logs := logBuf.String()
		assertGDPRNoSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseGDPRLogLines(t, logs)
		var sawServiceInfo, sawHTTPCompleted bool
		for _, entry := range entries {
			assert.Equal(t, "trace-gdpr-cancel-200", entry[numan_log.LogKeyTraceID])
			switch entry["message"] {
			case "gdpr_account_deletion_canceled":
				sawServiceInfo = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
			case "http_request_completed":
				sawHTTPCompleted = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, http.MethodPost, entry[numan_log.LogKeyMethod])
				assert.Equal(t, "/users/me/cancel-deletion", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawServiceInfo)
		assert.True(t, sawHTTPCompleted)
	})

	t.Run("GET /users/me/deletion-status emits structured logs with active request and leaks no secrets", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return mockGDPRErasureRows(42, "GRACE_PERIOD", domain.NowMillis()+120000), nil
		}, nil)

		logBuf.Reset()
		router := buildGDPRLoggingRouter(int64(42), true, "trace-gdpr-status-200", secrets)
		w := performGDPRRequest(router, http.MethodGet, "/users/me/deletion-status", nil, secrets)
		require.Equal(t, http.StatusOK, w.Code)

		var out gdpr_models.DeletionStatusOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.True(t, out.HasRequest)
		assert.True(t, out.CanCancel)
		assert.Equal(t, "GRACE_PERIOD", out.State)

		logs := logBuf.String()
		assertGDPRNoSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseGDPRLogLines(t, logs)
		var sawHTTPCompleted bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawHTTPCompleted = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-gdpr-status-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
				assert.Equal(t, http.MethodGet, entry[numan_log.LogKeyMethod])
				assert.Equal(t, "/users/me/deletion-status", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawHTTPCompleted)
	})
}

func TestGDPRHandlers_ErrorEnvelopesAndStructuredLogging(t *testing.T) {
	test.SetupTestRedis(t)
	logBuf := captureGDPRTestLogger(t)
	secrets := defaultGDPRTestSecrets()

	t.Run("401 missing or corrupt userID across all 4 routes logs warn with trace_id and zero secrets", func(t *testing.T) {
		routes := []struct {
			method string
			path   string
			body   []byte
		}{
			{http.MethodDelete, "/users/me", []byte(`{"password_hash":"` + secrets.Password + `","acknowledge_dm_retention":true}`)},
			{http.MethodPost, "/users/me/delete-request", []byte(`{"password_hash":"` + secrets.Password + `","acknowledge_dm_retention":true}`)},
			{http.MethodPost, "/users/me/cancel-deletion", nil},
			{http.MethodGet, "/users/me/deletion-status", nil},
		}

		for _, rt := range routes {
			// Missing userID
			logBuf.Reset()
			rMissing := buildGDPRLoggingRouter(nil, false, "trace-gdpr-missing-uid", secrets)
			wMissing := performGDPRRequest(rMissing, rt.method, rt.path, rt.body, secrets)
			require.Equal(t, http.StatusUnauthorized, wMissing.Code, "%s %s", rt.method, rt.path)

			var respMissing numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wMissing.Body.Bytes(), &respMissing))
			assert.Equal(t, numan_error.CodeUserIsNotIdentified, respMissing.Code)
			assert.Equal(t, "trace-gdpr-missing-uid", respMissing.TraceID)
			assert.NotEmpty(t, respMissing.Error)
			assertGDPRNoSecretLeaks(t, logBuf.String(), wMissing.Body.String(), secrets)
			assert.Contains(t, logBuf.String(), `"level":"warn"`)
			assert.Contains(t, logBuf.String(), `"http_security_error_response"`)

			// Corrupt type userID
			logBuf.Reset()
			rCorrupt := buildGDPRLoggingRouter(struct{}{}, true, "trace-gdpr-corrupt-uid", secrets)
			wCorrupt := performGDPRRequest(rCorrupt, rt.method, rt.path, rt.body, secrets)
			require.Equal(t, http.StatusUnauthorized, wCorrupt.Code, "%s %s", rt.method, rt.path)

			var respCorrupt numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wCorrupt.Body.Bytes(), &respCorrupt))
			assert.Equal(t, numan_error.CodeUnauthorized, respCorrupt.Code)
			assert.Equal(t, "trace-gdpr-corrupt-uid", respCorrupt.TraceID)
			assertGDPRNoSecretLeaks(t, logBuf.String(), wCorrupt.Body.String(), secrets)

			// Invalid string userID -> 400 without strconv.ParseInt leak
			logBuf.Reset()
			rBadStr := buildGDPRLoggingRouter("not-a-number", true, "trace-gdpr-badstr-uid", secrets)
			wBadStr := performGDPRRequest(rBadStr, rt.method, rt.path, rt.body, secrets)
			require.Equal(t, http.StatusBadRequest, wBadStr.Code, "%s %s", rt.method, rt.path)

			var respBadStr numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wBadStr.Body.Bytes(), &respBadStr))
			assert.Equal(t, numan_error.CodeInvalidPayload, respBadStr.Code)
			assert.Equal(t, "trace-gdpr-badstr-uid", respBadStr.TraceID)
			assertGDPRNoSecretLeaks(t, logBuf.String(), wBadStr.Body.String(), secrets)
		}
	})

	t.Run("400 validation and malformed JSON errors across delete and cancel routes", func(t *testing.T) {
		router := buildGDPRLoggingRouter(int64(42), true, "trace-gdpr-400", secrets)
		longReason := strings.Repeat("x", 501)

		cases := []struct {
			method string
			path   string
			body   []byte
		}{
			{http.MethodDelete, "/users/me", []byte(`{malformed-json`)},
			{http.MethodPost, "/users/me/delete-request", []byte(`{malformed-json`)},
			{http.MethodPost, "/users/me/delete-request", []byte(`{"acknowledge_dm_retention":true}`)},
			{http.MethodDelete, "/users/me", []byte(`{"password_hash":"` + secrets.Password + `","acknowledge_dm_retention":true,"reason":"` + longReason + `"}`)},
			{http.MethodPost, "/users/me/cancel-deletion", []byte(`{malformed-json`)},
			{http.MethodPost, "/users/me/cancel-deletion", []byte(`{"reason":"` + longReason + `"}`)},
		}

		for _, tc := range cases {
			logBuf.Reset()
			w := performGDPRRequest(router, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "%s %s", tc.method, tc.path)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-gdpr-400", resp.TraceID)
			assert.NotEmpty(t, resp.Error)
			assertGDPRNoSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
		}
	})

	t.Run("401 wrong password, 404 user not found, and 409 conflict on DELETE /users/me and POST /users/me/delete-request", func(t *testing.T) {
		router := buildGDPRLoggingRouter(int64(42), true, "trace-gdpr-biz-err", secrets)

		// 401 wrong password (both /users/me and /users/me/delete-request) — password must not leak
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return mockGDPRUserRowsWithSecrets(42, secrets), nil
		}, nil)
		for _, tc := range []struct{ method, path string }{
			{http.MethodDelete, "/users/me"},
			{http.MethodPost, "/users/me/delete-request"},
		} {
			logBuf.Reset()
			w := performGDPRRequest(router, tc.method, tc.path, []byte(`{"password_hash":"wrong-secret-candidate-123","acknowledge_dm_retention":true}`), secrets)
			require.Equal(t, http.StatusUnauthorized, w.Code)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeUnauthorized, resp.Code)
			assert.Equal(t, "trace-gdpr-biz-err", resp.TraceID)
			assert.NotContains(t, logBuf.String(), "wrong-secret-candidate-123")
			assert.NotContains(t, w.Body.String(), "wrong-secret-candidate-123")
			assertGDPRNoSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
			assert.Contains(t, logBuf.String(), `"level":"warn"`)
		}

		// 404 user not found
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)
		logBuf.Reset()
		w404 := performGDPRRequest(router, http.MethodPost, "/users/me/delete-request", []byte(`{"password_hash":"`+secrets.Password+`","acknowledge_dm_retention":true}`), secrets)
		require.Equal(t, http.StatusNotFound, w404.Code)
		var resp404 numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w404.Body.Bytes(), &resp404))
		assert.Equal(t, numan_error.CodeNotFound, resp404.Code)
		assert.Equal(t, "trace-gdpr-biz-err", resp404.TraceID)
		assertGDPRNoSecretLeaks(t, logBuf.String(), w404.Body.String(), secrets)

		// 409 erasure already pending
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "auth.func_load_user") {
					return mockGDPRUserRowsWithSecrets(42, secrets), nil
				}
				return test.NewMockRows(nil, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				if strings.Contains(query, "INSERT INTO compliance.erasure_requests") {
					return nil, errors.New("duplicate key value violates unique constraint")
				}
				return driver.RowsAffected(1), nil
			},
		)
		logBuf.Reset()
		w409 := performGDPRRequest(router, http.MethodPost, "/users/me/delete-request", []byte(`{"password_hash":"`+secrets.Password+`","acknowledge_dm_retention":true}`), secrets)
		require.Equal(t, http.StatusConflict, w409.Code)
		var resp409 numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w409.Body.Bytes(), &resp409))
		assert.Equal(t, numan_error.CodeErasureAlreadyPending, resp409.Code)
		assert.Equal(t, "trace-gdpr-biz-err", resp409.TraceID)
		assertGDPRNoSecretLeaks(t, logBuf.String(), w409.Body.String(), secrets)
	})

	t.Run("409 not cancelable on POST /users/me/cancel-deletion", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)

		logBuf.Reset()
		router := buildGDPRLoggingRouter(int64(42), true, "trace-gdpr-cancel-409", secrets)
		w := performGDPRRequest(router, http.MethodPost, "/users/me/cancel-deletion", nil, secrets)
		require.Equal(t, http.StatusConflict, w.Code)

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeErasureNotCancelable, resp.Code)
		assert.Equal(t, "trace-gdpr-cancel-409", resp.TraceID)
		assertGDPRNoSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
	})

	t.Run("500 infrastructure failure logs error with trace_id and user_id without leaking DB DSN or secrets in HTTP body", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, errors.New(secrets.DBInternal)
		}, nil)

		routes := []struct {
			method string
			path   string
			body   []byte
		}{
			{http.MethodDelete, "/users/me", []byte(`{"password_hash":"` + secrets.Password + `","acknowledge_dm_retention":true}`)},
			{http.MethodPost, "/users/me/delete-request", []byte(`{"password_hash":"` + secrets.Password + `","acknowledge_dm_retention":true}`)},
			{http.MethodPost, "/users/me/cancel-deletion", nil},
			{http.MethodGet, "/users/me/deletion-status", nil},
		}

		for _, rt := range routes {
			logBuf.Reset()
			router := buildGDPRLoggingRouter(int64(42), true, "trace-gdpr-500", secrets)
			w := performGDPRRequest(router, rt.method, rt.path, rt.body, secrets)
			require.Equal(t, http.StatusInternalServerError, w.Code, "%s %s", rt.method, rt.path)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeDatabaseError, resp.Code)
			assert.Equal(t, "trace-gdpr-500", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertGDPRNoSecretLeaks(t, logs, w.Body.String(), secrets)

			entries := parseGDPRLogLines(t, logs)
			var sawHTTPError bool
			for _, entry := range entries {
				if entry["message"] == "http_error_response" {
					sawHTTPError = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, "trace-gdpr-500", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeDatabaseError, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawHTTPError, "expected http_error_response structured error log for %s %s", rt.method, rt.path)
		}
	})
}
