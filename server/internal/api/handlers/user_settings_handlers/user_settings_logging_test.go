package user_settings_handlers_test

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/user_settings_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type userSettingsTestSecrets struct {
	JWT          string
	HMACSig      string
	HMACSecret   string
	DeviceID     string
	PasswordHash string
	TOTPSecret   string
	DBInternal   string
}

func defaultUserSettingsTestSecrets() userSettingsTestSecrets {
	return userSettingsTestSecrets{
		JWT:          "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.sentinel_jwt_payload.sentinel_sig",
		HMACSig:      "deadbeefcafebabe_sentinel_hmac_signature_998877",
		HMACSecret:   "sentinel_hmac_shared_secret_do_not_log_123456",
		DeviceID:     "sentinel-firebase-device-id-xyz-987654",
		PasswordHash: "$2a$10$SENTINEL_BCRYPT_PASSWORD_HASH_DO_NOT_LOG",
		TOTPSecret:   "JBSWY3DPEHPK3PXPSENTINELTOTP",
		DBInternal:   "pq: password=SENTINEL_DB_PASS host=10.0.0.99",
	}
}

func captureUserSettingsLogger(t *testing.T) *bytes.Buffer {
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

func buildUserSettingsLoggingRouter(userIDVal any, hasUser bool, traceID, sessionID string, secrets userSettingsTestSecrets) *gin.Engine {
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
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	})

	r.POST("/check-username", user_settings_handlers.CheckUsernameHandler)
	r.PUT("/settings/profile/update", user_settings_handlers.UpdateProfileHandler)
	r.PUT("/settings/privacy/update", user_settings_handlers.UpdatePrivacyHandler)
	r.PUT("/settings/notifications/update", user_settings_handlers.UpdateNotificationsHandler)
	r.PUT("/settings/display/update", user_settings_handlers.UpdateDisplayHandler)
	return r
}

func performUserSettingsLoggingRequest(r *gin.Engine, method, path string, body []byte, secrets userSettingsTestSecrets) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+secrets.JWT)
	req.Header.Set("X-Signature", secrets.HMACSig)
	req.Header.Set("X-Secret", secrets.HMACSecret)
	req.Header.Set("X-Timestamp", "1700000000")
	req.Header.Set("X-Device-ID", secrets.DeviceID)
	req.Header.Set("X-Password-Hash", secrets.PasswordHash)
	req.Header.Set("X-TOTP-Secret", secrets.TOTPSecret)
	req.RemoteAddr = "198.51.100.42:51234"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func assertUserSettingsNoSecretLeaks(t *testing.T, logs string, respBody string, secrets userSettingsTestSecrets) {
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
	for _, internalLeak := range []string{
		secrets.DBInternal,
		"SENTINEL_DB_PASS",
		"strconv.ParseInt",
		"sql:",
		"mongo:",
		"invalid character",
		"redis client is nil",
		"redis core client not initialized",
		"clé 'userID' introuvable",
		"struct {}",
	} {
		assert.NotContains(t, respBody, internalLeak, "HTTP response must never leak internal detail %q", internalLeak)
	}
}

func parseUserSettingsLogEntries(t *testing.T, raw string) []map[string]any {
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
		require.NoError(t, json.Unmarshal([]byte(line), &entry), "invalid JSON log line: %s", line)
		entries = append(entries, entry)
	}
	return entries
}

func clearUserSettingsWriteBehindQueue(t *testing.T, srv *test.FakeRedisServer) {
	t.Helper()
	for _, k := range srv.Keys("request_cache:q:*") {
		srv.DeleteKey(k)
	}
}

func mockUserSettingsProfileDB(userID int64, username string, oldAvatarID int64, uniqueTaken bool, secrets userSettingsTestSecrets) func(string, []driver.NamedValue) (driver.Rows, error) {
	now := domain.NowTime().UTC()
	return func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "func_check_unique") {
			return test.NewMockRows([]string{"exists"}, [][]driver.Value{{uniqueTaken}}), nil
		}
		var picVal driver.Value
		if oldAvatarID > 0 {
			picVal = oldAvatarID
		}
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
				picVal, 0, "Paris", nil, nil, "{}",
				false, false, nil, nil, now, now,
				true, 1, secrets.TOTPSecret, 0.85, int64(0),
			}},
		), nil
	}
}

func TestUserSettingsHandlers_NominalLoggingL1AndWriteBehind(t *testing.T) {
	srv := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	logBuf := captureUserSettingsLogger(t)
	secrets := defaultUserSettingsTestSecrets()
	ctx := context.Background()

	t.Run("POST /check-username 200 emits info access log, zero write-behind, zero secret leaks", func(t *testing.T) {
		logBuf.Reset()
		clearUserSettingsWriteBehindQueue(t, srv)
		_, dbCleanup := test.SetupMockDB(t, mockUserSettingsProfileDB(42, "alice", 0, false, secrets), nil)
		defer dbCleanup()

		r := buildUserSettingsLoggingRouter(nil, false, "trace-us-check-200", "", secrets)
		w := performUserSettingsLoggingRequest(r, http.MethodPost, "/check-username", []byte(`{"username":"freshuser99"}`), secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		events := test.ReadWriteBehindEvents(t, srv)
		assert.Empty(t, events, "CheckUsername is read-only and must not enqueue Write-Behind events")

		logs := logBuf.String()
		assertUserSettingsNoSecretLeaks(t, logs, w.Body.String(), secrets)
		entries := parseUserSettingsLogEntries(t, logs)
		var sawAccessLog bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawAccessLog = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-us-check-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, http.MethodPost, entry[numan_log.LogKeyMethod])
				assert.Equal(t, "/check-username", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccessLog, "expected http_request_completed INFO log")
	})

	t.Run("PUT /settings/profile/update 200 updates L1 speed cache, swaps avatar, enqueues write-behind, zero secret leaks", func(t *testing.T) {
		logBuf.Reset()
		clearUserSettingsWriteBehindQueue(t, srv)
		_, dbCleanup := test.SetupMockDB(t, mockUserSettingsProfileDB(42, "alice", 7001, false, secrets), nil)
		defer dbCleanup()

		now := domain.NowMillis()
		require.NoError(t, object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{
			ID:     501,
			UserID: 42,
		}))
		require.NoError(t, repoRedis.UsersLite.SetObject(ctx, int64(42), lite_models.UserLiteRequest{
			ID:         42,
			Username:   "alice",
			TrustScore: 0.85,
		}))
		require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
			ID: 7001, OwnerID: 42, StoragePath: "users/42/old.avif", Visibility: variables.MediaVisibilityPublic, CreatedAt: now, UpdatedAt: now,
		}))
		require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
			ID: 7002, OwnerID: 42, StoragePath: "users/42/new.avif", Visibility: variables.MediaVisibilityPending, CreatedAt: now, UpdatedAt: now,
		}))

		r := buildUserSettingsLoggingRouter(int64(42), true, "trace-us-prof-200", "sess-us-42", secrets)
		body := []byte(`{"username":"aliceupdated","email":"alice@example.com","phone":"+33612345678","first_name":"Alice","last_name":"Dupont","bio":"Updated bio","location":"Lyon","profile_picture_id":7002}`)
		w := performUserSettingsLoggingRequest(r, http.MethodPut, "/settings/profile/update", body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out user_settings_models.UpdateProfileOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Greater(t, out.ProfileUpdatedAt, int64(0))

		// L1 Speed Cache updated
		lite, errLite := cache_service.GetUserLite(ctx, 42)
		require.NoError(t, errLite)
		assert.Equal(t, "aliceupdated", lite.Username)

		// Write-Behind events: EntityUser + EntityMedia (old deactivate & new activate) + EntityLCENLog
		events := test.ReadWriteBehindEvents(t, srv)
		var sawUserUpdate, sawMediaDeactivate, sawMediaActivate bool
		for _, evt := range events {
			if evt.Type == repoRedis.EntityUser && evt.Action == repoRedis.ActionUpdate && evt.ID == 42 && evt.Targets == repoRedis.TargetAll {
				sawUserUpdate = true
			}
			if evt.Type == repoRedis.EntityMedia && evt.Action == repoRedis.ActionUpdate && evt.ID == 7001 {
				sawMediaDeactivate = true
			}
			if evt.Type == repoRedis.EntityMedia && evt.Action == repoRedis.ActionUpdate && evt.ID == 7002 {
				sawMediaActivate = true
			}
		}
		assert.True(t, sawUserUpdate, "expected EntityUser ActionUpdate Write-Behind event")
		assert.True(t, sawMediaDeactivate, "expected EntityMedia ActionUpdate Write-Behind event for old avatar 7001")
		assert.True(t, sawMediaActivate, "expected EntityMedia ActionUpdate Write-Behind event for new avatar 7002")

		logs := logBuf.String()
		assertUserSettingsNoSecretLeaks(t, logs, w.Body.String(), secrets)
		entries := parseUserSettingsLogEntries(t, logs)
		var sawAccessLog bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawAccessLog = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-us-prof-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
				assert.Equal(t, "sess-us-42", entry[numan_log.LogKeySessionID])
				assert.Equal(t, http.MethodPut, entry[numan_log.LogKeyMethod])
				assert.Equal(t, "/settings/profile/update", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccessLog, "expected http_request_completed INFO log")
	})

	t.Run("PUT /settings/privacy/update 200 updates L1, enqueues write-behind, logs info", func(t *testing.T) {
		logBuf.Reset()
		clearUserSettingsWriteBehindQueue(t, srv)
		require.NoError(t, object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{
			ID: 501, UserID: 42,
		}))

		r := buildUserSettingsLoggingRouter(int64(42), true, "trace-us-priv-200", "sess-us-42", secrets)
		body := []byte(`{"profile_visibility":2,"post_visibility_default":1,"conversation_permission":2,"add_group_permission":1,"allow_tagging":2,"allow_mentions":1,"show_online_status":true,"send_read_receipts":false,"search_by_email_phone":true,"show_location":false,"hide_connections":2}`)
		w := performUserSettingsLoggingRequest(r, http.MethodPut, "/settings/privacy/update", body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var cached user_settings_models.UserSettingsPayload
		require.NoError(t, repoRedis.UserSettings.GetObject(ctx, int64(42), &cached))
		assert.Equal(t, 2, cached.Privacy.ProfileVisibility)
		assert.Equal(t, 2, cached.Privacy.HideConnections)

		events := test.ReadWriteBehindEvents(t, srv)
		var sawSettingsUpdate bool
		for _, evt := range events {
			if evt.Type == repoRedis.EntityUserSettings && evt.Action == repoRedis.ActionUpdate && evt.ID == 501 && evt.Targets == repoRedis.TargetAll {
				sawSettingsUpdate = true
			}
		}
		assert.True(t, sawSettingsUpdate, "expected EntityUserSettings ActionUpdate Write-Behind event")

		logs := logBuf.String()
		assertUserSettingsNoSecretLeaks(t, logs, w.Body.String(), secrets)
		entries := parseUserSettingsLogEntries(t, logs)
		var sawAccessLog bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawAccessLog = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-us-priv-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
				assert.Equal(t, "/settings/privacy/update", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccessLog)
	})

	t.Run("PUT /settings/notifications/update 200 updates L1, enqueues write-behind, logs info", func(t *testing.T) {
		logBuf.Reset()
		clearUserSettingsWriteBehindQueue(t, srv)
		require.NoError(t, object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{
			ID: 501, UserID: 42,
		}))

		r := buildUserSettingsLoggingRouter(int64(42), true, "trace-us-notif-200", "sess-us-42", secrets)
		body := []byte(`{"master_push_enabled":true,"master_email_enabled":false,"notify_likes":true,"notify_comments":true,"notify_mentions":false,"notify_new_follower":true,"notify_friend_request":true,"notify_messages":true,"notify_group_invites":false}`)
		w := performUserSettingsLoggingRequest(r, http.MethodPut, "/settings/notifications/update", body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var cached user_settings_models.UserSettingsPayload
		require.NoError(t, repoRedis.UserSettings.GetObject(ctx, int64(42), &cached))
		assert.True(t, cached.Notifications.MasterPushEnabled)
		assert.False(t, cached.Notifications.NotifyGroupInvites)

		events := test.ReadWriteBehindEvents(t, srv)
		var sawSettingsUpdate bool
		for _, evt := range events {
			if evt.Type == repoRedis.EntityUserSettings && evt.Action == repoRedis.ActionUpdate && evt.ID == 501 && evt.Targets == repoRedis.TargetAll {
				sawSettingsUpdate = true
			}
		}
		assert.True(t, sawSettingsUpdate, "expected EntityUserSettings ActionUpdate Write-Behind event")

		logs := logBuf.String()
		assertUserSettingsNoSecretLeaks(t, logs, w.Body.String(), secrets)
		entries := parseUserSettingsLogEntries(t, logs)
		var sawAccessLog bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawAccessLog = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-us-notif-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
				assert.Equal(t, "/settings/notifications/update", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccessLog)
	})

	t.Run("PUT /settings/display/update 200 updates L1, enqueues write-behind, logs info", func(t *testing.T) {
		logBuf.Reset()
		clearUserSettingsWriteBehindQueue(t, srv)
		require.NoError(t, object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{
			ID: 501, UserID: 42,
		}))

		r := buildUserSettingsLoggingRouter(int64(42), true, "trace-us-disp-200", "sess-us-42", secrets)
		body := []byte(`{"theme":2,"language":1,"safe_for_commute":true}`)
		w := performUserSettingsLoggingRequest(r, http.MethodPut, "/settings/display/update", body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var cached user_settings_models.UserSettingsPayload
		require.NoError(t, repoRedis.UserSettings.GetObject(ctx, int64(42), &cached))
		assert.Equal(t, 2, cached.DisplayAndContent.Theme)
		assert.Equal(t, 1, cached.DisplayAndContent.Language)
		assert.True(t, cached.DisplayAndContent.SafeForCommute)

		events := test.ReadWriteBehindEvents(t, srv)
		var sawSettingsUpdate bool
		for _, evt := range events {
			if evt.Type == repoRedis.EntityUserSettings && evt.Action == repoRedis.ActionUpdate && evt.ID == 501 && evt.Targets == repoRedis.TargetAll {
				sawSettingsUpdate = true
			}
		}
		assert.True(t, sawSettingsUpdate, "expected EntityUserSettings ActionUpdate Write-Behind event")

		logs := logBuf.String()
		assertUserSettingsNoSecretLeaks(t, logs, w.Body.String(), secrets)
		entries := parseUserSettingsLogEntries(t, logs)
		var sawAccessLog bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawAccessLog = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-us-disp-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
				assert.Equal(t, "/settings/display/update", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccessLog)
	})
}

func TestUserSettingsHandlers_ErrorPathsLoggingAndZeroSecretLeaks(t *testing.T) {
	srv := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	logBuf := captureUserSettingsLogger(t)
	secrets := defaultUserSettingsTestSecrets()
	ctx := context.Background()

	t.Run("400 validation errors across all 5 routes emit debug log with trace_id and zero secret leaks", func(t *testing.T) {
		cases := []struct {
			method string
			path   string
			body   []byte
			auth   bool
		}{
			{method: http.MethodPost, path: "/check-username", body: []byte(`{"username":"ab"}`), auth: false},
			{method: http.MethodPut, path: "/settings/profile/update", body: []byte(`{"username":"alice","email":"not-an-email","first_name":"Alice","last_name":"Dupont"}`), auth: true},
			{method: http.MethodPut, path: "/settings/privacy/update", body: []byte(`{"profile_visibility":99}`), auth: true},
			{method: http.MethodPut, path: "/settings/notifications/update", body: []byte(`{malformed`), auth: true},
			{method: http.MethodPut, path: "/settings/display/update", body: []byte(`{"theme":9,"language":-1}`), auth: true},
		}

		for _, tc := range cases {
			logBuf.Reset()
			clearUserSettingsWriteBehindQueue(t, srv)
			r := buildUserSettingsLoggingRouter(int64(42), tc.auth, "trace-us-400", "sess-us-400", secrets)
			w := performUserSettingsLoggingRequest(r, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "path=%s body=%s", tc.path, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-us-400", resp.TraceID)
			assert.NotEmpty(t, resp.Error)
			assert.Empty(t, test.ReadWriteBehindEvents(t, srv), "400 must not enqueue Write-Behind events")

			logs := logBuf.String()
			assertUserSettingsNoSecretLeaks(t, logs, w.Body.String(), secrets)
			entries := parseUserSettingsLogEntries(t, logs)
			var sawClientErr bool
			for _, entry := range entries {
				if entry["message"] == "http_client_error_response" {
					sawClientErr = true
					assert.Equal(t, "debug", entry["level"])
					assert.Equal(t, "trace-us-400", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, numan_error.CodeInvalidPayload, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusBadRequest), entry[numan_log.LogKeyHTTPStatus])
					if tc.auth {
						assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
					}
				}
			}
			assert.True(t, sawClientErr, "expected http_client_error_response log for %s", tc.path)
		}
	})

	t.Run("401 unauthorized across all 4 secured routes and JWT middleware emits warn log without secret leaks", func(t *testing.T) {
		securedPaths := []string{
			"/settings/profile/update",
			"/settings/privacy/update",
			"/settings/notifications/update",
			"/settings/display/update",
		}
		for _, path := range securedPaths {
			logBuf.Reset()
			r := buildUserSettingsLoggingRouter(nil, false, "trace-us-401", "", secrets)
			w := performUserSettingsLoggingRequest(r, http.MethodPut, path, []byte(`{}`), secrets)
			require.Equal(t, http.StatusUnauthorized, w.Code)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeUserIsNotIdentified, resp.Code)
			assert.Equal(t, "trace-us-401", resp.TraceID)

			logs := logBuf.String()
			assertUserSettingsNoSecretLeaks(t, logs, w.Body.String(), secrets)
			entries := parseUserSettingsLogEntries(t, logs)
			var sawWarnLog bool
			for _, entry := range entries {
				if entry["message"] == "http_security_error_response" {
					sawWarnLog = true
					assert.Equal(t, "warn", entry["level"])
					assert.Equal(t, "trace-us-401", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, numan_error.CodeUserIsNotIdentified, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusUnauthorized), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawWarnLog, "expected http_security_error_response warn log for %s", path)
		}

		// Real JWTMiddleware + HMACMiddleware rejection must also never log Authorization Bearer JWT
		logBuf.Reset()
		t.Setenv("JWT_SECRET", "unit-test-jwt-secret")
		gin.SetMode(gin.TestMode)
		secRouter := gin.New()
		secRouter.Use(middleware.AccessLogMiddleware())
		secRouter.Use(func(c *gin.Context) {
			c.Set(numan_log.LogKeyTraceID, "trace-us-jwt-401")
			c.Request = c.Request.WithContext(numan_log.WithTraceID(c.Request.Context(), "trace-us-jwt-401"))
			c.Next()
		})
		secGroup := secRouter.Group("/")
		secGroup.Use(middleware.JWTMiddleware())
		secGroup.Use(middleware.HMACMiddleware())
		secGroup.PUT("/settings/display/update", user_settings_handlers.UpdateDisplayHandler)

		wJWT := performUserSettingsLoggingRequest(secRouter, http.MethodPut, "/settings/display/update", []byte(`{"theme":1,"language":0}`), secrets)
		require.Equal(t, http.StatusUnauthorized, wJWT.Code)
		assertUserSettingsNoSecretLeaks(t, logBuf.String(), wJWT.Body.String(), secrets)
		assert.Contains(t, logBuf.String(), `"level":"warn"`)
		assert.Contains(t, logBuf.String(), `"trace_id":"trace-us-jwt-401"`)
	})

	t.Run("403 forbidden on UpdateProfile foreign or rejected profile_picture_id emits warn log and zero secret leaks", func(t *testing.T) {
		now := domain.NowMillis()
		_, dbCleanup := test.SetupMockDB(t, mockUserSettingsProfileDB(42, "alice", 0, false, secrets), nil)
		defer dbCleanup()

		// Foreign avatar owned by user 999
		require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
			ID: 7009, OwnerID: 999, StoragePath: "users/999/avatar.avif", Visibility: variables.MediaVisibilityPublic, CreatedAt: now, UpdatedAt: now,
		}))
		// Rejected avatar owned by user 42
		require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
			ID: 7010, OwnerID: 42, StoragePath: "users/42/rejected.avif", Visibility: variables.MediaVisibilityRejected, CreatedAt: now, UpdatedAt: now,
		}))

		r := buildUserSettingsLoggingRouter(int64(42), true, "trace-us-403", "sess-us-403", secrets)

		// 1. Foreign owner -> 403 FORBIDDEN_ACCESS
		logBuf.Reset()
		clearUserSettingsWriteBehindQueue(t, srv)
		bodyForeign := []byte(`{"username":"alice","email":"alice@example.com","phone":"+33612345678","first_name":"Alice","last_name":"Dupont","profile_picture_id":7009}`)
		wForeign := performUserSettingsLoggingRequest(r, http.MethodPut, "/settings/profile/update", bodyForeign, secrets)
		require.Equal(t, http.StatusForbidden, wForeign.Code, "body=%s", wForeign.Body.String())

		var respForeign numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wForeign.Body.Bytes(), &respForeign))
		assert.Equal(t, numan_error.CodeForbidden, respForeign.Code)
		assert.Equal(t, "trace-us-403", respForeign.TraceID)
		for _, evt := range test.ReadWriteBehindEvents(t, srv) {
			assert.False(t, evt.Type == repoRedis.EntityUser && evt.Targets == repoRedis.TargetAll, "403 must not enqueue profile Write-Behind TargetAll mutation")
			assert.NotEqual(t, repoRedis.EntityMedia, evt.Type, "403 must not enqueue EntityMedia Write-Behind mutation")
		}
		assertUserSettingsNoSecretLeaks(t, logBuf.String(), wForeign.Body.String(), secrets)

		entries := parseUserSettingsLogEntries(t, logBuf.String())
		var saw403Warn bool
		for _, entry := range entries {
			if entry["message"] == "http_security_error_response" {
				saw403Warn = true
				assert.Equal(t, "warn", entry["level"])
				assert.Equal(t, "trace-us-403", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeForbidden, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusForbidden), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, saw403Warn, "expected http_security_error_response warn log for 403")

		// 2. Rejected media -> 403 MEDIA_REJECTED
		logBuf.Reset()
		bodyRejected := []byte(`{"username":"alice","email":"alice@example.com","phone":"+33612345678","first_name":"Alice","last_name":"Dupont","profile_picture_id":7010}`)
		wRejected := performUserSettingsLoggingRequest(r, http.MethodPut, "/settings/profile/update", bodyRejected, secrets)
		require.Equal(t, http.StatusForbidden, wRejected.Code)
		var respRejected numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wRejected.Body.Bytes(), &respRejected))
		assert.Equal(t, numan_error.CodeMediaRejected, respRejected.Code)
		assertUserSettingsNoSecretLeaks(t, logBuf.String(), wRejected.Body.String(), secrets)
	})

	t.Run("404 not found across all 4 update routes emits debug log with trace_id and user_id", func(t *testing.T) {
		// Fresh Redis without UserSettings + MockDB returning empty rows
		srvEmpty := test.SetupTestRedis(t)
		_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)
		defer dbCleanup()

		cases := []struct {
			path string
			body []byte
		}{
			{
				path: "/settings/profile/update",
				body: []byte(`{"username":"alice","email":"alice@example.com","first_name":"Alice","last_name":"Dupont"}`),
			},
			{
				path: "/settings/privacy/update",
				body: []byte(`{"profile_visibility":1,"post_visibility_default":1}`),
			},
			{
				path: "/settings/notifications/update",
				body: []byte(`{"master_push_enabled":true}`),
			},
			{
				path: "/settings/display/update",
				body: []byte(`{"theme":1,"language":0}`),
			},
		}

		for _, tc := range cases {
			logBuf.Reset()
			clearUserSettingsWriteBehindQueue(t, srvEmpty)
			r := buildUserSettingsLoggingRouter(int64(42), true, "trace-us-404", "sess-us-404", secrets)
			w := performUserSettingsLoggingRequest(r, http.MethodPut, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusNotFound, w.Code, "path=%s body=%s", tc.path, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeNotFound, resp.Code)
			assert.Equal(t, "trace-us-404", resp.TraceID)
			assert.Empty(t, test.ReadWriteBehindEvents(t, srvEmpty), "404 must not enqueue Write-Behind events")

			logs := logBuf.String()
			assertUserSettingsNoSecretLeaks(t, logs, w.Body.String(), secrets)
			entries := parseUserSettingsLogEntries(t, logs)
			var saw404Log bool
			for _, entry := range entries {
				if entry["message"] == "http_client_error_response" {
					saw404Log = true
					assert.Equal(t, "trace-us-404", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeNotFound, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusNotFound), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, saw404Log, "expected http_client_error_response log for %s", tc.path)
		}
	})

	t.Run("409 conflict on CheckUsername and UpdateProfile emits clean logs and zero secret leaks", func(t *testing.T) {
		srvConflict := test.SetupTestRedis(t)
		_, dbCleanup := test.SetupMockDB(t, mockUserSettingsProfileDB(42, "alice", 0, true, secrets), nil)
		defer dbCleanup()

		// 1. CheckUsername 409
		logBuf.Reset()
		rPub := buildUserSettingsLoggingRouter(nil, false, "trace-us-check-409", "", secrets)
		wCheck := performUserSettingsLoggingRequest(rPub, http.MethodPost, "/check-username", []byte(`{"username":"takenuser1"}`), secrets)
		require.Equal(t, http.StatusConflict, wCheck.Code)
		assert.Empty(t, test.ReadWriteBehindEvents(t, srvConflict))
		assertUserSettingsNoSecretLeaks(t, logBuf.String(), wCheck.Body.String(), secrets)

		// 2. UpdateProfile 409 (username changed to taken username)
		logBuf.Reset()
		rAuth := buildUserSettingsLoggingRouter(int64(42), true, "trace-us-prof-409", "sess-us-409", secrets)
		wProf := performUserSettingsLoggingRequest(rAuth, http.MethodPut, "/settings/profile/update", []byte(`{"username":"takenuser1","email":"alice@example.com","first_name":"Alice","last_name":"Dupont"}`), secrets)
		require.Equal(t, http.StatusConflict, wProf.Code)

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wProf.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeConflict, resp.Code)
		assert.Equal(t, "trace-us-prof-409", resp.TraceID)
		for _, evt := range test.ReadWriteBehindEvents(t, srvConflict) {
			// GetUserAuthCascade may enqueue an L2 Mongo self-heal event (TargetMongo) on L1/L2 miss.
			assert.False(t, evt.Type == repoRedis.EntityUser && evt.Targets == repoRedis.TargetAll, "409 must not enqueue profile Write-Behind TargetAll mutation")
			assert.NotEqual(t, repoRedis.EntityLCENLog, evt.Type, "409 must not enqueue LCEN Write-Behind event")
		}

		logs := logBuf.String()
		assertUserSettingsNoSecretLeaks(t, logs, wProf.Body.String(), secrets)
		entries := parseUserSettingsLogEntries(t, logs)
		var saw409Log bool
		for _, entry := range entries {
			if entry["message"] == "http_client_error_response" {
				saw409Log = true
				assert.Equal(t, "trace-us-prof-409", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeConflict, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusConflict), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, saw409Log)
	})

	t.Run("500 internal error on Postgres failure and Redis EnqueueDB failure emits error log with trace_id and user_id and zero secret leaks", func(t *testing.T) {
		// 1. UpdateProfile Postgres failure -> 500 CodeDatabaseError
		srv500 := test.SetupTestRedis(t)
		_, dbErrCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, errors.New(secrets.DBInternal)
		}, nil)

		logBuf.Reset()
		r500 := buildUserSettingsLoggingRouter(int64(42), true, "trace-us-500-pg", "sess-us-500", secrets)
		wPg := performUserSettingsLoggingRequest(r500, http.MethodPut, "/settings/profile/update", []byte(`{"username":"alice","email":"alice@example.com","first_name":"Alice","last_name":"Dupont"}`), secrets)
		dbErrCleanup()
		require.Equal(t, http.StatusInternalServerError, wPg.Code)

		var respPg numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wPg.Body.Bytes(), &respPg))
		assert.Equal(t, numan_error.CodeDatabaseError, respPg.Code)
		assert.Equal(t, "trace-us-500-pg", respPg.TraceID)
		assertUserSettingsNoSecretLeaks(t, logBuf.String(), wPg.Body.String(), secrets)

		entriesPg := parseUserSettingsLogEntries(t, logBuf.String())
		var sawPgErrLog bool
		for _, entry := range entriesPg {
			if entry["message"] == "http_error_response" {
				sawPgErrLog = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-us-500-pg", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeDatabaseError, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawPgErrLog, "expected http_error_response error log on Postgres 500")

		// 2. Write-Behind RPUSH failure on Privacy, Notifications, Display -> 500 CodeInternalError
		for _, tc := range []struct {
			path string
			body []byte
		}{
			{path: "/settings/privacy/update", body: []byte(`{"profile_visibility":1,"post_visibility_default":1}`)},
			{path: "/settings/notifications/update", body: []byte(`{"master_push_enabled":true}`)},
			{path: "/settings/display/update", body: []byte(`{"theme":1,"language":0}`)},
		} {
			srv500.SetFailCmd("RPUSH", nil)
			require.NoError(t, object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{
				ID: 501, UserID: 42,
			}))
			srv500.SetFailCmd("RPUSH", errors.New("redis queue write failed"))

			logBuf.Reset()
			rFail := buildUserSettingsLoggingRouter(int64(42), true, "trace-us-500-wb", "sess-us-500", secrets)
			wWB := performUserSettingsLoggingRequest(rFail, http.MethodPut, tc.path, tc.body, secrets)
			srv500.SetFailCmd("RPUSH", nil)

			require.Equal(t, http.StatusInternalServerError, wWB.Code, "path=%s body=%s", tc.path, wWB.Body.String())
			var respWB numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wWB.Body.Bytes(), &respWB))
			assert.Equal(t, numan_error.CodeInternalError, respWB.Code)
			assert.Equal(t, "trace-us-500-wb", respWB.TraceID)
			assertUserSettingsNoSecretLeaks(t, logBuf.String(), wWB.Body.String(), secrets)

			entriesWB := parseUserSettingsLogEntries(t, logBuf.String())
			var sawWBErrLog bool
			for _, entry := range entriesWB {
				if entry["message"] == "http_error_response" {
					sawWBErrLog = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, "trace-us-500-wb", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeInternalError, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawWBErrLog, "expected http_error_response error log on Write-Behind 500 for %s", tc.path)
		}

		// 3. UpdateProfile Write-Behind RPUSH failure logs profile_update_enqueue_failed at error level without leaking secrets
		_, dbOKCleanup := test.SetupMockDB(t, mockUserSettingsProfileDB(42, "alice", 0, false, secrets), nil)
		defer dbOKCleanup()
		require.NoError(t, object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{
			ID: 501, UserID: 42,
		}))
		srv500.SetFailCmd("RPUSH", errors.New("redis queue write failed"))
		defer srv500.SetFailCmd("RPUSH", nil)

		logBuf.Reset()
		rProfQ := buildUserSettingsLoggingRouter(int64(42), true, "trace-us-prof-qerr", "sess-us-500", secrets)
		wProfQ := performUserSettingsLoggingRequest(rProfQ, http.MethodPut, "/settings/profile/update", []byte(`{"username":"alice","email":"alice@example.com","phone":"+33612345678","first_name":"Alice","last_name":"Dupont"}`), secrets)
		require.Equal(t, http.StatusOK, wProfQ.Code)
		assertUserSettingsNoSecretLeaks(t, logBuf.String(), wProfQ.Body.String(), secrets)

		entriesProfQ := parseUserSettingsLogEntries(t, logBuf.String())
		var sawEnqueueErr bool
		for _, entry := range entriesProfQ {
			if entry["message"] == "profile_update_enqueue_failed" {
				sawEnqueueErr = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-us-prof-qerr", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_log.DepRedis, entry[numan_log.LogKeyDependency])
				assert.Equal(t, numan_log.ActionUpdate, entry[numan_log.LogKeyAction])
			}
		}
		assert.True(t, sawEnqueueErr, "expected profile_update_enqueue_failed error log")
	})
}
