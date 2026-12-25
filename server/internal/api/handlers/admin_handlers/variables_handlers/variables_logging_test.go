package variables_handlers_test

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers/variables_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/variables_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/variables_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type variablesTestSecrets struct {
	JWT           string
	HMACSig       string
	HMACSecret    string
	PasswordHash  string
	TOTPSecret    string
	DeviceID      string
	InternalDBDSN string
}

func defaultVariablesTestSecrets() variablesTestSecrets {
	return variablesTestSecrets{
		JWT:           "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.sentinel_vars_jwt_payload.sentinel_sig",
		HMACSig:       "deadbeefcafebabe_sentinel_vars_hmac_sig_112233",
		HMACSecret:    "sentinel_vars_hmac_ratchet_secret_do_not_log_987",
		PasswordHash:  "$2a$12$SENTINEL_VARS_BCRYPT_PASSWORD_HASH_999",
		TOTPSecret:    "JBSWY3DPEHPK3PXP_SENTINEL_VARS_TOTP",
		DeviceID:      "sentinel-vars-firebase-device-id-556677",
		InternalDBDSN: "postgres://numan_svc:SENTINEL_DB_PASS@10.0.0.99:5432/numan_prod",
	}
}

func captureVariablesTestLogger(t *testing.T) *bytes.Buffer {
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

func injectVariablesLoggingContext(userIDVal any, hasUser bool, traceID string, secrets variablesTestSecrets) gin.HandlerFunc {
	return func(c *gin.Context) {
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
		c.Set("password_hash", secrets.PasswordHash)
		c.Set("totp_secret", secrets.TOTPSecret)
		c.Next()
	}
}

func buildVariablesAdminGuardLoggingRouter(userIDVal any, hasUser bool, traceID string, secrets variablesTestSecrets) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(middleware.AccessLogMiddleware())
	r.Use(injectVariablesLoggingContext(userIDVal, hasUser, traceID, secrets))

	admin := r.Group("/admin")
	admin.Use(middleware.AdminGuard())
	admin.GET("/variables/get", variables_handlers.GetVariablesHandler)
	admin.PATCH("/variables/update", variables_handlers.UpdateVariablesHandler)
	return r
}

func buildVariablesDirectLoggingRouter(userIDVal any, hasUser bool, traceID string, secrets variablesTestSecrets) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(middleware.AccessLogMiddleware())
	r.Use(injectVariablesLoggingContext(userIDVal, hasUser, traceID, secrets))

	r.GET("/admin/variables/get", variables_handlers.GetVariablesHandler)
	r.PATCH("/admin/variables/update", variables_handlers.UpdateVariablesHandler)
	return r
}

func performVariablesRequest(r *gin.Engine, method, path, remoteAddr string, body []byte, secrets variablesTestSecrets) *httptest.ResponseRecorder {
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
	req.Header.Set("X-Password-Hash", secrets.PasswordHash)
	req.Header.Set("X-TOTP-Secret", secrets.TOTPSecret)
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func assertNoVariablesSecretLeaks(t *testing.T, logs, respBody string, secrets variablesTestSecrets) {
	t.Helper()
	for _, secret := range []string{
		secrets.JWT,
		secrets.HMACSig,
		secrets.HMACSecret,
		secrets.PasswordHash,
		secrets.TOTPSecret,
		secrets.DeviceID,
	} {
		assert.NotContains(t, logs, secret, "structured logs must never leak secret %q", secret)
		assert.NotContains(t, respBody, secret, "HTTP response must never leak secret %q", secret)
	}
	assert.NotContains(t, respBody, secrets.InternalDBDSN, "HTTP response must never leak internal DB DSN")
	for _, internalLeak := range []string{
		"strconv.ParseInt",
		"sql:",
		"pq:",
		"postgres://",
		"mongo:",
		"invalid character",
		"goroutine",
		"redis client is nil",
		"struct {}",
	} {
		assert.NotContains(t, respBody, internalLeak, "HTTP response must never leak internal detail %q", internalLeak)
	}
}

func parseLogLines(t *testing.T, logs string) []map[string]any {
	t.Helper()
	var entries []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry), "invalid JSON log line: %s", line)
		entries = append(entries, entry)
	}
	return entries
}

func TestVariablesHandlers_AdminGuardAndNominal_StructuredLoggingNoSecretLeaks(t *testing.T) {
	t.Setenv("WIREGUARD_SUBNET", "10.8.0.0/24")

	_ = test.SetupTestRedis(t)
	seedAdminUserL1(t, 4001, variables.UserGradeAdmin)
	seedAdminUserL1(t, 4002, variables.UserGradeUser)
	logBuf := captureVariablesTestLogger(t)
	secrets := defaultVariablesTestSecrets()

	origFeedPageSize := variables.FeedPageSize
	t.Cleanup(func() {
		variables.FeedPageSize = origFeedPageSize
		_ = variables.ApplyRemoteState(nil, 0)
		variables_service.InvalidateVariablesJSONCache()
	})

	t.Run("non-WireGuard IP returns 404 stealth without secret leaks", func(t *testing.T) {
		router := buildVariablesAdminGuardLoggingRouter(int64(4001), true, "trace-vars-nonwg", secrets)

		for _, tc := range []struct {
			method string
			path   string
			body   []byte
		}{
			{method: http.MethodGet, path: "/admin/variables/get", body: nil},
			{method: http.MethodPatch, path: "/admin/variables/update", body: []byte(`{"FeedPageSize":60}`)},
		} {
			logBuf.Reset()
			w := performVariablesRequest(router, tc.method, tc.path, "203.0.113.55:44321", tc.body, secrets)
			require.Equal(t, http.StatusNotFound, w.Code)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeNotFound, resp.Code)
			assert.Equal(t, "trace-vars-nonwg", resp.TraceID)

			logs := logBuf.String()
			assertNoVariablesSecretLeaks(t, logs, w.Body.String(), secrets)
			entries := parseLogLines(t, logs)
			require.NotEmpty(t, entries)
			assert.Equal(t, "trace-vars-nonwg", entries[0][numan_log.LogKeyTraceID])
		}
	})

	t.Run("WireGuard IP with non-admin caller returns 403 and emits warn security log", func(t *testing.T) {
		router := buildVariablesAdminGuardLoggingRouter(int64(4002), true, "trace-vars-guard-403", secrets)

		for _, tc := range []struct {
			method string
			path   string
			body   []byte
		}{
			{method: http.MethodGet, path: "/admin/variables/get", body: nil},
			{method: http.MethodPatch, path: "/admin/variables/update", body: []byte(`{"FeedPageSize":60}`)},
		} {
			logBuf.Reset()
			w := performVariablesRequest(router, tc.method, tc.path, "10.8.0.5:44321", tc.body, secrets)
			require.Equal(t, http.StatusForbidden, w.Code)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeForbidden, resp.Code)
			assert.Equal(t, "trace-vars-guard-403", resp.TraceID)

			logs := logBuf.String()
			assertNoVariablesSecretLeaks(t, logs, w.Body.String(), secrets)
			entries := parseLogLines(t, logs)
			var sawSecWarn bool
			for _, entry := range entries {
				if entry["message"] == "http_security_error_response" {
					sawSecWarn = true
					assert.Equal(t, "warn", entry["level"])
					assert.Equal(t, "trace-vars-guard-403", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(4002), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeForbidden, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusForbidden), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawSecWarn, "expected http_security_error_response warn log")
		}
	})

	t.Run("WireGuard IP with missing userID returns 401 and emits warn security log", func(t *testing.T) {
		logBuf.Reset()
		router := buildVariablesAdminGuardLoggingRouter(nil, false, "trace-vars-guard-401", secrets)
		w := performVariablesRequest(router, http.MethodGet, "/admin/variables/get", "10.8.0.5:44321", nil, secrets)
		require.Equal(t, http.StatusUnauthorized, w.Code)

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeUserIsNotIdentified, resp.Code)
		assert.Equal(t, "trace-vars-guard-401", resp.TraceID)

		logs := logBuf.String()
		assertNoVariablesSecretLeaks(t, logs, w.Body.String(), secrets)
		assert.Contains(t, logs, `"level":"warn"`)
		assert.Contains(t, logs, `"error_code":"USER_NOT_IDENTIFIED"`)
		assert.Contains(t, logs, `"trace_id":"trace-vars-guard-401"`)
	})

	t.Run("WireGuard IP with admin caller returns 200 on GET and PATCH with audit log and zero secret leaks", func(t *testing.T) {
		logBuf.Reset()
		router := buildVariablesAdminGuardLoggingRouter(int64(4001), true, "trace-vars-ok", secrets)

		wGet := performVariablesRequest(router, http.MethodGet, "/admin/variables/get", "10.8.0.5:44321", nil, secrets)
		require.Equal(t, http.StatusOK, wGet.Code, "body=%s", wGet.Body.String())
		var getOut variables_models.GetVariablesOutput
		require.NoError(t, json.Unmarshal(wGet.Body.Bytes(), &getOut))
		assert.NotEmpty(t, getOut.Variables)
		assert.NotEmpty(t, getOut.Details)

		wPatch := performVariablesRequest(router, http.MethodPatch, "/admin/variables/update", "10.8.0.5:44321", []byte(`{"FeedPageSize":75}`), secrets)
		require.Equal(t, http.StatusOK, wPatch.Code, "body=%s", wPatch.Body.String())
		var patchOut variables_models.UpdateVariablesOutput
		require.NoError(t, json.Unmarshal(wPatch.Body.Bytes(), &patchOut))
		assert.GreaterOrEqual(t, patchOut.Version, int64(1))
		assert.Contains(t, patchOut.UpdatedVariables, "FeedPageSize")

		logs := logBuf.String()
		assertNoVariablesSecretLeaks(t, logs, wGet.Body.String()+wPatch.Body.String(), secrets)

		entries := parseLogLines(t, logs)
		var sawGetAccess, sawPatchAccess, sawAuditUpdate bool
		for _, entry := range entries {
			switch entry["message"] {
			case "http_request_completed":
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-vars-ok", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(4001), entry[numan_log.LogKeyUserID])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
				if entry[numan_log.LogKeyRoute] == "/admin/variables/get" && entry[numan_log.LogKeyMethod] == http.MethodGet {
					sawGetAccess = true
				}
				if entry[numan_log.LogKeyRoute] == "/admin/variables/update" && entry[numan_log.LogKeyMethod] == http.MethodPatch {
					sawPatchAccess = true
				}
			case "dynamic_variables_updated":
				sawAuditUpdate = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-vars-ok", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(4001), entry["admin_id"])
				assert.Equal(t, numan_log.ActionUpdate, entry[numan_log.LogKeyAction])
				assert.Contains(t, entry["modified_keys"], "FeedPageSize")
			}
		}
		assert.True(t, sawGetAccess, "expected http_request_completed for GET /admin/variables/get")
		assert.True(t, sawPatchAccess, "expected http_request_completed for PATCH /admin/variables/update")
		assert.True(t, sawAuditUpdate, "expected dynamic_variables_updated audit log")
	})
}

func TestVariablesHandlers_ErrorPathsAndInfrastructureFailures_StructuredLogging(t *testing.T) {
	_ = test.SetupTestRedis(t)
	seedAdminUserL1(t, 4001, variables.UserGradeAdmin)
	seedAdminUserL1(t, 4002, variables.UserGradeUser)
	logBuf := captureVariablesTestLogger(t)
	secrets := defaultVariablesTestSecrets()

	origFeedPageSize := variables.FeedPageSize
	t.Cleanup(func() {
		variables.FeedPageSize = origFeedPageSize
		_ = variables.ApplyRemoteState(nil, 0)
		variables_service.InvalidateVariablesJSONCache()
	})

	t.Run("400 validation errors emit sanitized PublicErrorResponse and debug logs without leaks", func(t *testing.T) {
		// Malformed string userID on GET & PATCH
		for _, tc := range []struct {
			method string
			path   string
			body   []byte
		}{
			{method: http.MethodGet, path: "/admin/variables/get", body: nil},
			{method: http.MethodPatch, path: "/admin/variables/update", body: []byte(`{"FeedPageSize":60}`)},
		} {
			logBuf.Reset()
			rBadUID := buildVariablesDirectLoggingRouter("not-a-number", true, "trace-vars-baduid", secrets)
			w := performVariablesRequest(rBadUID, tc.method, tc.path, "10.8.0.5:1234", tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-vars-baduid", resp.TraceID)
			assertNoVariablesSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
		}

		// Payload validation errors on PATCH
		rAdmin := buildVariablesDirectLoggingRouter(int64(4001), true, "trace-vars-400", secrets)
		payloadCases := [][]byte{
			[]byte(""),
			[]byte("[]"),
			[]byte("{malformed"),
			[]byte(`{"FeedPageSize":60}{}`),
			[]byte(`{}`),
			[]byte(`{"UnknownDynamicVar":123}`),
			[]byte(`{"FeedPageSize":null}`),
			[]byte(`{"FeedPageSize":"sixty"}`),
		}
		for _, body := range payloadCases {
			logBuf.Reset()
			w := performVariablesRequest(rAdmin, http.MethodPatch, "/admin/variables/update", "10.8.0.5:1234", body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", string(body))

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-vars-400", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertNoVariablesSecretLeaks(t, logs, w.Body.String(), secrets)
			assert.Contains(t, logs, `"http_client_error_response"`)
			assert.Contains(t, logs, `"trace_id":"trace-vars-400"`)
			assert.Contains(t, logs, `"error_code":"INVALID_PAYLOAD"`)
		}
	})

	t.Run("401 missing, zero, and corrupt userID emit warn logs without secret leaks", func(t *testing.T) {
		cases := []struct {
			name         string
			userID       any
			hasUser      bool
			expectedCode string
		}{
			{name: "missing", userID: nil, hasUser: false, expectedCode: numan_error.CodeUserIsNotIdentified},
			{name: "zero", userID: int64(0), hasUser: true, expectedCode: numan_error.CodeUnauthorized},
			{name: "corrupt", userID: struct{}{}, hasUser: true, expectedCode: numan_error.CodeUnauthorized},
		}

		for _, tc := range cases {
			for _, method := range []string{http.MethodGet, http.MethodPatch} {
				path := "/admin/variables/get"
				var body []byte
				if method == http.MethodPatch {
					path = "/admin/variables/update"
					body = []byte(`{"FeedPageSize":60}`)
				}
				logBuf.Reset()
				router := buildVariablesDirectLoggingRouter(tc.userID, tc.hasUser, "trace-vars-401-"+tc.name, secrets)
				w := performVariablesRequest(router, method, path, "10.8.0.5:1234", body, secrets)
				require.Equal(t, http.StatusUnauthorized, w.Code)

				var resp numan_error.PublicErrorResponse
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
				assert.Equal(t, tc.expectedCode, resp.Code)
				assert.Equal(t, "trace-vars-401-"+tc.name, resp.TraceID)

				logs := logBuf.String()
				assertNoVariablesSecretLeaks(t, logs, w.Body.String(), secrets)
				assert.Contains(t, logs, `"level":"warn"`)
				assert.Contains(t, logs, `"http_security_error_response"`)
				assert.Contains(t, logs, `"trace_id":"trace-vars-401-`+tc.name+`"`)
			}
		}
	})

	t.Run("403 non-admin in handler LeftAdmin emits warn log", func(t *testing.T) {
		router := buildVariablesDirectLoggingRouter(int64(4002), true, "trace-vars-403", secrets)
		for _, tc := range []struct {
			method string
			path   string
			body   []byte
		}{
			{method: http.MethodGet, path: "/admin/variables/get", body: nil},
			{method: http.MethodPatch, path: "/admin/variables/update", body: []byte(`{"FeedPageSize":60}`)},
		} {
			logBuf.Reset()
			w := performVariablesRequest(router, tc.method, tc.path, "10.8.0.5:1234", tc.body, secrets)
			require.Equal(t, http.StatusForbidden, w.Code)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeForbidden, resp.Code)
			assert.Equal(t, "trace-vars-403", resp.TraceID)

			logs := logBuf.String()
			assertNoVariablesSecretLeaks(t, logs, w.Body.String(), secrets)
			assert.Contains(t, logs, `"level":"warn"`)
			assert.Contains(t, logs, `"error_code":"FORBIDDEN_ACCESS"`)
			assert.Contains(t, logs, `"user_id":4002`)
		}
	})

	t.Run("404 unknown admin across L1/L2/L3 emits sanitized RESOURCE_NOT_FOUND", func(t *testing.T) {
		restoreMongo := test.ResetCollections()
		defer restoreMongo()
		mongo.Users = nil

		_, cleanupDB := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)
		defer cleanupDB()

		router := buildVariablesDirectLoggingRouter(int64(999999), true, "trace-vars-404", secrets)
		for _, tc := range []struct {
			method string
			path   string
			body   []byte
		}{
			{method: http.MethodGet, path: "/admin/variables/get", body: nil},
			{method: http.MethodPatch, path: "/admin/variables/update", body: []byte(`{"FeedPageSize":60}`)},
		} {
			logBuf.Reset()
			w := performVariablesRequest(router, tc.method, tc.path, "10.8.0.5:1234", tc.body, secrets)
			require.Equal(t, http.StatusNotFound, w.Code)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeNotFound, resp.Code)
			assert.Equal(t, "trace-vars-404", resp.TraceID)

			logs := logBuf.String()
			assertNoVariablesSecretLeaks(t, logs, w.Body.String(), secrets)
			assert.Contains(t, logs, `"http_client_error_response"`)
			assert.Contains(t, logs, `"error_code":"RESOURCE_NOT_FOUND"`)
			assert.Contains(t, logs, `"user_id":999999`)
		}
	})

	t.Run("500 L3 database failure emits error log and hides internal DSN from HTTP response", func(t *testing.T) {
		restoreMongo := test.ResetCollections()
		defer restoreMongo()
		mongo.Users = nil

		_, cleanupDB := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New("pq: connection refused for " + secrets.InternalDBDSN)
		}, nil)
		defer cleanupDB()

		logBuf.Reset()
		router := buildVariablesDirectLoggingRouter(int64(999999), true, "trace-vars-db500", secrets)
		w := performVariablesRequest(router, http.MethodGet, "/admin/variables/get", "10.8.0.5:1234", nil, secrets)
		require.Equal(t, http.StatusInternalServerError, w.Code)

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeDatabaseError, resp.Code)
		assert.Equal(t, "trace-vars-db500", resp.TraceID)
		assert.NotEmpty(t, resp.Error)

		logs := logBuf.String()
		assertNoVariablesSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseLogLines(t, logs)
		var sawErrorLog bool
		for _, entry := range entries {
			if entry["message"] == "http_error_response" {
				sawErrorLog = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-vars-db500", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(999999), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeDatabaseError, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawErrorLog, "expected http_error_response log for 500 database failure")
	})

	t.Run("500 Redis unavailable on PATCH emits error log with CodeCacheError and zero secret leaks", func(t *testing.T) {
		// Seed L1 admin first, then simulate Redis failure via EVAL failure (or DisableTestRedis after L1 is bypassed via L2/L3)
		srv := test.SetupTestRedis(t)
		seedAdminUserL1(t, 4001, variables.UserGradeAdmin)
		srv.SetFailCmd("EVAL", numan_error.New("simulated redis lua failure"))

		logBuf.Reset()
		router := buildVariablesDirectLoggingRouter(int64(4001), true, "trace-vars-redis500", secrets)
		w := performVariablesRequest(router, http.MethodPatch, "/admin/variables/update", "10.8.0.5:1234", []byte(`{"FeedPageSize":65}`), secrets)
		require.Equal(t, http.StatusInternalServerError, w.Code)

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeCacheError, resp.Code)
		assert.Equal(t, "trace-vars-redis500", resp.TraceID)
		assert.NotEmpty(t, resp.Error)

		logs := logBuf.String()
		assertNoVariablesSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseLogLines(t, logs)
		var sawErrorLog bool
		for _, entry := range entries {
			if entry["message"] == "http_error_response" {
				sawErrorLog = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-vars-redis500", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(4001), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeCacheError, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawErrorLog, "expected http_error_response log for 500 cache failure")
	})
}
