package conversation_handlers_test

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/conversation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type convTestSecrets struct {
	JWT           string
	HMACSig       string
	HMACSecret    string
	DeviceID      string
	PasswordHash  string
	TOTPSecret    string
	DBInternalDSN string
}

func defaultConvTestSecrets() convTestSecrets {
	return convTestSecrets{
		JWT:           "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.sentinel_conv_jwt_payload.sentinel_sig",
		HMACSig:       "deadbeefcafebabe_sentinel_conv_hmac_sig_998877",
		HMACSecret:    "sentinel_conv_hmac_shared_secret_do_not_log_123456",
		DeviceID:      "sentinel-conv-firebase-device-id-xyz-987654",
		PasswordHash:  "sentinel_conv_password_hash_bcrypt_xyz",
		TOTPSecret:    "sentinel_conv_totp_base32_secret_abc",
		DBInternalDSN: "pq: password=SENTINEL_CONV_DB_PASS host=10.0.0.99",
	}
}

func captureConvTestLogger(t *testing.T) *bytes.Buffer {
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

func buildConvLoggingRouter(userIDVal any, hasUser bool, traceID string, secrets convTestSecrets) *gin.Engine {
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

	r.POST("/conversation/user/get", conversation_handlers.GetUserConversationsHandler)
	r.POST("/conversation/get", conversation_handlers.GetConversationsHandler)
	r.POST("/conversation/suggest", conversation_handlers.SuggestContactsHandler)
	r.POST("/conversation/set", conversation_handlers.CreateConversationHandler)
	r.POST("/conversation/community/set", conversation_handlers.CreateCommunityHandler)
	r.PUT("/conversation/update", conversation_handlers.UpdateConversationHandler)
	r.POST("/conversation/pin", conversation_handlers.PinConversationHandler)
	r.DELETE("/conversation/unpin", conversation_handlers.UnpinConversationHandler)
	r.DELETE("/conversation/delete", conversation_handlers.LeaveConversationHandler)
	r.POST("/conversation/watermarks/get", conversation_handlers.GetWatermarksHandler)
	r.POST("/group/user/set", conversation_handlers.AddMemberHandler)
	r.POST("/group/join", conversation_handlers.JoinGroupHandler)

	return r
}

func performConvLoggingRequest(r *gin.Engine, method, path string, body []byte, secrets convTestSecrets) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+secrets.JWT)
	req.Header.Set("X-Signature", secrets.HMACSig)
	req.Header.Set("X-Secret", secrets.HMACSecret)
	req.Header.Set("X-Device-ID", secrets.DeviceID)
	req.Header.Set("X-Password-Hash", secrets.PasswordHash)
	req.Header.Set("X-TOTP-Secret", secrets.TOTPSecret)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func assertConvNoSecretLeaks(t *testing.T, logs string, respBody string, secrets convTestSecrets) {
	t.Helper()
	for _, secret := range []string{
		secrets.JWT,
		secrets.HMACSig,
		secrets.HMACSecret,
		secrets.DeviceID,
		secrets.PasswordHash,
		secrets.TOTPSecret,
	} {
		assert.NotContains(t, logs, secret, "structured logs must never leak secret %q", secret)
		assert.NotContains(t, respBody, secret, "HTTP response must never leak secret %q", secret)
	}
	assert.NotContains(t, respBody, secrets.DBInternalDSN, "HTTP response must never leak DB DSN")
	for _, internalLeak := range []string{
		"strconv.ParseInt",
		"sql:",
		"mongo:",
		"invalid character",
		"unexpected EOF",
		"redis client is nil",
		"struct {}",
	} {
		assert.NotContains(t, respBody, internalLeak, "HTTP response must never leak internal error detail %q", internalLeak)
	}
}

func parseConvLogEntries(t *testing.T, logs string) []map[string]any {
	t.Helper()
	var entries []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(logs), "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry), "expected valid JSON log line: %s", line)
		entries = append(entries, entry)
	}
	return entries
}

func TestConversationHandlers_NominalRoutes_StructuredLoggingAndZeroSecretLeaks(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "pinned_index") {
			return test.NewMockRows([]string{"pinned_index"}, nil), nil
		}
		return test.NewMockRows([]string{"id"}, nil), nil
	}, nil)

	ctx := context.Background()
	seedGroupConversationL1(t, 7101, 1001, 1002)
	seedGroupConversationL1(t, 7102, 1001, 1002)
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(1003), lite_models.UserLiteRequest{ID: 1003, Username: "candidate_user", Grade: variables.UserGradeUser, TrustScore: 0.90}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(1004), lite_models.UserLiteRequest{ID: 1004, Username: "joiner_user", Grade: variables.UserGradeUser, TrustScore: 0.90}))

	logBuf := captureConvTestLogger(t)
	secrets := defaultConvTestSecrets()

	mustJSON := func(v any) []byte {
		b, err := json.Marshal(v)
		require.NoError(t, err)
		return b
	}

	routes := []struct {
		name         string
		userID       int64
		method       string
		path         string
		body         []byte
		expectStatus int
	}{
		{
			name:         "GetUserConversationsHandler",
			userID:       1001,
			method:       http.MethodPost,
			path:         "/conversation/user/get",
			body:         mustJSON(conversation_models.GetUserConversationsInput{Limit: 10, Offset: 0}),
			expectStatus: http.StatusOK,
		},
		{
			name:         "GetConversationsHandler",
			userID:       1001,
			method:       http.MethodPost,
			path:         "/conversation/get",
			body:         mustJSON(conversation_models.GetConversationsInput{ConversationIDs: []int64{7101}}),
			expectStatus: http.StatusOK,
		},
		{
			name:         "SuggestContactsHandler",
			userID:       1001,
			method:       http.MethodPost,
			path:         "/conversation/suggest",
			body:         mustJSON(conversation_models.SuggestInput{Query: "mem", Limit: 10}),
			expectStatus: http.StatusOK,
		},
		{
			name:         "CreateConversationHandler",
			userID:       1001,
			method:       http.MethodPost,
			path:         "/conversation/set",
			body:         mustJSON(conversation_models.CreateConversationInput{Type: variables.ConversationTypeGroup, Title: "Logging Group", ParticipantIDs: []int64{1002}}),
			expectStatus: http.StatusCreated,
		},
		{
			name:         "CreateCommunityHandler",
			userID:       1001,
			method:       http.MethodPost,
			path:         "/conversation/community/set",
			body:         mustJSON(conversation_models.CreateCommunityInput{Title: "Logging Community", Lang: "fr", OwnerID: 1002}),
			expectStatus: http.StatusCreated,
		},
		{
			name:         "UpdateConversationHandler",
			userID:       1001,
			method:       http.MethodPut,
			path:         "/conversation/update",
			body:         mustJSON(conversation_models.UpdateConversationInput{ConversationID: 7101, Title: "Updated Logging Title"}),
			expectStatus: http.StatusOK,
		},
		{
			name:         "PinConversationHandler",
			userID:       1001,
			method:       http.MethodPost,
			path:         "/conversation/pin",
			body:         mustJSON(conversation_models.PinConversationInput{ConversationID: 7101}),
			expectStatus: http.StatusOK,
		},
		{
			name:         "UnpinConversationHandler",
			userID:       1001,
			method:       http.MethodDelete,
			path:         "/conversation/unpin",
			body:         mustJSON(conversation_models.UnpinConversationInput{ConversationID: 7101}),
			expectStatus: http.StatusOK,
		},
		{
			name:         "GetWatermarksHandler",
			userID:       1001,
			method:       http.MethodPost,
			path:         "/conversation/watermarks/get",
			body:         mustJSON(conversation_models.GetWatermarksInput{ConversationID: 7101}),
			expectStatus: http.StatusOK,
		},
		{
			name:         "AddMemberHandler",
			userID:       1001,
			method:       http.MethodPost,
			path:         "/group/user/set",
			body:         mustJSON(conversation_models.AddMemberInput{ConversationID: 7101, ParticipantIDs: []int64{1003}}),
			expectStatus: http.StatusOK,
		},
		{
			name:         "JoinGroupHandler",
			userID:       1004,
			method:       http.MethodPost,
			path:         "/group/join",
			body:         mustJSON(conversation_models.JoinGroupInput{ConversationID: 7102, Internal: true}),
			expectStatus: http.StatusOK,
		},
		{
			name:         "LeaveConversationHandler",
			userID:       1002,
			method:       http.MethodDelete,
			path:         "/conversation/delete",
			body:         mustJSON(conversation_models.LeaveConversationInput{ConversationID: 7102}),
			expectStatus: http.StatusOK,
		},
	}

	for _, tc := range routes {
		t.Run(tc.name, func(t *testing.T) {
			logBuf.Reset()
			traceID := "trace-conv-nom-" + tc.name
			router := buildConvLoggingRouter(tc.userID, true, traceID, secrets)

			w := performConvLoggingRequest(router, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, tc.expectStatus, w.Code, "body=%s", w.Body.String())

			logs := logBuf.String()
			assertConvNoSecretLeaks(t, logs, w.Body.String(), secrets)

			entries := parseConvLogEntries(t, logs)
			var sawAccessLog bool
			for _, entry := range entries {
				if entry["message"] == "http_request_completed" {
					sawAccessLog = true
					assert.Equal(t, "info", entry["level"])
					assert.Equal(t, traceID, entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(tc.userID), entry[numan_log.LogKeyUserID])
					assert.Equal(t, tc.method, entry[numan_log.LogKeyMethod])
					assert.Equal(t, tc.path, entry[numan_log.LogKeyRoute])
					assert.Equal(t, float64(tc.expectStatus), entry[numan_log.LogKeyHTTPStatus])
					_, hasLatency := entry[numan_log.LogKeyLatency]
					assert.True(t, hasLatency, "expected latency_ms in http_request_completed")
				}
			}
			assert.True(t, sawAccessLog, "expected http_request_completed structured log for %s", tc.path)
		})
	}
}

func TestConversationHandlers_ErrorPaths_StructuredLoggingAndZeroSecretLeaks(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))

	ctx := context.Background()
	seedGroupConversationL1(t, 7201, 2001, 2002)
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(2002), lite_models.UserLiteRequest{ID: 2002, Username: "regular_member", Grade: variables.UserGradeUser, TrustScore: 0.85}))

	logBuf := captureConvTestLogger(t)
	secrets := defaultConvTestSecrets()

	allRoutes := []struct {
		name   string
		method string
		path   string
	}{
		{name: "GetUserConversationsHandler", method: http.MethodPost, path: "/conversation/user/get"},
		{name: "GetConversationsHandler", method: http.MethodPost, path: "/conversation/get"},
		{name: "SuggestContactsHandler", method: http.MethodPost, path: "/conversation/suggest"},
		{name: "CreateConversationHandler", method: http.MethodPost, path: "/conversation/set"},
		{name: "CreateCommunityHandler", method: http.MethodPost, path: "/conversation/community/set"},
		{name: "UpdateConversationHandler", method: http.MethodPut, path: "/conversation/update"},
		{name: "PinConversationHandler", method: http.MethodPost, path: "/conversation/pin"},
		{name: "UnpinConversationHandler", method: http.MethodDelete, path: "/conversation/unpin"},
		{name: "LeaveConversationHandler", method: http.MethodDelete, path: "/conversation/delete"},
		{name: "GetWatermarksHandler", method: http.MethodPost, path: "/conversation/watermarks/get"},
		{name: "AddMemberHandler", method: http.MethodPost, path: "/group/user/set"},
		{name: "JoinGroupHandler", method: http.MethodPost, path: "/group/join"},
	}

	t.Run("401 missing userID across all 12 routes emits warn security log with trace_id and zero secrets", func(t *testing.T) {
		for _, rt := range allRoutes {
			logBuf.Reset()
			traceID := "trace-conv-401-" + rt.name
			router := buildConvLoggingRouter(nil, false, traceID, secrets)

			w := performConvLoggingRequest(router, rt.method, rt.path, []byte(`{}`), secrets)
			require.Equal(t, http.StatusUnauthorized, w.Code, "route=%s", rt.path)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeUserIsNotIdentified, resp.Code)
			assert.Equal(t, traceID, resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertConvNoSecretLeaks(t, logs, w.Body.String(), secrets)

			entries := parseConvLogEntries(t, logs)
			var sawSecErr, sawAccess bool
			for _, entry := range entries {
				switch entry["message"] {
				case "http_security_error_response":
					sawSecErr = true
					assert.Equal(t, "warn", entry["level"])
					assert.Equal(t, traceID, entry[numan_log.LogKeyTraceID])
					assert.Equal(t, numan_error.CodeUserIsNotIdentified, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusUnauthorized), entry[numan_log.LogKeyHTTPStatus])
				case "http_request_completed":
					sawAccess = true
					assert.Equal(t, "warn", entry["level"])
					assert.Equal(t, traceID, entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(http.StatusUnauthorized), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawSecErr, "expected http_security_error_response for %s", rt.path)
			assert.True(t, sawAccess, "expected http_request_completed for %s", rt.path)
		}
	})

	t.Run("400 malformed JSON across all 12 routes emits debug client error log with trace_id and user_id", func(t *testing.T) {
		for _, rt := range allRoutes {
			logBuf.Reset()
			traceID := "trace-conv-400-" + rt.name
			router := buildConvLoggingRouter(int64(2001), true, traceID, secrets)

			w := performConvLoggingRequest(router, rt.method, rt.path, []byte(`{malformed-json`), secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "route=%s", rt.path)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, traceID, resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertConvNoSecretLeaks(t, logs, w.Body.String(), secrets)

			entries := parseConvLogEntries(t, logs)
			var sawClientErr, sawAccess bool
			for _, entry := range entries {
				switch entry["message"] {
				case "http_client_error_response":
					sawClientErr = true
					assert.Equal(t, "debug", entry["level"])
					assert.Equal(t, traceID, entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(2001), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeInvalidPayload, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusBadRequest), entry[numan_log.LogKeyHTTPStatus])
				case "http_request_completed":
					sawAccess = true
					assert.Equal(t, "debug", entry["level"])
					assert.Equal(t, traceID, entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(2001), entry[numan_log.LogKeyUserID])
					assert.Equal(t, float64(http.StatusBadRequest), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawClientErr, "expected http_client_error_response for %s", rt.path)
			assert.True(t, sawAccess, "expected http_request_completed for %s", rt.path)
		}
	})

	t.Run("403 forbidden emits warn security log with trace_id and user_id", func(t *testing.T) {
		cases := []struct {
			name   string
			userID int64
			method string
			path   string
			body   []byte
		}{
			{
				name:   "regular member cannot update conversation",
				userID: 2002,
				method: http.MethodPut,
				path:   "/conversation/update",
				body:   []byte(`{"conversation_id":7201,"title":"Forbidden Update"}`),
			},
			{
				name:   "regular user cannot create public community",
				userID: 2002,
				method: http.MethodPost,
				path:   "/conversation/community/set",
				body:   []byte(`{"title":"Forbidden Community","lang":"fr"}`),
			},
		}

		for _, tc := range cases {
			logBuf.Reset()
			traceID := "trace-conv-403"
			router := buildConvLoggingRouter(tc.userID, true, traceID, secrets)
			w := performConvLoggingRequest(router, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusForbidden, w.Code, "case=%s body=%s", tc.name, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeForbidden, resp.Code)
			assert.Equal(t, traceID, resp.TraceID)

			logs := logBuf.String()
			assertConvNoSecretLeaks(t, logs, w.Body.String(), secrets)

			entries := parseConvLogEntries(t, logs)
			var sawSecErr bool
			for _, entry := range entries {
				if entry["message"] == "http_security_error_response" {
					sawSecErr = true
					assert.Equal(t, "warn", entry["level"])
					assert.Equal(t, traceID, entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(tc.userID), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeForbidden, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusForbidden), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawSecErr, "expected http_security_error_response for %s", tc.name)
		}
	})

	t.Run("404 resource not found emits debug client error log with trace_id and user_id", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"func_get_conversation_json"}, nil), nil
		}, nil)

		logBuf.Reset()
		traceID := "trace-conv-404"
		router := buildConvLoggingRouter(int64(2002), true, traceID, secrets)

		w := performConvLoggingRequest(router, http.MethodPost, "/group/join", []byte(`{"conversation_id":99999999,"internal":true}`), secrets)
		require.Equal(t, http.StatusNotFound, w.Code, "body=%s", w.Body.String())

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeNotFound, resp.Code)
		assert.Equal(t, traceID, resp.TraceID)

		logs := logBuf.String()
		assertConvNoSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseConvLogEntries(t, logs)
		var sawClientErr bool
		for _, entry := range entries {
			if entry["message"] == "http_client_error_response" {
				sawClientErr = true
				assert.Equal(t, "debug", entry["level"])
				assert.Equal(t, traceID, entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(2002), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeNotFound, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusNotFound), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawClientErr, "expected http_client_error_response on 404")
	})

	t.Run("500 Redis unavailable emits error log with trace_id and user_id and leaks no secrets", func(t *testing.T) {
		restoreRedis := test.DisableTestRedis(t)
		defer restoreRedis()

		logBuf.Reset()
		traceID := "trace-conv-500-redis"
		router := buildConvLoggingRouter(int64(2001), true, traceID, secrets)

		body, err := json.Marshal(conversation_models.CreateConversationInput{
			Type:           variables.ConversationTypeGroup,
			Title:          "Redis Down Group",
			ParticipantIDs: []int64{2002},
		})
		require.NoError(t, err)

		w := performConvLoggingRequest(router, http.MethodPost, "/conversation/set", body, secrets)
		require.Equal(t, http.StatusInternalServerError, w.Code, "body=%s", w.Body.String())

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, traceID, resp.TraceID)
		assert.NotEmpty(t, resp.Error)

		logs := logBuf.String()
		assertConvNoSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseConvLogEntries(t, logs)
		var sawErrorLog, sawAccessErr bool
		for _, entry := range entries {
			switch entry["message"] {
			case "http_error_response":
				sawErrorLog = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, traceID, entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(2001), entry[numan_log.LogKeyUserID])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			case "http_request_completed":
				sawAccessErr = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, traceID, entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawErrorLog, "expected http_error_response structured error log")
		assert.True(t, sawAccessErr, "expected http_request_completed structured error log")
	})

	t.Run("500 DB fallback error never leaks internal DSN in HTTP response and logs error with trace_id", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New(secrets.DBInternalDSN)
		}, nil)

		logBuf.Reset()
		traceID := "trace-conv-500-db"
		// User 2999 has no L1 inbox entries so GetUserConversationsPaginated falls back to L3 PostgreSQL.
		router := buildConvLoggingRouter(int64(2999), true, traceID, secrets)

		w := performConvLoggingRequest(router, http.MethodPost, "/conversation/user/get", []byte(`{"limit":10,"offset":0}`), secrets)
		require.Equal(t, http.StatusInternalServerError, w.Code, "body=%s", w.Body.String())

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeDatabaseError, resp.Code)
		assert.Equal(t, traceID, resp.TraceID)
		assert.NotEmpty(t, resp.Error)

		logs := logBuf.String()
		assertConvNoSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseConvLogEntries(t, logs)
		var sawErrorLog bool
		for _, entry := range entries {
			if entry["message"] == "http_error_response" {
				sawErrorLog = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, traceID, entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(2999), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeDatabaseError, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawErrorLog, "expected http_error_response for DB fallback error")
	})
}
