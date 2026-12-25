package notification_handlers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/notification_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/notification_models"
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
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

type notificationTestSecrets struct {
	JWT        string
	HMACSig    string
	HMACSecret string
	Password   string
	TOTPSecret string
	DeviceID   string
	DBInternal string
}

func defaultNotificationTestSecrets() notificationTestSecrets {
	return notificationTestSecrets{
		JWT:        "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.SENTINEL_NOTIF_JWT_PAYLOAD.sentinel_sig",
		HMACSig:    "deadbeefcafebabe_SENTINEL_NOTIF_HMAC_SIG_998877",
		HMACSecret: "SENTINEL_NOTIF_HMAC_SECRET_DO_NOT_LOG_123456",
		Password:   "SENTINEL_NOTIF_PASSWORD_HASH_BCRYPT",
		TOTPSecret: "SENTINEL_NOTIF_TOTP_BASE32_SECRET",
		DeviceID:   "SENTINEL_NOTIF_FIREBASE_DEVICE_ID_987654",
		DBInternal: "mongodb://numan_svc:SENTINEL_MONGO_PASS@10.0.0.99:27017/numan",
	}
}

type safeNotificationLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *safeNotificationLogBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *safeNotificationLogBuffer) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf.Reset()
}

func (s *safeNotificationLogBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func captureNotificationTestLogger(t *testing.T) *safeNotificationLogBuffer {
	t.Helper()
	buf := &safeNotificationLogBuffer{}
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

func buildNotificationLoggingRouter(userIDVal any, hasUser bool, traceID, sessionID string, secrets notificationTestSecrets) *gin.Engine {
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
		c.Set("password_hash", secrets.Password)
		c.Set("totp_secret", secrets.TOTPSecret)
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	})
	r.POST("/notifications/get", notification_handlers.GetNotificationsHandler)
	r.POST("/notifications/read", notification_handlers.ReadNotificationsHandler)
	return r
}

func performNotificationRequest(r *gin.Engine, method, path string, body []byte, secrets notificationTestSecrets) *httptest.ResponseRecorder {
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
	req.Header.Set("X-TOTP-Secret", secrets.TOTPSecret)
	req.RemoteAddr = "198.51.100.42:54321"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func assertNoNotificationSecretLeaks(t *testing.T, logs, respBody string, secrets notificationTestSecrets) {
	t.Helper()
	for _, secret := range []string{
		secrets.JWT,
		secrets.HMACSig,
		secrets.HMACSecret,
		secrets.Password,
		secrets.TOTPSecret,
		secrets.DeviceID,
	} {
		assert.NotContains(t, logs, secret, "structured logs must never leak secret %q", secret)
		assert.NotContains(t, respBody, secret, "HTTP response must never leak secret %q", secret)
	}
	assert.NotContains(t, respBody, secrets.DBInternal, "HTTP response must never leak internal DB DSN")
	for _, internalLeak := range []string{
		"strconv.ParseInt",
		"clé 'userID' introuvable",
		"struct {}",
		"invalid character",
		"redis client is nil",
		"MongoDB collection",
		"mongodb://",
		"10.0.0.99",
	} {
		assert.NotContains(t, respBody, internalLeak, "HTTP response must never leak internal detail %q", internalLeak)
	}
}

func parseNotificationLogEntries(t *testing.T, raw string) []map[string]any {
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

func TestNotificationHandlers_NominalStructuredLoggingAndZeroSecretLeaks(t *testing.T) {
	_ = test.SetupTestRedis(t)
	logBuf := captureNotificationTestLogger(t)
	secrets := defaultNotificationTestSecrets()

	ctx := context.Background()
	now := domain.NowMillis()
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(2002), lite_models.UserLiteRequest{
		ID:       2002,
		Username: "bob_notif",
	}))
	require.NoError(t, object_cache_service.SetNotificationInObjectCache(ctx, notification_models.NotificationPayload{
		ID:        9001,
		UserID:    1001,
		ActorID:   2002,
		Type:      "like",
		TargetID:  555,
		CreatedAt: now,
	}))
	require.NoError(t, redis.NotificationsZSet.ZAdd(ctx, int64(1001), float64(now), strconv.FormatInt(9001, 10)))

	// Notification whose actor is missing from UsersLite to verify warn log hydration path.
	require.NoError(t, object_cache_service.SetNotificationInObjectCache(ctx, notification_models.NotificationPayload{
		ID:        9002,
		UserID:    1002,
		ActorID:   2999,
		Type:      "follow",
		CreatedAt: now,
	}))
	require.NoError(t, redis.NotificationsZSet.ZAdd(ctx, int64(1002), float64(now), strconv.FormatInt(9002, 10)))

	t.Run("POST /notifications/get nominal 200 emits info access log with trace_id, user_id, session_id and zero secrets", func(t *testing.T) {
		logBuf.Reset()
		r := buildNotificationLoggingRouter(int64(1001), true, "trace-notif-get-200", "sess-notif-get-200", secrets)
		w := performNotificationRequest(r, http.MethodPost, "/notifications/get", []byte(`{"limit":10,"offset":0}`), secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out notification_models.GetNotificationsOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		require.Len(t, out.Notifications, 1)
		assert.Equal(t, int64(9001), out.Notifications[0].ID)
		assert.Equal(t, "bob_notif", out.Notifications[0].ActorUsername)

		logs := logBuf.String()
		assertNoNotificationSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseNotificationLogEntries(t, logs)
		var sawAccess bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawAccess = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-notif-get-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(1001), entry[numan_log.LogKeyUserID])
				assert.Equal(t, "sess-notif-get-200", entry[numan_log.LogKeySessionID])
				assert.Equal(t, http.MethodPost, entry[numan_log.LogKeyMethod])
				assert.Equal(t, "/notifications/get", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccess, "expected http_request_completed structured log")
	})

	t.Run("POST /notifications/get missing actor emits warn hydration log with trace_id and user_id", func(t *testing.T) {
		logBuf.Reset()
		r := buildNotificationLoggingRouter(int64(1002), true, "trace-notif-actor-warn", "sess-notif-actor-warn", secrets)
		w := performNotificationRequest(r, http.MethodPost, "/notifications/get", []byte(`{"limit":10,"offset":0}`), secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out notification_models.GetNotificationsOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		require.Len(t, out.Notifications, 1)
		assert.Equal(t, int64(9002), out.Notifications[0].ID)

		logs := logBuf.String()
		assertNoNotificationSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseNotificationLogEntries(t, logs)
		var sawActorWarn, sawAccess bool
		for _, entry := range entries {
			switch entry["message"] {
			case "notification_actor_profile_load_failed":
				sawActorWarn = true
				assert.Equal(t, "warn", entry["level"])
				assert.Equal(t, "trace-notif-actor-warn", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(1002), entry[numan_log.LogKeyUserID])
				assert.Equal(t, float64(2999), entry[numan_log.LogKeyTargetUserID])
				assert.Equal(t, "notification", entry[numan_log.LogKeyEntityType])
				assert.Equal(t, float64(9002), entry[numan_log.LogKeyEntityID])
			case "http_request_completed":
				sawAccess = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawActorWarn, "expected notification_actor_profile_load_failed warn log")
		assert.True(t, sawAccess, "expected http_request_completed info log")
	})

	t.Run("POST /notifications/get L2 Mongo fallback empty mailbox returns 200 empty slice without secret leaks", func(t *testing.T) {
		t.Cleanup(test.ResetCollections())
		mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
		mt.Run("empty_mailbox", func(mt *mtest.T) {
			mongo.Notifications = test.NewMockCollection(mt, "notifications", nil)
			mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.notifications", mtest.FirstBatch))

			logBuf.Reset()
			r := buildNotificationLoggingRouter(int64(1003), true, "trace-notif-l2-empty", "sess-notif-l2-empty", secrets)
			w := performNotificationRequest(r, http.MethodPost, "/notifications/get", []byte(`{"limit":10,"offset":0,"force":true}`), secrets)
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

			var out notification_models.GetNotificationsOutput
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
			assert.NotNil(t, out.Notifications)
			assert.Empty(t, out.Notifications)

			logs := logBuf.String()
			assertNoNotificationSecretLeaks(t, logs, w.Body.String(), secrets)
			assert.Contains(t, logs, `"trace_id":"trace-notif-l2-empty"`)
			assert.Contains(t, logs, `"http_request_completed"`)
		})
	})

	t.Run("POST /notifications/get L2 Mongo fallback with hit promotes L1 and logs cleanly", func(t *testing.T) {
		t.Cleanup(test.ResetCollections())
		mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
		mt.Run("l2_hit", func(mt *mtest.T) {
			mongo.Notifications = test.NewMockCollection(mt, "notifications", nil)
			mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.notifications", mtest.FirstBatch, bson.D{
				{Key: "id", Value: int64(9003)},
				{Key: "user_id", Value: int64(1004)},
				{Key: "actor_id", Value: int64(2002)},
				{Key: "type", Value: "comment"},
				{Key: "target_id", Value: int64(777)},
				{Key: "is_read", Value: false},
				{Key: "created_at", Value: now},
			}))

			logBuf.Reset()
			r := buildNotificationLoggingRouter(int64(1004), true, "trace-notif-l2-hit", "sess-notif-l2-hit", secrets)
			w := performNotificationRequest(r, http.MethodPost, "/notifications/get", []byte(`{"limit":10,"offset":0,"force":true}`), secrets)
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

			// Allow async L2->L1 rehydration goroutine to finish before test cleanup tears down miniredis.
			time.Sleep(25 * time.Millisecond)

			var out notification_models.GetNotificationsOutput
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
			require.Len(t, out.Notifications, 1)
			assert.Equal(t, int64(9003), out.Notifications[0].ID)
			assert.Equal(t, "bob_notif", out.Notifications[0].ActorUsername)

			logs := logBuf.String()
			assertNoNotificationSecretLeaks(t, logs, w.Body.String(), secrets)
			assert.Contains(t, logs, `"trace_id":"trace-notif-l2-hit"`)
			assert.Contains(t, logs, `"http_request_completed"`)
		})
	})

	t.Run("POST /notifications/read nominal 200 updates L1 cursor and emits info access log without secret leaks", func(t *testing.T) {
		logBuf.Reset()
		r := buildNotificationLoggingRouter(int64(1001), true, "trace-notif-read-200", "sess-notif-read-200", secrets)
		w := performNotificationRequest(r, http.MethodPost, "/notifications/read", []byte(`{"read_up_to_id":9001}`), secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out notification_models.ReadNotificationsOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Greater(t, out.ActivityUpdateAt, int64(0))

		cursorVal, errCursor := redis.NotificationCursors.GetInt64(ctx, int64(1001))
		require.NoError(t, errCursor)
		assert.Equal(t, int64(9001), cursorVal)

		logs := logBuf.String()
		assertNoNotificationSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseNotificationLogEntries(t, logs)
		var sawAccess bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawAccess = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-notif-read-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(1001), entry[numan_log.LogKeyUserID])
				assert.Equal(t, "sess-notif-read-200", entry[numan_log.LogKeySessionID])
				assert.Equal(t, http.MethodPost, entry[numan_log.LogKeyMethod])
				assert.Equal(t, "/notifications/read", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccess, "expected http_request_completed structured log")
	})
}

func TestNotificationHandlers_ErrorPathsAndStructuredLogging_ZeroSecretLeaks(t *testing.T) {
	_ = test.SetupTestRedis(t)
	logBuf := captureNotificationTestLogger(t)
	secrets := defaultNotificationTestSecrets()

	t.Run("400 validation and userID format errors emit debug logs with trace_id and zero leaks", func(t *testing.T) {
		router := buildNotificationLoggingRouter(int64(1001), true, "trace-notif-400", "sess-notif-400", secrets)
		cases := []struct {
			path string
			body []byte
		}{
			{path: "/notifications/get", body: []byte(`{malformed-json`)},
			{path: "/notifications/get", body: []byte(`{"limit":101,"offset":0}`)},
			{path: "/notifications/get", body: []byte(`{"limit":-1,"offset":0}`)},
			{path: "/notifications/get", body: []byte(`{"limit":10,"offset":-1}`)},
			{path: "/notifications/read", body: []byte(`{malformed-json`)},
			{path: "/notifications/read", body: []byte(`{}`)},
			{path: "/notifications/read", body: []byte(`{"read_up_to_id":0}`)},
			{path: "/notifications/read", body: []byte(`{"read_up_to_id":-5}`)},
		}

		for _, tc := range cases {
			logBuf.Reset()
			w := performNotificationRequest(router, http.MethodPost, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "path=%s body=%s", tc.path, string(tc.body))

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-notif-400", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertNoNotificationSecretLeaks(t, logs, w.Body.String(), secrets)

			entries := parseNotificationLogEntries(t, logs)
			var sawClientErr bool
			for _, entry := range entries {
				if entry["message"] == "http_client_error_response" {
					sawClientErr = true
					assert.Equal(t, "debug", entry["level"])
					assert.Equal(t, "trace-notif-400", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(1001), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeInvalidPayload, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusBadRequest), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawClientErr, "expected http_client_error_response log for %s", tc.path)
		}

		// Invalid string userID and non-positive userID(0) -> 400 INVALID_PAYLOAD without leaks
		for _, tc := range []struct {
			name      string
			userIDVal any
		}{
			{name: "string_uid", userIDVal: "not-a-number"},
			{name: "zero_uid", userIDVal: int64(0)},
		} {
			for _, path := range []string{"/notifications/get", "/notifications/read"} {
				logBuf.Reset()
				rBadUID := buildNotificationLoggingRouter(tc.userIDVal, true, "trace-notif-400-"+tc.name, "", secrets)
				body := []byte(`{"read_up_to_id":10}`)
				if path == "/notifications/get" {
					body = []byte(`{"limit":10,"offset":0}`)
				}
				w := performNotificationRequest(rBadUID, http.MethodPost, path, body, secrets)
				require.Equal(t, http.StatusBadRequest, w.Code, "case=%s path=%s", tc.name, path)

				var resp numan_error.PublicErrorResponse
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
				assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
				assert.Equal(t, "trace-notif-400-"+tc.name, resp.TraceID)
				assertNoNotificationSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
			}
		}
	})

	t.Run("401 missing or corrupt userID and JWT+HMAC middleware rejections emit warn logs without leaking secrets", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			userIDVal any
			hasUser   bool
			wantCode  string
		}{
			{name: "missing_uid", userIDVal: nil, hasUser: false, wantCode: numan_error.CodeUserIsNotIdentified},
			{name: "corrupt_uid", userIDVal: struct{}{}, hasUser: true, wantCode: numan_error.CodeUnauthorized},
		} {
			for _, path := range []string{"/notifications/get", "/notifications/read"} {
				logBuf.Reset()
				r := buildNotificationLoggingRouter(tc.userIDVal, tc.hasUser, "trace-notif-401-"+tc.name, "", secrets)
				w := performNotificationRequest(r, http.MethodPost, path, []byte(`{"read_up_to_id":10}`), secrets)
				require.Equal(t, http.StatusUnauthorized, w.Code, "case=%s path=%s", tc.name, path)

				var resp numan_error.PublicErrorResponse
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
				assert.Equal(t, tc.wantCode, resp.Code)
				assert.Equal(t, "trace-notif-401-"+tc.name, resp.TraceID)

				logs := logBuf.String()
				assertNoNotificationSecretLeaks(t, logs, w.Body.String(), secrets)

				entries := parseNotificationLogEntries(t, logs)
				var sawSecWarn bool
				for _, entry := range entries {
					if entry["message"] == "http_security_error_response" {
						sawSecWarn = true
						assert.Equal(t, "warn", entry["level"])
						assert.Equal(t, "trace-notif-401-"+tc.name, entry[numan_log.LogKeyTraceID])
						assert.Equal(t, tc.wantCode, entry[numan_log.LogKeyErrorCode])
						assert.Equal(t, float64(http.StatusUnauthorized), entry[numan_log.LogKeyHTTPStatus])
					}
				}
				assert.True(t, sawSecWarn, "expected http_security_error_response warn log for %s", path)
			}
		}

		// Real JWT + HMAC middleware pipeline mounted on /notifications/get and /notifications/read
		t.Setenv("JWT_SECRET", "unit_test_jwt_signing_key_notif")
		validTokenObj := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"sub": int64(1001),
			"dev": secrets.DeviceID,
			"exp": time.Now().Add(time.Hour).Unix(),
		})
		signedValidJWT, errSign := validTokenObj.SignedString([]byte("unit_test_jwt_signing_key_notif"))
		require.NoError(t, errSign)

		require.NoError(t, cache_service.SetSessionInCache(context.Background(), auth_models.SessionsPayload{
			ID:                     7777,
			UserID:                 1001,
			FirebaseInstallationID: secrets.DeviceID,
			CurrentSecret:          secrets.HMACSecret,
			ExpiresAt:              domain.NowMillis() + 3600000,
		}))

		secRouter := gin.New()
		secRouter.Use(middleware.AccessLogMiddleware())
		secRouter.Use(func(c *gin.Context) {
			c.Set(numan_log.LogKeyTraceID, "trace-notif-mw-401")
			c.Request = c.Request.WithContext(numan_log.WithTraceID(c.Request.Context(), "trace-notif-mw-401"))
			c.Next()
		})
		secGroup := secRouter.Group("/")
		secGroup.Use(middleware.JWTMiddleware())
		secGroup.Use(middleware.HMACMiddleware())
		secGroup.POST("/notifications/get", notification_handlers.GetNotificationsHandler)
		secGroup.POST("/notifications/read", notification_handlers.ReadNotificationsHandler)

		for _, path := range []string{"/notifications/get", "/notifications/read"} {
			// 1. Invalid sentinel JWT -> 401 INVALID_TOKEN, sentinel JWT must not leak
			logBuf.Reset()
			wInvalidJWT := performNotificationRequest(secRouter, http.MethodPost, path, []byte(`{"read_up_to_id":10}`), secrets)
			require.Equal(t, http.StatusUnauthorized, wInvalidJWT.Code)
			var respJWT numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wInvalidJWT.Body.Bytes(), &respJWT))
			assert.Equal(t, numan_error.CodeInvalidToken, respJWT.Code)
			assert.Equal(t, "trace-notif-mw-401", respJWT.TraceID)
			assertNoNotificationSecretLeaks(t, logBuf.String(), wInvalidJWT.Body.String(), secrets)
			assert.NotContains(t, logBuf.String(), signedValidJWT)

			// 2. Valid JWT + invalid sentinel HMAC signature -> 401 INVALID_HMAC, secrets must not leak
			logBuf.Reset()
			reqBadHMAC := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(`{"read_up_to_id":10}`))
			reqBadHMAC.Header.Set("Content-Type", "application/json")
			reqBadHMAC.Header.Set("Authorization", "Bearer "+signedValidJWT)
			reqBadHMAC.Header.Set("X-Timestamp", strconv.FormatInt(domain.TimeToSeconds(domain.NowTime()), 10))
			reqBadHMAC.Header.Set("X-Signature", secrets.HMACSig)
			wBadHMAC := httptest.NewRecorder()
			secRouter.ServeHTTP(wBadHMAC, reqBadHMAC)
			require.Equal(t, http.StatusUnauthorized, wBadHMAC.Code, "body=%s", wBadHMAC.Body.String())

			var respHMAC numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wBadHMAC.Body.Bytes(), &respHMAC))
			assert.Equal(t, numan_error.CodeInvalidHMAC, respHMAC.Code)
			assert.Equal(t, "trace-notif-mw-401", respHMAC.TraceID)
			assertNoNotificationSecretLeaks(t, logBuf.String(), wBadHMAC.Body.String(), secrets)
			assert.NotContains(t, logBuf.String(), signedValidJWT)
			assert.Contains(t, logBuf.String(), `"http_security_error_response"`)
		}
	})

	t.Run("403 and 404 security/route error logging emits structured logs without secret leaks", func(t *testing.T) {
		t.Setenv("WIREGUARD_SUBNET", "10.8.0.0/24")
		require.NoError(t, redis.UsersLite.SetObject(context.Background(), int64(3001), lite_models.UserLiteRequest{
			ID:       3001,
			Username: "non_admin_notif",
			Grade:    variables.UserGradeUser,
		}))

		// Note: POST /notifications/get and POST /notifications/read are user-scoped secured routes
		// that do not return 403/404 in production. We verify 404 unmatched route access logging
		// plus AdminGuard 403/404 structured security logging with the same logger/context contract.
		router := buildNotificationLoggingRouter(int64(3001), true, "trace-notif-403-404", "sess-notif-403-404", secrets)
		adminProbe := router.Group("/admin")
		adminProbe.Use(middleware.AdminGuard())
		adminProbe.POST("/notifications/get", notification_handlers.GetNotificationsHandler)

		// Unmatched route -> 404 logged by AccessLogMiddleware
		logBuf.Reset()
		wUnmatched := performNotificationRequest(router, http.MethodPost, "/notifications/unknown", []byte(`{}`), secrets)
		require.Equal(t, http.StatusNotFound, wUnmatched.Code)
		logs404 := logBuf.String()
		assertNoNotificationSecretLeaks(t, logs404, wUnmatched.Body.String(), secrets)
		assert.Contains(t, logs404, `"http_request_completed"`)
		assert.Contains(t, logs404, `"route":"unmatched"`)
		assert.Contains(t, logs404, `"http_status":404`)

		// Non-WireGuard IP on guarded route -> 404 stealth
		logBuf.Reset()
		reqNonWG := httptest.NewRequest(http.MethodPost, "/admin/notifications/get", bytes.NewBufferString(`{}`))
		reqNonWG.Header.Set("Content-Type", "application/json")
		reqNonWG.Header.Set("Authorization", "Bearer "+secrets.JWT)
		reqNonWG.Header.Set("X-Signature", secrets.HMACSig)
		reqNonWG.RemoteAddr = "203.0.113.55:44321"
		wStealth := httptest.NewRecorder()
		router.ServeHTTP(wStealth, reqNonWG)
		require.Equal(t, http.StatusNotFound, wStealth.Code)
		var respStealth numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wStealth.Body.Bytes(), &respStealth))
		assert.Equal(t, numan_error.CodeNotFound, respStealth.Code)
		assert.Equal(t, "trace-notif-403-404", respStealth.TraceID)
		assertNoNotificationSecretLeaks(t, logBuf.String(), wStealth.Body.String(), secrets)
		assert.Contains(t, logBuf.String(), `"http_client_error_response"`)

		// WireGuard IP + non-admin caller -> 403 FORBIDDEN_ACCESS warn log
		logBuf.Reset()
		reqWG := httptest.NewRequest(http.MethodPost, "/admin/notifications/get", bytes.NewBufferString(`{}`))
		reqWG.Header.Set("Content-Type", "application/json")
		reqWG.Header.Set("Authorization", "Bearer "+secrets.JWT)
		reqWG.Header.Set("X-Signature", secrets.HMACSig)
		reqWG.RemoteAddr = "10.8.0.5:44321"
		wForbidden := httptest.NewRecorder()
		router.ServeHTTP(wForbidden, reqWG)
		require.Equal(t, http.StatusForbidden, wForbidden.Code)
		var respForbidden numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wForbidden.Body.Bytes(), &respForbidden))
		assert.Equal(t, numan_error.CodeForbidden, respForbidden.Code)
		assert.Equal(t, "trace-notif-403-404", respForbidden.TraceID)
		assertNoNotificationSecretLeaks(t, logBuf.String(), wForbidden.Body.String(), secrets)
		assert.Contains(t, logBuf.String(), `"level":"warn"`)
		assert.Contains(t, logBuf.String(), `"http_security_error_response"`)
		assert.Contains(t, logBuf.String(), `"error_code":"FORBIDDEN_ACCESS"`)
	})

	t.Run("500 MongoDB and Redis failures emit error logs with trace_id and user_id without leaking secrets or DSN", func(t *testing.T) {
		// 1. POST /notifications/get with mongo.Notifications == nil (force=true -> L2 fallback) -> 500 DATABASE_ERROR
		t.Cleanup(test.ResetCollections())
		mongo.Notifications = nil

		logBuf.Reset()
		r := buildNotificationLoggingRouter(int64(1001), true, "trace-notif-500-nil-mongo", "sess-notif-500", secrets)
		wNilMongo := performNotificationRequest(r, http.MethodPost, "/notifications/get", []byte(`{"limit":10,"offset":0,"force":true}`), secrets)
		require.Equal(t, http.StatusInternalServerError, wNilMongo.Code)

		var respNilMongo numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wNilMongo.Body.Bytes(), &respNilMongo))
		assert.Equal(t, numan_error.CodeDatabaseError, respNilMongo.Code)
		assert.Equal(t, "trace-notif-500-nil-mongo", respNilMongo.TraceID)
		assert.NotEmpty(t, respNilMongo.Error)

		logsNilMongo := logBuf.String()
		assertNoNotificationSecretLeaks(t, logsNilMongo, wNilMongo.Body.String(), secrets)
		entriesNilMongo := parseNotificationLogEntries(t, logsNilMongo)
		var sawHTTPErrNilMongo, sawAccessErrNilMongo bool
		for _, entry := range entriesNilMongo {
			switch entry["message"] {
			case "http_error_response":
				sawHTTPErrNilMongo = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-notif-500-nil-mongo", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(1001), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeDatabaseError, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			case "http_request_completed":
				sawAccessErrNilMongo = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawHTTPErrNilMongo, "expected http_error_response error log")
		assert.True(t, sawAccessErrNilMongo, "expected http_request_completed error log")

		// 2. POST /notifications/get with Mongo command error containing internal DSN -> HTTP body sanitized
		mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
		mt.Run("mongo_cmd_error", func(mt *mtest.T) {
			mongo.Notifications = test.NewMockCollection(mt, "notifications", nil)
			mt.AddMockResponses(mtest.CreateCommandErrorResponse(mtest.CommandError{
				Code:    96,
				Message: secrets.DBInternal,
			}))

			logBuf.Reset()
			rErrMongo := buildNotificationLoggingRouter(int64(1001), true, "trace-notif-500-mongo-err", "sess-notif-500", secrets)
			wErrMongo := performNotificationRequest(rErrMongo, http.MethodPost, "/notifications/get", []byte(`{"limit":10,"offset":0,"force":true}`), secrets)
			require.Equal(t, http.StatusInternalServerError, wErrMongo.Code)

			var respErrMongo numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wErrMongo.Body.Bytes(), &respErrMongo))
			assert.Equal(t, numan_error.CodeDatabaseError, respErrMongo.Code)
			assert.Equal(t, "trace-notif-500-mongo-err", respErrMongo.TraceID)
			assertNoNotificationSecretLeaks(t, logBuf.String(), wErrMongo.Body.String(), secrets)
		})

		// 3. Redis unavailable on POST /notifications/get (force=true) and POST /notifications/read -> 500
		mongo.Notifications = nil
		restoreRedis := test.DisableTestRedis(t)
		defer restoreRedis()

		logBuf.Reset()
		rRedisDown := buildNotificationLoggingRouter(int64(1001), true, "trace-notif-500-redis", "sess-notif-500-redis", secrets)
		wGetDown := performNotificationRequest(rRedisDown, http.MethodPost, "/notifications/get", []byte(`{"limit":10,"offset":0,"force":true}`), secrets)
		require.Equal(t, http.StatusInternalServerError, wGetDown.Code)
		var respGetDown numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wGetDown.Body.Bytes(), &respGetDown))
		assert.Equal(t, numan_error.CodeDatabaseError, respGetDown.Code)
		assert.Equal(t, "trace-notif-500-redis", respGetDown.TraceID)

		logsGetDown := logBuf.String()
		assertNoNotificationSecretLeaks(t, logsGetDown, wGetDown.Body.String(), secrets)
		entriesGetDown := parseNotificationLogEntries(t, logsGetDown)
		var sawPurgeWarn, sawGetErr bool
		for _, entry := range entriesGetDown {
			switch entry["message"] {
			case "notifications_zset_purge_failed":
				sawPurgeWarn = true
				assert.Equal(t, "warn", entry["level"])
				assert.Equal(t, numan_log.DepRedis, entry[numan_log.LogKeyDependency])
				assert.Equal(t, "trace-notif-500-redis", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(1001), entry[numan_log.LogKeyUserID])
			case "http_error_response":
				sawGetErr = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, numan_error.CodeDatabaseError, entry[numan_log.LogKeyErrorCode])
			}
		}
		assert.True(t, sawPurgeWarn, "expected notifications_zset_purge_failed warn log when Redis is down")
		assert.True(t, sawGetErr, "expected http_error_response error log")

		logBuf.Reset()
		wReadDown := performNotificationRequest(rRedisDown, http.MethodPost, "/notifications/read", []byte(`{"read_up_to_id":9001}`), secrets)
		require.Equal(t, http.StatusInternalServerError, wReadDown.Code)
		var respReadDown numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wReadDown.Body.Bytes(), &respReadDown))
		assert.Equal(t, numan_error.CodeCacheError, respReadDown.Code)
		assert.Equal(t, "trace-notif-500-redis", respReadDown.TraceID)
		assert.NotEmpty(t, respReadDown.Error)

		logsReadDown := logBuf.String()
		assertNoNotificationSecretLeaks(t, logsReadDown, wReadDown.Body.String(), secrets)
		entriesReadDown := parseNotificationLogEntries(t, logsReadDown)
		var sawReadErr, sawReadAccessErr bool
		for _, entry := range entriesReadDown {
			switch entry["message"] {
			case "http_error_response":
				sawReadErr = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-notif-500-redis", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(1001), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeCacheError, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			case "http_request_completed":
				sawReadAccessErr = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawReadErr, "expected http_error_response error log on /notifications/read")
		assert.True(t, sawReadAccessErr, "expected http_request_completed error log on /notifications/read")
	})
}
