package message_handlers_test

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/message_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type msgTestSecrets struct {
	JWT           string
	HMACSig       string
	HMACSecret    string
	DeviceID      string
	PasswordHash  string
	TOTPSecret    string
	DBInternalDSN string
}

func defaultMsgTestSecrets() msgTestSecrets {
	return msgTestSecrets{
		JWT:           "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.sentinel_msg_jwt_payload.sentinel_sig",
		HMACSig:       "deadbeefcafebabe_sentinel_msg_hmac_sig_998877",
		HMACSecret:    "sentinel_msg_hmac_shared_secret_do_not_log_123456",
		DeviceID:      "sentinel-msg-firebase-device-id-xyz-987654",
		PasswordHash:  "sentinel_msg_password_hash_bcrypt_xyz",
		TOTPSecret:    "sentinel_msg_totp_base32_secret_abc",
		DBInternalDSN: "pq: password=SENTINEL_MSG_DB_PASS host=10.0.0.99",
	}
}

func captureMsgTestLogger(t *testing.T) *bytes.Buffer {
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

func buildMsgLoggingRouter(userIDVal any, hasUser bool, traceID string, secrets msgTestSecrets) *gin.Engine {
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

	r.POST("/messages/get", message_handlers.GetMessagesHandler)
	r.POST("/messages/reactions/list", message_handlers.GetMessageReactionsHandler)
	return r
}

func performMsgLoggingRequest(r *gin.Engine, path string, body []byte, secrets msgTestSecrets) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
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

func assertMsgNoSecretLeaks(t *testing.T, logs string, respBody string, secrets msgTestSecrets) {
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
		"clé 'userID' introuvable",
	} {
		assert.NotContains(t, respBody, internalLeak, "HTTP response must never leak internal error detail %q", internalLeak)
	}
}

func parseMsgLogEntries(t *testing.T, logs string) []map[string]any {
	t.Helper()
	var entries []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry), "expected valid JSON log line: %s", line)
		entries = append(entries, entry)
	}
	return entries
}

func seedMsgLoggingFixtures(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	now := domain.NowMillis()

	conv := conversation_models.ConversationPayload{
		ID:        8201,
		Type:      variables.ConversationTypeGroup,
		Title:     "Logging Messages Chat",
		State:     variables.ConversationStateActive,
		CreatedAt: now,
		UpdatedAt: now,
	}
	ownerMember := member_models.MemberPayload{
		ID:             82011,
		ConversationID: 8201,
		UserID:         1001,
		Role:           variables.MemberRoleOwner,
		Settings:       member_models.DefaultMemberSettings(conv.Type),
		JoinedAt:       now,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	bannedMember := member_models.MemberPayload{
		ID:             82012,
		ConversationID: 8201,
		UserID:         2003,
		Role:           variables.MemberRoleBanned,
		Settings:       member_models.DefaultMemberSettings(conv.Type),
		JoinedAt:       now,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	missingConvMember := member_models.MemberPayload{
		ID:             82991,
		ConversationID: 8299,
		UserID:         1001,
		Role:           variables.MemberRoleOwner,
		Settings:       member_models.DefaultMemberSettings(conv.Type),
		JoinedAt:       now,
		CreatedAt:      now,
		UpdatedAt:      now,
	}

	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conv))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, ownerMember))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, bannedMember))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, missingConvMember))

	require.NoError(t, object_cache_service.SetMessageInObjectCache(ctx, message_models.MessagePayload{
		ID:             9201,
		ConversationID: 8201,
		SenderID:       1001,
		Content:        "Visible message for logging test",
		Visibility:     true,
		CreatedAt:      now,
		UpdatedAt:      now,
	}))
	require.NoError(t, object_cache_service.SetMessageInObjectCache(ctx, message_models.MessagePayload{
		ID:             9202,
		ConversationID: 8201,
		SenderID:       1001,
		Content:        "Soft deleted message",
		Visibility:     false,
		CreatedAt:      now,
		UpdatedAt:      now,
	}))

	require.NoError(t, redis.MessagesIndex.ZAdd(ctx, int64(8201), float64(9201), strconv.FormatInt(9201, 10)))
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(1001), lite_models.UserLiteRequest{
		ID:       1001,
		Username: "msg_owner",
		Grade:    variables.UserGradeUser,
	}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(2002), lite_models.UserLiteRequest{
		ID:       2002,
		Username: "msg_reactor",
		Grade:    variables.UserGradeUser,
	}))
	require.NoError(t, redis.ConvParticipants.SAdd(ctx, int64(8201), int64(1001)))
}

func TestMessageHandlers_NominalRoutes_StructuredLoggingAndZeroSecretLeaks(t *testing.T) {
	_ = test.SetupTestRedis(t)
	seedMsgLoggingFixtures(t)

	now := domain.NowMillis()
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "func_get_message_reactions_keyset") {
			return test.NewMockRows(
				[]string{"id", "message_id", "user_id", "reaction", "created_at"},
				[][]driver.Value{
					{int64(501), int64(9201), int64(2002), "👍", now},
				},
			), nil
		}
		return test.NewMockRows([]string{"id"}, nil), nil
	}, nil)

	logBuf := captureMsgTestLogger(t)
	secrets := defaultMsgTestSecrets()

	t.Run("POST /messages/get 200 emits info access log with trace_id and user_id and leaks no secrets", func(t *testing.T) {
		logBuf.Reset()
		traceID := "trace-msg-nom-get"
		router := buildMsgLoggingRouter(int64(1001), true, traceID, secrets)

		body, err := json.Marshal(message_models.GetMessagesInput{
			ConversationID: 8201,
			Limit:          1,
			Direction:      "top",
		})
		require.NoError(t, err)

		w := performMsgLoggingRequest(router, "/messages/get", body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out message_models.GetMessagesOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		require.Len(t, out.Messages, 1)
		assert.Equal(t, int64(9201), out.Messages[0].ID)

		logs := logBuf.String()
		assertMsgNoSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseMsgLogEntries(t, logs)
		var sawAccess bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawAccess = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, traceID, entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(1001), entry[numan_log.LogKeyUserID])
				assert.Equal(t, http.MethodPost, entry[numan_log.LogKeyMethod])
				assert.Equal(t, "/messages/get", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
				_, hasLatency := entry[numan_log.LogKeyLatency]
				assert.True(t, hasLatency, "expected latency_ms in http_request_completed")
			}
		}
		assert.True(t, sawAccess, "expected http_request_completed structured log")
	})

	t.Run("POST /messages/reactions/list 200 emits info access log with trace_id and user_id and leaks no secrets", func(t *testing.T) {
		logBuf.Reset()
		traceID := "trace-msg-nom-reactions"
		router := buildMsgLoggingRouter(int64(1001), true, traceID, secrets)

		body, err := json.Marshal(message_models.GetMessageReactionsInput{
			MessageID: 9201,
			Limit:     20,
		})
		require.NoError(t, err)

		w := performMsgLoggingRequest(router, "/messages/reactions/list", body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out message_models.GetMessageReactionsOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, int64(9201), out.MessageID)
		require.Len(t, out.Reactions, 1)
		assert.Equal(t, "👍", out.Reactions[0].Reaction)

		logs := logBuf.String()
		assertMsgNoSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseMsgLogEntries(t, logs)
		var sawAccess bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawAccess = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, traceID, entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(1001), entry[numan_log.LogKeyUserID])
				assert.Equal(t, http.MethodPost, entry[numan_log.LogKeyMethod])
				assert.Equal(t, "/messages/reactions/list", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
				_, hasLatency := entry[numan_log.LogKeyLatency]
				assert.True(t, hasLatency, "expected latency_ms in http_request_completed")
			}
		}
		assert.True(t, sawAccess, "expected http_request_completed structured log")
	})
}

func TestMessageHandlers_ErrorPaths_StructuredLoggingAndZeroSecretLeaks(t *testing.T) {
	_ = test.SetupTestRedis(t)
	seedMsgLoggingFixtures(t)

	logBuf := captureMsgTestLogger(t)
	secrets := defaultMsgTestSecrets()

	routes := []struct {
		name string
		path string
	}{
		{name: "GetMessagesHandler", path: "/messages/get"},
		{name: "GetMessageReactionsHandler", path: "/messages/reactions/list"},
	}

	t.Run("401 missing and corrupt userID across both routes emit warn security log with trace_id and zero secrets", func(t *testing.T) {
		for _, rt := range routes {
			// Missing userID -> 401 CodeUserIsNotIdentified
			logBuf.Reset()
			traceMissing := "trace-msg-401-missing-" + rt.name
			routerMissing := buildMsgLoggingRouter(nil, false, traceMissing, secrets)

			wMissing := performMsgLoggingRequest(routerMissing, rt.path, []byte(`{}`), secrets)
			require.Equal(t, http.StatusUnauthorized, wMissing.Code, "route=%s", rt.path)

			var respMissing numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wMissing.Body.Bytes(), &respMissing))
			assert.Equal(t, numan_error.CodeUserIsNotIdentified, respMissing.Code)
			assert.Equal(t, traceMissing, respMissing.TraceID)
			assert.NotEmpty(t, respMissing.Error)

			logsMissing := logBuf.String()
			assertMsgNoSecretLeaks(t, logsMissing, wMissing.Body.String(), secrets)

			entriesMissing := parseMsgLogEntries(t, logsMissing)
			var sawSecErr, sawAccess bool
			for _, entry := range entriesMissing {
				switch entry["message"] {
				case "http_security_error_response":
					sawSecErr = true
					assert.Equal(t, "warn", entry["level"])
					assert.Equal(t, traceMissing, entry[numan_log.LogKeyTraceID])
					assert.Equal(t, numan_error.CodeUserIsNotIdentified, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusUnauthorized), entry[numan_log.LogKeyHTTPStatus])
				case "http_request_completed":
					sawAccess = true
					assert.Equal(t, "warn", entry["level"])
					assert.Equal(t, traceMissing, entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(http.StatusUnauthorized), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawSecErr, "expected http_security_error_response for %s", rt.path)
			assert.True(t, sawAccess, "expected http_request_completed for %s", rt.path)

			// Corrupt userID type -> 401 CodeUnauthorized
			logBuf.Reset()
			traceCorrupt := "trace-msg-401-corrupt-" + rt.name
			routerCorrupt := buildMsgLoggingRouter(struct{}{}, true, traceCorrupt, secrets)

			wCorrupt := performMsgLoggingRequest(routerCorrupt, rt.path, []byte(`{}`), secrets)
			require.Equal(t, http.StatusUnauthorized, wCorrupt.Code, "route=%s", rt.path)

			var respCorrupt numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wCorrupt.Body.Bytes(), &respCorrupt))
			assert.Equal(t, numan_error.CodeUnauthorized, respCorrupt.Code)
			assert.Equal(t, traceCorrupt, respCorrupt.TraceID)
			assertMsgNoSecretLeaks(t, logBuf.String(), wCorrupt.Body.String(), secrets)
		}
	})

	t.Run("400 malformed JSON, invalid Validate() bounds, and string userID emit debug client error log with trace_id and user_id", func(t *testing.T) {
		cases := []struct {
			name    string
			userID  any
			path    string
			body    []byte
			hasUser bool
		}{
			{
				name:    "get_messages_malformed_json",
				userID:  int64(1001),
				hasUser: true,
				path:    "/messages/get",
				body:    []byte(`{malformed-json`),
			},
			{
				name:    "get_messages_missing_conversation_id",
				userID:  int64(1001),
				hasUser: true,
				path:    "/messages/get",
				body:    []byte(`{"Limit":20,"Direction":"top"}`),
			},
			{
				name:    "get_messages_invalid_direction",
				userID:  int64(1001),
				hasUser: true,
				path:    "/messages/get",
				body:    []byte(`{"ConversationID":8201,"Direction":"sideways"}`),
			},
			{
				name:    "get_messages_invalid_string_userid",
				userID:  "not-a-number",
				hasUser: true,
				path:    "/messages/get",
				body:    []byte(`{"ConversationID":8201,"Direction":"top"}`),
			},
			{
				name:    "get_reactions_malformed_json",
				userID:  int64(1001),
				hasUser: true,
				path:    "/messages/reactions/list",
				body:    []byte(`{malformed-json`),
			},
			{
				name:    "get_reactions_missing_message_id",
				userID:  int64(1001),
				hasUser: true,
				path:    "/messages/reactions/list",
				body:    []byte(`{"limit":20}`),
			},
			{
				name:    "get_reactions_limit_exceeds_max",
				userID:  int64(1001),
				hasUser: true,
				path:    "/messages/reactions/list",
				body:    []byte(`{"message_id":9201,"limit":500}`),
			},
			{
				name:    "get_reactions_invalid_string_userid",
				userID:  "not-a-number",
				hasUser: true,
				path:    "/messages/reactions/list",
				body:    []byte(`{"message_id":9201}`),
			},
		}

		for _, tc := range cases {
			logBuf.Reset()
			traceID := "trace-msg-400-" + tc.name
			router := buildMsgLoggingRouter(tc.userID, tc.hasUser, traceID, secrets)

			w := performMsgLoggingRequest(router, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "case=%s body=%s", tc.name, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, traceID, resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertMsgNoSecretLeaks(t, logs, w.Body.String(), secrets)

			entries := parseMsgLogEntries(t, logs)
			var sawClientErr, sawAccess bool
			for _, entry := range entries {
				switch entry["message"] {
				case "http_client_error_response":
					sawClientErr = true
					assert.Equal(t, "debug", entry["level"])
					assert.Equal(t, traceID, entry[numan_log.LogKeyTraceID])
					assert.Equal(t, numan_error.CodeInvalidPayload, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusBadRequest), entry[numan_log.LogKeyHTTPStatus])
					if uid, ok := tc.userID.(int64); ok {
						assert.Equal(t, float64(uid), entry[numan_log.LogKeyUserID])
					}
				case "http_request_completed":
					sawAccess = true
					assert.Equal(t, "debug", entry["level"])
					assert.Equal(t, traceID, entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(http.StatusBadRequest), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawClientErr, "expected http_client_error_response for %s", tc.name)
			assert.True(t, sawAccess, "expected http_request_completed for %s", tc.name)
		}
	})

	t.Run("403 forbidden across both routes emits warn security log with trace_id and user_id", func(t *testing.T) {
		cases := []struct {
			name   string
			userID int64
			path   string
			body   []byte
		}{
			{
				name:   "banned_member_get_messages",
				userID: 2003,
				path:   "/messages/get",
				body:   []byte(`{"ConversationID":8201,"Limit":10,"Direction":"top"}`),
			},
			{
				name:   "non_author_get_message_reactions",
				userID: 2002,
				path:   "/messages/reactions/list",
				body:   []byte(`{"message_id":9201,"limit":20}`),
			},
		}

		for _, tc := range cases {
			logBuf.Reset()
			traceID := "trace-msg-403-" + tc.name
			router := buildMsgLoggingRouter(tc.userID, true, traceID, secrets)

			w := performMsgLoggingRequest(router, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusForbidden, w.Code, "case=%s body=%s", tc.name, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeForbidden, resp.Code)
			assert.Equal(t, traceID, resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertMsgNoSecretLeaks(t, logs, w.Body.String(), secrets)

			entries := parseMsgLogEntries(t, logs)
			var sawSecErr, sawAccess bool
			for _, entry := range entries {
				switch entry["message"] {
				case "http_security_error_response":
					sawSecErr = true
					assert.Equal(t, "warn", entry["level"])
					assert.Equal(t, traceID, entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(tc.userID), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeForbidden, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusForbidden), entry[numan_log.LogKeyHTTPStatus])
				case "http_request_completed":
					sawAccess = true
					assert.Equal(t, "warn", entry["level"])
					assert.Equal(t, traceID, entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(http.StatusForbidden), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawSecErr, "expected http_security_error_response for %s", tc.name)
			assert.True(t, sawAccess, "expected http_request_completed for %s", tc.name)
		}
	})

	t.Run("404 not found across both routes emits debug client error log with trace_id and user_id", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)

		cases := []struct {
			name   string
			userID int64
			path   string
			body   []byte
		}{
			{
				name:   "missing_conversation_get_messages",
				userID: 1001,
				path:   "/messages/get",
				body:   []byte(`{"ConversationID":8299,"Limit":10,"Direction":"top"}`),
			},
			{
				name:   "missing_message_get_reactions",
				userID: 1001,
				path:   "/messages/reactions/list",
				body:   []byte(`{"message_id":999999,"limit":20}`),
			},
			{
				name:   "soft_deleted_message_get_reactions",
				userID: 1001,
				path:   "/messages/reactions/list",
				body:   []byte(`{"message_id":9202,"limit":20}`),
			},
		}

		for _, tc := range cases {
			logBuf.Reset()
			traceID := "trace-msg-404-" + tc.name
			router := buildMsgLoggingRouter(tc.userID, true, traceID, secrets)

			w := performMsgLoggingRequest(router, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusNotFound, w.Code, "case=%s body=%s", tc.name, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeNotFound, resp.Code)
			assert.Equal(t, traceID, resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertMsgNoSecretLeaks(t, logs, w.Body.String(), secrets)

			entries := parseMsgLogEntries(t, logs)
			var sawClientErr, sawAccess bool
			for _, entry := range entries {
				switch entry["message"] {
				case "http_client_error_response":
					sawClientErr = true
					assert.Equal(t, "debug", entry["level"])
					assert.Equal(t, traceID, entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(tc.userID), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeNotFound, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusNotFound), entry[numan_log.LogKeyHTTPStatus])
				case "http_request_completed":
					sawAccess = true
					assert.Equal(t, "debug", entry["level"])
					assert.Equal(t, traceID, entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(http.StatusNotFound), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawClientErr, "expected http_client_error_response for %s", tc.name)
			assert.True(t, sawAccess, "expected http_request_completed for %s", tc.name)
		}
	})

	t.Run("500 DB fallback error never leaks internal DSN in HTTP response and logs error with trace_id and user_id", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New(secrets.DBInternalDSN)
		}, nil)

		cases := []struct {
			name   string
			userID int64
			path   string
			body   []byte
		}{
			{
				name:   "get_messages_db_fallback_error",
				userID: 3001, // Not in L1 -> LeftMember falls back to Postgres FuncGetMember
				path:   "/messages/get",
				body:   []byte(`{"ConversationID":8201,"Limit":10,"Direction":"top"}`),
			},
			{
				name:   "get_reactions_db_fallback_error",
				userID: 1001,
				path:   "/messages/reactions/list",
				body:   []byte(`{"message_id":9201,"limit":20}`),
			},
		}

		for _, tc := range cases {
			logBuf.Reset()
			traceID := "trace-msg-500-db-" + tc.name
			router := buildMsgLoggingRouter(tc.userID, true, traceID, secrets)

			w := performMsgLoggingRequest(router, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusInternalServerError, w.Code, "case=%s body=%s", tc.name, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeDatabaseError, resp.Code)
			assert.Equal(t, traceID, resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertMsgNoSecretLeaks(t, logs, w.Body.String(), secrets)

			entries := parseMsgLogEntries(t, logs)
			var sawErrorLog, sawAccessErr bool
			for _, entry := range entries {
				switch entry["message"] {
				case "http_error_response":
					sawErrorLog = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, traceID, entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(tc.userID), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeDatabaseError, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				case "http_request_completed":
					sawAccessErr = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, traceID, entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawErrorLog, "expected http_error_response for %s", tc.name)
			assert.True(t, sawAccessErr, "expected http_request_completed for %s", tc.name)
		}
	})

	t.Run("500 Redis unavailable across both routes emits error log with trace_id and user_id and leaks no secrets", func(t *testing.T) {
		restoreRedis := test.DisableTestRedis(t)
		defer restoreRedis()

		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New(secrets.DBInternalDSN)
		}, nil)

		cases := []struct {
			name string
			path string
			body []byte
		}{
			{
				name: "get_messages_redis_down",
				path: "/messages/get",
				body: []byte(`{"ConversationID":8201,"Limit":10,"Direction":"top"}`),
			},
			{
				name: "get_reactions_redis_down",
				path: "/messages/reactions/list",
				body: []byte(`{"message_id":9201,"limit":20}`),
			},
		}

		for _, tc := range cases {
			logBuf.Reset()
			traceID := "trace-msg-500-redis-" + tc.name
			router := buildMsgLoggingRouter(int64(1001), true, traceID, secrets)

			w := performMsgLoggingRequest(router, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusInternalServerError, w.Code, "case=%s body=%s", tc.name, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, traceID, resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertMsgNoSecretLeaks(t, logs, w.Body.String(), secrets)

			entries := parseMsgLogEntries(t, logs)
			var sawErrorLog, sawAccessErr bool
			for _, entry := range entries {
				switch entry["message"] {
				case "http_error_response":
					sawErrorLog = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, traceID, entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(1001), entry[numan_log.LogKeyUserID])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				case "http_request_completed":
					sawAccessErr = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, traceID, entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawErrorLog, "expected http_error_response for %s", tc.name)
			assert.True(t, sawAccessErr, "expected http_request_completed for %s", tc.name)
		}
	})
}
