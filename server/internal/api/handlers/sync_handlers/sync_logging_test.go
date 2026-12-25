package sync_handlers_test

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/sync_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/notification_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type syncTestSecrets struct {
	JWT           string
	HMACSig       string
	HMACSecret    string
	PasswordHash  string
	TOTPSecret    string
	DeviceID      string
	DBInternalDSN string
}

func defaultSyncTestSecrets() syncTestSecrets {
	return syncTestSecrets{
		JWT:           "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.SENTINEL_SYNC_JWT_PAYLOAD.sentinel_sig",
		HMACSig:       "deadbeefcafebabe_SENTINEL_SYNC_HMAC_SIG_998877",
		HMACSecret:    "SENTINEL_SYNC_HMAC_SECRET_DO_NOT_LOG_123456",
		PasswordHash:  "$2a$10$SENTINEL_SYNC_PASSWORD_HASH_BCRYPT_XYZ",
		TOTPSecret:    "SENTINEL_SYNC_TOTP_BASE32_SECRET_ABC",
		DeviceID:      "SENTINEL_SYNC_FIREBASE_DEVICE_ID_987654",
		DBInternalDSN: "postgres://numan_svc:SENTINEL_SYNC_DB_PASS@10.0.0.99:5432/numan?sslmode=disable",
	}
}

type safeSyncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *safeSyncLogBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *safeSyncLogBuffer) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf.Reset()
}

func (s *safeSyncLogBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func captureSyncTestLogger(t *testing.T) *safeSyncLogBuffer {
	t.Helper()
	buf := &safeSyncLogBuffer{}
	origLog := logger.Log
	origLevel := zerolog.GlobalLevel()
	zerolog.SetGlobalLevel(zerolog.DebugLevel)
	logger.Log = zerolog.New(buf)
	t.Cleanup(func() {
		logger.Log = origLog
		zerolog.SetGlobalLevel(origLevel)
	})
	return buf
}

func buildSyncLoggingRouter(userIDVal any, hasUser bool, traceID, sessionID string, secrets syncTestSecrets) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(middleware.AccessLogMiddleware())
	r.Use(func(c *gin.Context) {
		ctx := c.Request.Context()
		if traceID != "" {
			c.Set(numan_log.LogKeyTraceID, traceID)
			ctx = numan_log.WithTraceID(ctx, traceID)
		}
		if hasUser {
			c.Set("userID", userIDVal)
			if id, ok := userIDVal.(int64); ok && id > 0 {
				ctx = numan_log.WithUserID(ctx, id)
			}
		}
		if sessionID != "" {
			c.Set(numan_log.LogKeySessionID, sessionID)
			ctx = numan_log.WithSessionID(ctx, sessionID)
		}
		c.Set("firebaseInstallationID", secrets.DeviceID)
		c.Set("hmac_secret", secrets.HMACSecret)
		c.Set("password_hash", secrets.PasswordHash)
		c.Set("totp_secret", secrets.TOTPSecret)
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	})
	r.POST("/sync/inbox", sync_handlers.SyncInboxHandler)
	r.POST("/sync/identity", sync_handlers.SyncIdentityHandler)
	r.POST("/sync/activity", sync_handlers.SyncActivityHandler)
	r.POST("/sync/deltas", sync_handlers.GetDeltasHandler)
	r.POST("/sync/messages", sync_handlers.SyncMessagesHandler)
	return r
}

func performSyncLoggingRequest(r *gin.Engine, path string, body []byte, secrets syncTestSecrets) *httptest.ResponseRecorder {
	var bodyReader *bytes.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	} else {
		bodyReader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(http.MethodPost, path, bodyReader)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+secrets.JWT)
	req.Header.Set("X-Signature", secrets.HMACSig)
	req.Header.Set("X-Secret", secrets.HMACSecret)
	req.Header.Set("X-Device-ID", secrets.DeviceID)
	req.Header.Set("X-Password-Hash", secrets.PasswordHash)
	req.Header.Set("X-TOTP-Secret", secrets.TOTPSecret)
	req.RemoteAddr = "198.51.100.42:54321"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func assertNoSyncSecretLeaks(t *testing.T, logs, respBody string, secrets syncTestSecrets) {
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
	assert.NotContains(t, respBody, secrets.DBInternalDSN, "HTTP response must never leak internal DB DSN")
	for _, internalLeak := range []string{
		"strconv.ParseInt",
		"clé 'userID' introuvable",
		"struct {}",
		"invalid character",
		"unexpected EOF",
		"redis client is nil",
		"PostgresDB",
		"postgres://",
		"10.0.0.99",
	} {
		assert.NotContains(t, respBody, internalLeak, "HTTP response must never leak internal detail %q", internalLeak)
	}
}

func parseSyncLogEntries(t *testing.T, raw string) []map[string]any {
	t.Helper()
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	lines := strings.Split(trimmed, "\n")
	entries := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry), "invalid log JSON line: %s", line)
		entries = append(entries, entry)
	}
	return entries
}

func mockSyncUserRowsWithSecrets(userID int64, username string, secrets syncTestSecrets) driver.Rows {
	now := domain.NowTime().UTC()
	return test.NewMockRows(
		[]string{
			"id", "username", "email", "email_verified", "phone", "phone_verified",
			"password_hash", "first_name", "last_name", "birthdate", "sex", "bio",
			"profile_picture_id", "grade", "location", "school", "work", "badges",
			"desactivated", "banned", "ban_reason", "ban_expires_at", "created_at", "updated_at",
			"two_factor_enabled", "two_factor_method", "totp_secret", "trust_score", "last_infraction_at",
		},
		[][]driver.Value{{
			userID, username, username + "@example.com", true, "+33612345678", true,
			secrets.PasswordHash, "Alice", "Dupont", "2000-01-01T00:00:00Z", 1, "Bio",
			nil, 0, "Paris", nil, nil, "{}",
			false, false, nil, nil, now, now,
			true, 1, secrets.TOTPSecret, 0.80, int64(0),
		}},
	)
}

func mockSyncMemberRows(memberID, convID, userID int64, role int) driver.Rows {
	now := domain.NowMillis()
	return test.NewMockRows(
		[]string{
			"id", "conversation_id", "user_id", "role", "settings",
			"joined_at", "unread_count", "frozen_message_id", "last_read_message_id", "created_at", "updated_at",
		},
		[][]driver.Value{{
			memberID, convID, userID, role, "{}",
			now, int64(0), nil, nil, now, now,
		}},
	)
}

func TestSyncHandlers_NominalRoutes_StructuredLoggingAndZeroSecretLeaks(t *testing.T) {
	_ = test.SetupTestRedis(t)
	logBuf := captureSyncTestLogger(t)
	secrets := defaultSyncTestSecrets()

	ctx := context.Background()
	now := domain.NowMillis()

	// Seed Inbox activity marker (L1)
	require.NoError(t, redis.InboxActivity.SetPrimitive(ctx, int64(42), int64(1000)))

	// Seed UserSettings (L1) for SyncIdentity
	require.NoError(t, object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{
		ID:        1,
		UserID:    42,
		UpdatedAt: now,
	}))

	// Seed Notification & Actor (L1) for SyncActivity
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(2002), lite_models.UserLiteRequest{
		ID:       2002,
		Username: "bob_sync",
	}))
	require.NoError(t, object_cache_service.SetNotificationInObjectCache(ctx, notification_models.NotificationPayload{
		ID:        9001,
		UserID:    42,
		ActorID:   2002,
		Type:      "like",
		TargetID:  555,
		CreatedAt: now,
	}))
	require.NoError(t, redis.NotificationsZSet.ZAdd(ctx, int64(42), float64(now), strconv.FormatInt(9001, 10)))

	// Seed UserSyncLedger (L1) for GetDeltas
	require.NoError(t, redis.UserSyncLedger.ZAdd(ctx, int64(42), float64(now), "8001"))

	// Seed Conversation, Active Member, Banned Member, Message & ConvMessageLedger (L1) for SyncMessages
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conversation_models.ConversationPayload{
		ID:        8001,
		Type:      variables.ConversationTypeGroup,
		Title:     "Sync Logging Group",
		State:     variables.ConversationStateActive,
		CreatedAt: now,
		UpdatedAt: now,
	}))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID:             101,
		ConversationID: 8001,
		UserID:         42,
		Role:           variables.MemberRoleNormal,
		Settings:       member_models.DefaultMemberSettings(variables.ConversationTypeGroup),
		JoinedAt:       now,
		CreatedAt:      now,
		UpdatedAt:      now,
	}))
	require.NoError(t, object_cache_service.SetMessageInObjectCache(ctx, message_models.MessagePayload{
		ID:             9501,
		ConversationID: 8001,
		SenderID:       2002,
		Content:        "Sync message delta payload",
		Visibility:     true,
		CreatedAt:      now,
		UpdatedAt:      now,
	}))
	require.NoError(t, redis.ConvMessageLedger.ZAdd(ctx, int64(8001), float64(now), strconv.FormatInt(9501, 10)))

	t.Run("POST /sync/inbox 200 emits info access log with trace_id, user_id, session_id and zero secrets", func(t *testing.T) {
		logBuf.Reset()
		r := buildSyncLoggingRouter(int64(42), true, "trace-sync-inbox-200", "sess-sync-inbox-200", secrets)
		w := performSyncLoggingRequest(r, "/sync/inbox", []byte(`{"client_updated_at":2000}`), secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out sync_models.SyncInboxOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.False(t, out.NeedUpdate)
		assert.Equal(t, int64(1000), out.ServerUpdated)

		logs := logBuf.String()
		assertNoSyncSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseSyncLogEntries(t, logs)
		var sawAccess bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawAccess = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-sync-inbox-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
				assert.Equal(t, "sess-sync-inbox-200", entry[numan_log.LogKeySessionID])
				assert.Equal(t, http.MethodPost, entry[numan_log.LogKeyMethod])
				assert.Equal(t, "/sync/inbox", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
				_, hasLatency := entry[numan_log.LogKeyLatency]
				assert.True(t, hasLatency)
			}
		}
		assert.True(t, sawAccess, "expected http_request_completed log")
	})

	t.Run("POST /sync/identity 200 strips password_hash and totp_secret and logs cleanly", func(t *testing.T) {
		_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return mockSyncUserRowsWithSecrets(42, "alice_sync_log", secrets), nil
		}, nil)
		defer dbCleanup()

		logBuf.Reset()
		r := buildSyncLoggingRouter(int64(42), true, "trace-sync-identity-200", "sess-sync-identity-200", secrets)
		w := performSyncLoggingRequest(r, "/sync/identity", []byte(`{"profile_updated_at":0,"settings_updated_at":0}`), secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		// Allow async L3->L2 heal goroutine to complete before logger/miniredis reset.
		time.Sleep(25 * time.Millisecond)

		var out sync_models.SyncIdentityOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.True(t, out.ProfileUpdated)
		assert.Equal(t, "alice_sync_log", out.Profile.Username)
		assert.True(t, out.SettingsUpdated)

		logs := logBuf.String()
		assertNoSyncSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseSyncLogEntries(t, logs)
		var sawAccess bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawAccess = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-sync-identity-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
				assert.Equal(t, "sess-sync-identity-200", entry[numan_log.LogKeySessionID])
				assert.Equal(t, "/sync/identity", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccess, "expected http_request_completed log")
	})

	t.Run("POST /sync/activity 200 emits info access log with trace_id and user_id and zero secrets", func(t *testing.T) {
		logBuf.Reset()
		r := buildSyncLoggingRouter(int64(42), true, "trace-sync-activity-200", "sess-sync-activity-200", secrets)
		w := performSyncLoggingRequest(r, "/sync/activity", []byte(`{"client_updated_at":0,"read_up_to_id":0}`), secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out sync_models.SyncActivityOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.True(t, out.NeedUpdate)
		require.Len(t, out.Notifications, 1)
		assert.Equal(t, int64(9001), out.Notifications[0].ID)

		logs := logBuf.String()
		assertNoSyncSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseSyncLogEntries(t, logs)
		var sawAccess bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawAccess = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-sync-activity-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
				assert.Equal(t, "sess-sync-activity-200", entry[numan_log.LogKeySessionID])
				assert.Equal(t, "/sync/activity", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccess, "expected http_request_completed log")
	})

	t.Run("POST /sync/deltas 200 emits info access log with trace_id and user_id and zero secrets", func(t *testing.T) {
		logBuf.Reset()
		r := buildSyncLoggingRouter(int64(42), true, "trace-sync-deltas-200", "sess-sync-deltas-200", secrets)
		w := performSyncLoggingRequest(r, "/sync/deltas", []byte(`{"since_ms":0}`), secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out sync_models.GetDeltasOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, []int64{8001}, out.ModifiedConversationIDs)

		logs := logBuf.String()
		assertNoSyncSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseSyncLogEntries(t, logs)
		var sawAccess bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawAccess = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-sync-deltas-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
				assert.Equal(t, "sess-sync-deltas-200", entry[numan_log.LogKeySessionID])
				assert.Equal(t, "/sync/deltas", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccess, "expected http_request_completed log")
	})

	t.Run("POST /sync/messages 200 emits info access log with trace_id and user_id and zero secrets", func(t *testing.T) {
		logBuf.Reset()
		r := buildSyncLoggingRouter(int64(42), true, "trace-sync-messages-200", "sess-sync-messages-200", secrets)
		w := performSyncLoggingRequest(r, "/sync/messages", []byte(`{"conversation_id":8001,"since_ms":0}`), secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out sync_models.SyncMessagesOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		require.Len(t, out.Messages, 1)
		assert.Equal(t, int64(9501), out.Messages[0].ID)
		assert.Equal(t, "bob_sync", out.Messages[0].SenderUsername)

		logs := logBuf.String()
		assertNoSyncSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseSyncLogEntries(t, logs)
		var sawAccess bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawAccess = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-sync-messages-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
				assert.Equal(t, "sess-sync-messages-200", entry[numan_log.LogKeySessionID])
				assert.Equal(t, "/sync/messages", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccess, "expected http_request_completed log")
	})
}

func TestSyncHandlers_ErrorPaths_StructuredLoggingAndZeroSecretLeaks(t *testing.T) {
	_ = test.SetupTestRedis(t)
	logBuf := captureSyncTestLogger(t)
	secrets := defaultSyncTestSecrets()

	ctx := context.Background()
	now := domain.NowMillis()
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conversation_models.ConversationPayload{
		ID:        8001,
		Type:      variables.ConversationTypeGroup,
		Title:     "Sync Error Test Group",
		State:     variables.ConversationStateActive,
		CreatedAt: now,
		UpdatedAt: now,
	}))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID:             102,
		ConversationID: 8001,
		UserID:         777,
		Role:           variables.MemberRoleBanned,
		Settings:       member_models.DefaultMemberSettings(variables.ConversationTypeGroup),
		JoinedAt:       now,
		CreatedAt:      now,
		UpdatedAt:      now,
	}))

	allRoutes := []struct {
		name      string
		path      string
		validBody []byte
	}{
		{name: "SyncInbox", path: "/sync/inbox", validBody: []byte(`{"client_updated_at":0}`)},
		{name: "SyncIdentity", path: "/sync/identity", validBody: []byte(`{"profile_updated_at":0,"settings_updated_at":0}`)},
		{name: "SyncActivity", path: "/sync/activity", validBody: []byte(`{"client_updated_at":0,"read_up_to_id":0}`)},
		{name: "GetDeltas", path: "/sync/deltas", validBody: []byte(`{"since_ms":0}`)},
		{name: "SyncMessages", path: "/sync/messages", validBody: []byte(`{"conversation_id":8001,"since_ms":0}`)},
	}

	t.Run("400 malformed JSON, Validate() bounds, string userID, and zero userID emit debug logs with trace_id", func(t *testing.T) {
		badPayloads := []struct {
			name string
			path string
			body []byte
		}{
			{name: "inbox_malformed", path: "/sync/inbox", body: []byte(`{malformed`)},
			{name: "inbox_negative", path: "/sync/inbox", body: []byte(`{"client_updated_at":-1}`)},
			{name: "identity_malformed", path: "/sync/identity", body: []byte(`{malformed`)},
			{name: "identity_neg_profile", path: "/sync/identity", body: []byte(`{"profile_updated_at":-1}`)},
			{name: "identity_neg_settings", path: "/sync/identity", body: []byte(`{"settings_updated_at":-2}`)},
			{name: "activity_malformed", path: "/sync/activity", body: []byte(`{malformed`)},
			{name: "activity_neg_client", path: "/sync/activity", body: []byte(`{"client_updated_at":-1}`)},
			{name: "activity_neg_read_id", path: "/sync/activity", body: []byte(`{"read_up_to_id":-5}`)},
			{name: "deltas_malformed", path: "/sync/deltas", body: []byte(`{malformed`)},
			{name: "deltas_neg_since", path: "/sync/deltas", body: []byte(`{"since_ms":-1}`)},
			{name: "messages_malformed", path: "/sync/messages", body: []byte(`{malformed`)},
			{name: "messages_missing_conv", path: "/sync/messages", body: []byte(`{"since_ms":0}`)},
			{name: "messages_neg_since", path: "/sync/messages", body: []byte(`{"conversation_id":8001,"since_ms":-1}`)},
		}

		for _, tc := range badPayloads {
			logBuf.Reset()
			traceID := "trace-sync-400-" + tc.name
			r := buildSyncLoggingRouter(int64(42), true, traceID, "sess-sync-400", secrets)
			w := performSyncLoggingRequest(r, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "case=%s body=%s", tc.name, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, traceID, resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertNoSyncSecretLeaks(t, logs, w.Body.String(), secrets)

			entries := parseSyncLogEntries(t, logs)
			var sawClientErr, sawAccess bool
			for _, entry := range entries {
				switch entry["message"] {
				case "http_client_error_response":
					sawClientErr = true
					assert.Equal(t, "debug", entry["level"])
					assert.Equal(t, traceID, entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeInvalidPayload, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusBadRequest), entry[numan_log.LogKeyHTTPStatus])
				case "http_request_completed":
					sawAccess = true
					assert.Equal(t, "debug", entry["level"])
					assert.Equal(t, float64(http.StatusBadRequest), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawClientErr, "expected http_client_error_response for %s", tc.name)
			assert.True(t, sawAccess, "expected http_request_completed for %s", tc.name)
		}

		for _, uidCase := range []struct {
			name string
			val  any
		}{
			{name: "string_uid", val: "not-a-number"},
			{name: "zero_uid", val: int64(0)},
		} {
			for _, rt := range allRoutes {
				logBuf.Reset()
				traceID := "trace-sync-400-" + uidCase.name + "-" + rt.name
				r := buildSyncLoggingRouter(uidCase.val, true, traceID, "", secrets)
				w := performSyncLoggingRequest(r, rt.path, rt.validBody, secrets)
				require.Equal(t, http.StatusBadRequest, w.Code, "case=%s route=%s", uidCase.name, rt.path)

				var resp numan_error.PublicErrorResponse
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
				assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
				assert.Equal(t, traceID, resp.TraceID)
				assertNoSyncSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
			}
		}
	})

	t.Run("401 missing/corrupt userID and JWT+HMAC middleware rejections emit warn logs without secret leaks", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			uid      any
			hasUser  bool
			wantCode string
		}{
			{name: "missing_uid", uid: nil, hasUser: false, wantCode: numan_error.CodeUserIsNotIdentified},
			{name: "corrupt_uid", uid: struct{}{}, hasUser: true, wantCode: numan_error.CodeUnauthorized},
		} {
			for _, rt := range allRoutes {
				logBuf.Reset()
				traceID := "trace-sync-401-" + tc.name + "-" + rt.name
				r := buildSyncLoggingRouter(tc.uid, tc.hasUser, traceID, "", secrets)
				w := performSyncLoggingRequest(r, rt.path, rt.validBody, secrets)
				require.Equal(t, http.StatusUnauthorized, w.Code, "case=%s route=%s", tc.name, rt.path)

				var resp numan_error.PublicErrorResponse
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
				assert.Equal(t, tc.wantCode, resp.Code)
				assert.Equal(t, traceID, resp.TraceID)

				logs := logBuf.String()
				assertNoSyncSecretLeaks(t, logs, w.Body.String(), secrets)

				entries := parseSyncLogEntries(t, logs)
				var sawSecWarn, sawAccess bool
				for _, entry := range entries {
					switch entry["message"] {
					case "http_security_error_response":
						sawSecWarn = true
						assert.Equal(t, "warn", entry["level"])
						assert.Equal(t, traceID, entry[numan_log.LogKeyTraceID])
						assert.Equal(t, tc.wantCode, entry[numan_log.LogKeyErrorCode])
						assert.Equal(t, float64(http.StatusUnauthorized), entry[numan_log.LogKeyHTTPStatus])
					case "http_request_completed":
						sawAccess = true
						assert.Equal(t, "warn", entry["level"])
						assert.Equal(t, float64(http.StatusUnauthorized), entry[numan_log.LogKeyHTTPStatus])
					}
				}
				assert.True(t, sawSecWarn, "expected http_security_error_response for %s", rt.path)
				assert.True(t, sawAccess, "expected http_request_completed for %s", rt.path)
			}
		}

		// Real JWT + HMAC middleware pipeline mounted on all 5 /sync/* routes
		t.Setenv("JWT_SECRET", "unit_test_jwt_signing_key_sync")
		validTokenObj := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"sub": int64(42),
			"dev": secrets.DeviceID,
			"exp": time.Now().Add(time.Hour).Unix(),
		})
		signedValidJWT, errSign := validTokenObj.SignedString([]byte("unit_test_jwt_signing_key_sync"))
		require.NoError(t, errSign)

		require.NoError(t, cache_service.SetSessionInCache(ctx, auth_models.SessionsPayload{
			ID:                     8888,
			UserID:                 42,
			FirebaseInstallationID: secrets.DeviceID,
			CurrentSecret:          secrets.HMACSecret,
			ExpiresAt:              domain.NowMillis() + 3600000,
		}))

		secRouter := gin.New()
		secRouter.Use(middleware.AccessLogMiddleware())
		secRouter.Use(func(c *gin.Context) {
			c.Set(numan_log.LogKeyTraceID, "trace-sync-mw-401")
			c.Request = c.Request.WithContext(numan_log.WithTraceID(c.Request.Context(), "trace-sync-mw-401"))
			c.Next()
		})
		secGroup := secRouter.Group("/")
		secGroup.Use(middleware.JWTMiddleware())
		secGroup.Use(middleware.HMACMiddleware())
		secGroup.POST("/sync/inbox", sync_handlers.SyncInboxHandler)
		secGroup.POST("/sync/identity", sync_handlers.SyncIdentityHandler)
		secGroup.POST("/sync/activity", sync_handlers.SyncActivityHandler)
		secGroup.POST("/sync/deltas", sync_handlers.GetDeltasHandler)
		secGroup.POST("/sync/messages", sync_handlers.SyncMessagesHandler)

		for _, rt := range allRoutes {
			// Invalid sentinel JWT -> 401 INVALID_TOKEN
			logBuf.Reset()
			wInvalidJWT := performSyncLoggingRequest(secRouter, rt.path, rt.validBody, secrets)
			require.Equal(t, http.StatusUnauthorized, wInvalidJWT.Code, "route=%s", rt.path)
			var respJWT numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wInvalidJWT.Body.Bytes(), &respJWT))
			assert.Equal(t, numan_error.CodeInvalidToken, respJWT.Code)
			assert.Equal(t, "trace-sync-mw-401", respJWT.TraceID)
			assertNoSyncSecretLeaks(t, logBuf.String(), wInvalidJWT.Body.String(), secrets)
			assert.NotContains(t, logBuf.String(), signedValidJWT)

			// Valid JWT + invalid sentinel HMAC -> 401 INVALID_HMAC
			logBuf.Reset()
			reqBadHMAC := httptest.NewRequest(http.MethodPost, rt.path, bytes.NewReader(rt.validBody))
			reqBadHMAC.Header.Set("Content-Type", "application/json")
			reqBadHMAC.Header.Set("Authorization", "Bearer "+signedValidJWT)
			reqBadHMAC.Header.Set("X-Timestamp", strconv.FormatInt(domain.TimeToSeconds(domain.NowTime()), 10))
			reqBadHMAC.Header.Set("X-Signature", secrets.HMACSig)
			wBadHMAC := httptest.NewRecorder()
			secRouter.ServeHTTP(wBadHMAC, reqBadHMAC)
			require.Equal(t, http.StatusUnauthorized, wBadHMAC.Code, "route=%s body=%s", rt.path, wBadHMAC.Body.String())

			var respHMAC numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wBadHMAC.Body.Bytes(), &respHMAC))
			assert.Equal(t, numan_error.CodeInvalidHMAC, respHMAC.Code)
			assert.Equal(t, "trace-sync-mw-401", respHMAC.TraceID)
			assertNoSyncSecretLeaks(t, logBuf.String(), wBadHMAC.Body.String(), secrets)
			assert.NotContains(t, logBuf.String(), signedValidJWT)
			assert.Contains(t, logBuf.String(), `"http_security_error_response"`)
		}
	})

	t.Run("403 banned member on /sync/messages emits warn security log with trace_id and user_id", func(t *testing.T) {
		logBuf.Reset()
		r := buildSyncLoggingRouter(int64(777), true, "trace-sync-403-banned", "sess-sync-403", secrets)
		w := performSyncLoggingRequest(r, "/sync/messages", []byte(`{"conversation_id":8001,"since_ms":0}`), secrets)
		require.Equal(t, http.StatusForbidden, w.Code, "body=%s", w.Body.String())

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeForbidden, resp.Code)
		assert.Equal(t, "trace-sync-403-banned", resp.TraceID)
		assert.NotEmpty(t, resp.Error)

		logs := logBuf.String()
		assertNoSyncSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseSyncLogEntries(t, logs)
		var sawSecWarn, sawAccess bool
		for _, entry := range entries {
			switch entry["message"] {
			case "http_security_error_response":
				sawSecWarn = true
				assert.Equal(t, "warn", entry["level"])
				assert.Equal(t, "trace-sync-403-banned", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(777), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeForbidden, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusForbidden), entry[numan_log.LogKeyHTTPStatus])
			case "http_request_completed":
				sawAccess = true
				assert.Equal(t, "warn", entry["level"])
				assert.Equal(t, float64(http.StatusForbidden), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawSecWarn, "expected http_security_error_response for 403")
		assert.True(t, sawAccess, "expected http_request_completed for 403")
	})

	t.Run("404 missing user on /sync/identity, missing member on /sync/messages, and unmatched route emit structured logs", func(t *testing.T) {
		_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)
		defer dbCleanup()

		// 1. /sync/identity missing user -> 404 CodeNotFound
		logBuf.Reset()
		rIdentity := buildSyncLoggingRouter(int64(40404), true, "trace-sync-404-identity", "sess-sync-404", secrets)
		wId := performSyncLoggingRequest(rIdentity, "/sync/identity", []byte(`{"profile_updated_at":0,"settings_updated_at":0}`), secrets)
		require.Equal(t, http.StatusNotFound, wId.Code, "body=%s", wId.Body.String())

		var respId numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wId.Body.Bytes(), &respId))
		assert.Equal(t, numan_error.CodeNotFound, respId.Code)
		assert.Equal(t, "trace-sync-404-identity", respId.TraceID)
		assertNoSyncSecretLeaks(t, logBuf.String(), wId.Body.String(), secrets)

		entriesId := parseSyncLogEntries(t, logBuf.String())
		var sawClientErrId, sawAccessId bool
		for _, entry := range entriesId {
			switch entry["message"] {
			case "http_client_error_response":
				sawClientErrId = true
				assert.Equal(t, "debug", entry["level"])
				assert.Equal(t, "trace-sync-404-identity", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(40404), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeNotFound, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusNotFound), entry[numan_log.LogKeyHTTPStatus])
			case "http_request_completed":
				sawAccessId = true
				assert.Equal(t, "debug", entry["level"])
				assert.Equal(t, float64(http.StatusNotFound), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawClientErrId, "expected http_client_error_response for /sync/identity 404")
		assert.True(t, sawAccessId, "expected http_request_completed for /sync/identity 404")

		// 2. /sync/messages missing member in L1/L2/L3 -> 404 CodeNotFound
		logBuf.Reset()
		rMsg := buildSyncLoggingRouter(int64(40405), true, "trace-sync-404-messages", "sess-sync-404", secrets)
		wMsg := performSyncLoggingRequest(rMsg, "/sync/messages", []byte(`{"conversation_id":8001,"since_ms":0}`), secrets)
		require.Equal(t, http.StatusNotFound, wMsg.Code, "body=%s", wMsg.Body.String())

		var respMsg numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wMsg.Body.Bytes(), &respMsg))
		assert.Equal(t, numan_error.CodeNotFound, respMsg.Code)
		assert.Equal(t, "trace-sync-404-messages", respMsg.TraceID)
		assertNoSyncSecretLeaks(t, logBuf.String(), wMsg.Body.String(), secrets)

		// 3. Unmatched route -> 404 access log
		logBuf.Reset()
		wUnmatched := performSyncLoggingRequest(rMsg, "/sync/unknown", []byte(`{}`), secrets)
		require.Equal(t, http.StatusNotFound, wUnmatched.Code)
		logsUnmatched := logBuf.String()
		assertNoSyncSecretLeaks(t, logsUnmatched, wUnmatched.Body.String(), secrets)
		assert.Contains(t, logsUnmatched, `"http_request_completed"`)
		assert.Contains(t, logsUnmatched, `"route":"unmatched"`)
		assert.Contains(t, logsUnmatched, `"http_status":404`)
	})

	t.Run("500 Postgres L3 and Redis failures across all 5 routes emit error logs without leaking DSN or secrets", func(t *testing.T) {
		t.Cleanup(test.ResetCollections())
		mongo.Conversations = nil
		mongo.Notifications = nil

		// 1. Postgres L3 failure on /sync/identity and /sync/messages (DSN must not leak in HTTP body)
		_, dbErrCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New(secrets.DBInternalDSN)
		}, nil)

		for _, tc := range []struct {
			name string
			uid  int64
			path string
			body []byte
		}{
			{
				name: "sync_identity_db_500",
				uid:  50001,
				path: "/sync/identity",
				body: []byte(`{"profile_updated_at":0,"settings_updated_at":0}`),
			},
			{
				name: "sync_messages_left_member_db_500",
				uid:  50002,
				path: "/sync/messages",
				body: []byte(`{"conversation_id":8001,"since_ms":0}`),
			},
		} {
			logBuf.Reset()
			traceID := "trace-sync-500-" + tc.name
			r := buildSyncLoggingRouter(tc.uid, true, traceID, "sess-sync-500", secrets)
			w := performSyncLoggingRequest(r, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusInternalServerError, w.Code, "case=%s body=%s", tc.name, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeDatabaseError, resp.Code)
			assert.Equal(t, traceID, resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertNoSyncSecretLeaks(t, logs, w.Body.String(), secrets)

			entries := parseSyncLogEntries(t, logs)
			var sawErr, sawAccessErr bool
			for _, entry := range entries {
				switch entry["message"] {
				case "http_error_response":
					sawErr = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, traceID, entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(tc.uid), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeDatabaseError, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				case "http_request_completed":
					sawAccessErr = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawErr, "expected http_error_response for %s", tc.name)
			assert.True(t, sawAccessErr, "expected http_request_completed for %s", tc.name)
		}
		dbErrCleanup()

		// 2. Redis unavailable across /sync/deltas, /sync/messages, /sync/inbox, /sync/activity
		restoreRedis := test.DisableTestRedis(t)
		defer restoreRedis()

		// /sync/deltas -> 500 CACHE_ERROR
		logBuf.Reset()
		rDeltasDown := buildSyncLoggingRouter(int64(42), true, "trace-sync-500-deltas-redis", "sess-sync-500", secrets)
		wDeltasDown := performSyncLoggingRequest(rDeltasDown, "/sync/deltas", []byte(`{"since_ms":0}`), secrets)
		require.Equal(t, http.StatusInternalServerError, wDeltasDown.Code)
		var respDeltasDown numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wDeltasDown.Body.Bytes(), &respDeltasDown))
		assert.Equal(t, numan_error.CodeCacheError, respDeltasDown.Code)
		assert.Equal(t, "trace-sync-500-deltas-redis", respDeltasDown.TraceID)
		assertNoSyncSecretLeaks(t, logBuf.String(), wDeltasDown.Body.String(), secrets)
		assert.Contains(t, logBuf.String(), `"http_error_response"`)

		// /sync/messages with valid member from L3 Postgres while Redis is down -> 500 CACHE_ERROR on GetModifiedMessageIDs
		_, dbMemberCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "func_get_member") {
				return mockSyncMemberRows(103, 8001, 42, variables.MemberRoleNormal), nil
			}
			return nil, numan_error.New(secrets.DBInternalDSN)
		}, nil)
		defer dbMemberCleanup()

		logBuf.Reset()
		rMsgDown := buildSyncLoggingRouter(int64(42), true, "trace-sync-500-messages-redis", "sess-sync-500", secrets)
		wMsgDown := performSyncLoggingRequest(rMsgDown, "/sync/messages", []byte(`{"conversation_id":8001,"since_ms":0}`), secrets)
		require.Equal(t, http.StatusInternalServerError, wMsgDown.Code, "body=%s", wMsgDown.Body.String())
		// Allow async L2 heal goroutine inside LeftMember to settle cleanly.
		time.Sleep(25 * time.Millisecond)

		var respMsgDown numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wMsgDown.Body.Bytes(), &respMsgDown))
		assert.Equal(t, numan_error.CodeCacheError, respMsgDown.Code)
		assert.Equal(t, "trace-sync-500-messages-redis", respMsgDown.TraceID)
		assertNoSyncSecretLeaks(t, logBuf.String(), wMsgDown.Body.String(), secrets)
		assert.Contains(t, logBuf.String(), `"http_error_response"`)

		// /sync/inbox with Redis down and Postgres error -> warn marker init + 500 DATABASE_ERROR
		logBuf.Reset()
		rInboxDown := buildSyncLoggingRouter(int64(42), true, "trace-sync-500-inbox-redis", "sess-sync-500", secrets)
		wInboxDown := performSyncLoggingRequest(rInboxDown, "/sync/inbox", []byte(`{"client_updated_at":0}`), secrets)
		require.Equal(t, http.StatusInternalServerError, wInboxDown.Code, "body=%s", wInboxDown.Body.String())
		var respInboxDown numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wInboxDown.Body.Bytes(), &respInboxDown))
		assert.Equal(t, numan_error.CodeDatabaseError, respInboxDown.Code)
		assert.Equal(t, "trace-sync-500-inbox-redis", respInboxDown.TraceID)
		assertNoSyncSecretLeaks(t, logBuf.String(), wInboxDown.Body.String(), secrets)
		assert.Contains(t, logBuf.String(), `"sync_inbox_activity_marker_init_failed"`)
		assert.Contains(t, logBuf.String(), `"http_error_response"`)

		// /sync/activity with Redis down and Mongo nil -> 500 DATABASE_ERROR
		logBuf.Reset()
		rActDown := buildSyncLoggingRouter(int64(42), true, "trace-sync-500-activity-redis", "sess-sync-500", secrets)
		wActDown := performSyncLoggingRequest(rActDown, "/sync/activity", []byte(`{"client_updated_at":0,"read_up_to_id":0}`), secrets)
		require.Equal(t, http.StatusInternalServerError, wActDown.Code, "body=%s", wActDown.Body.String())
		var respActDown numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wActDown.Body.Bytes(), &respActDown))
		assert.Equal(t, numan_error.CodeDatabaseError, respActDown.Code)
		assert.Equal(t, "trace-sync-500-activity-redis", respActDown.TraceID)
		assertNoSyncSecretLeaks(t, logBuf.String(), wActDown.Body.String(), secrets)
		assert.Contains(t, logBuf.String(), `"http_error_response"`)
	})
}
