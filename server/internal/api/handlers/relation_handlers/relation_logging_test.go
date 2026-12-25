package relation_handlers_test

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

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/relation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/relation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type relationTestSecrets struct {
	JWT        string
	HMACSig    string
	HMACSecret string
	Password   string
	TOTPSecret string
	DeviceID   string
	DBInternal string
}

func defaultRelationTestSecrets() relationTestSecrets {
	return relationTestSecrets{
		JWT:        "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.SENTINEL_RELATION_JWT_PAYLOAD.sentinel_sig",
		HMACSig:    "deadbeefcafebabe_SENTINEL_RELATION_HMAC_SIG_998877",
		HMACSecret: "SENTINEL_RELATION_HMAC_SECRET_DO_NOT_LOG_123456",
		Password:   "SENTINEL_RELATION_PASSWORD_HASH_BCRYPT",
		TOTPSecret: "SENTINEL_RELATION_TOTP_BASE32_SECRET",
		DeviceID:   "SENTINEL_RELATION_FIREBASE_DEVICE_ID_987654",
		DBInternal: "pq: password=SENTINEL_RELATION_DB_PASS host=10.0.0.99",
	}
}

type safeRelationLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *safeRelationLogBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *safeRelationLogBuffer) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf.Reset()
}

func (s *safeRelationLogBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func captureRelationTestLogger(t *testing.T) *safeRelationLogBuffer {
	t.Helper()
	buf := &safeRelationLogBuffer{}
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

func buildRelationLoggingRouter(userIDVal any, hasUser bool, traceID string, secrets relationTestSecrets) *gin.Engine {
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
		c.Set("firebaseInstallationID", secrets.DeviceID)
		c.Set("hmac_secret", secrets.HMACSecret)
		c.Set("totp_secret", secrets.TOTPSecret)
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	})

	r.POST("/follow/set", relation_handlers.FollowHandler)
	r.POST("/follow/get", relation_handlers.GetFollowersHandler)
	r.DELETE("/follow/delete", relation_handlers.UnFollowHandler)
	r.POST("/friend/set", relation_handlers.FriendHandler)
	r.POST("/friend/get", relation_handlers.GetFriendsHandler)
	r.DELETE("/friend/delete", relation_handlers.UnFriendHandler)
	r.POST("/block/set", relation_handlers.BlockHandler)
	r.POST("/block/get", relation_handlers.GetBlockedUsersHandler)
	r.DELETE("/block/delete", relation_handlers.UnBlockHandler)

	return r
}

func performRelationRequest(r *gin.Engine, method, path string, body []byte, secrets relationTestSecrets) *httptest.ResponseRecorder {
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
	req.Header.Set("X-Secret", secrets.HMACSecret)
	req.Header.Set("X-Device-ID", secrets.DeviceID)
	req.Header.Set("X-Password-Hash", secrets.Password)
	req.Header.Set("X-TOTP-Secret", secrets.TOTPSecret)
	req.RemoteAddr = "198.51.100.31:41234"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func assertRelationNoSecretLeaks(t *testing.T, logs string, respBody string, secrets relationTestSecrets) {
	t.Helper()
	for _, secret := range []string{
		secrets.JWT,
		secrets.HMACSig,
		secrets.HMACSecret,
		secrets.Password,
		secrets.TOTPSecret,
		secrets.DeviceID,
		secrets.DBInternal,
	} {
		assert.NotContains(t, logs, secret, "structured logs must never leak secret %q", secret)
		assert.NotContains(t, respBody, secret, "HTTP response must never leak secret %q", secret)
	}
	for _, internalLeak := range []string{
		"strconv.ParseInt",
		"sql:",
		"mongo:",
		"invalid character",
		"redis client is nil",
		"clé 'userID' introuvable",
		"struct {}",
	} {
		assert.NotContains(t, respBody, internalLeak, "HTTP response must never leak internal error detail %q", internalLeak)
	}
}

func parseRelationLogEntries(t *testing.T, logs string) []map[string]any {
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

func assertRelationAccessLogOK(t *testing.T, entries []map[string]any, traceID string, userID int64, method, route string) {
	t.Helper()
	var sawAccessLog bool
	for _, entry := range entries {
		if entry["message"] == "http_request_completed" && entry[numan_log.LogKeyRoute] == route {
			sawAccessLog = true
			assert.Equal(t, "info", entry["level"])
			assert.Equal(t, traceID, entry[numan_log.LogKeyTraceID])
			assert.Equal(t, float64(userID), entry[numan_log.LogKeyUserID])
			assert.Equal(t, method, entry[numan_log.LogKeyMethod])
			assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
		}
	}
	assert.True(t, sawAccessLog, "expected http_request_completed info log for %s %s", method, route)
}

func clearRelationWriteBehindQueue(t *testing.T, srv *test.FakeRedisServer) {
	t.Helper()
	for _, k := range srv.Keys("request_cache:q:*") {
		srv.DeleteKey(k)
	}
}

func TestRelationHandlers_NominalStructuredLoggingAndWriteBehind(t *testing.T) {
	fakeRedis := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"id"}, nil), nil
	}, nil)
	seedRelationUsersL1(t, 1001, 2002)
	logBuf := captureRelationTestLogger(t)
	secrets := defaultRelationTestSecrets()
	ctx := context.Background()

	t.Run("POST /follow/set nominal 200 updates L1, enqueues Write-Behind, logs info without secret leaks", func(t *testing.T) {
		logBuf.Reset()
		clearRelationWriteBehindQueue(t, fakeRedis)
		r := buildRelationLoggingRouter(int64(1001), true, "trace-rel-follow-set", secrets)

		w := performRelationRequest(r, http.MethodPost, "/follow/set", []byte(`{"target_id":2002}`), secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.Contains(t, w.Body.String(), "Subscribe")
		assert.Equal(t, variables.RelationStateFollow, cache_service.RelationValue(ctx, 2002, 1001))
		assert.NotEmpty(t, fakeRedis.Keys("request_cache:q:*"), "Follow must enqueue Write-Behind event")

		logs := logBuf.String()
		assertRelationNoSecretLeaks(t, logs, w.Body.String(), secrets)
		assertRelationAccessLogOK(t, parseRelationLogEntries(t, logs), "trace-rel-follow-set", 1001, http.MethodPost, "/follow/set")
	})

	t.Run("POST /follow/get nominal 200 returns hydrated followers and logs info without secret leaks", func(t *testing.T) {
		logBuf.Reset()
		r := buildRelationLoggingRouter(int64(1001), true, "trace-rel-follow-get", secrets)

		w := performRelationRequest(r, http.MethodPost, "/follow/get", []byte(`{"target_id":2002,"limit":20,"offset":0}`), secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		var out relation_models.GetFollowersOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		require.Len(t, out.Users, 1)
		assert.Equal(t, int64(1001), out.Users[0].User.ID)

		logs := logBuf.String()
		assertRelationNoSecretLeaks(t, logs, w.Body.String(), secrets)
		assertRelationAccessLogOK(t, parseRelationLogEntries(t, logs), "trace-rel-follow-get", 1001, http.MethodPost, "/follow/get")
	})

	t.Run("DELETE /follow/delete nominal 200 updates L1, enqueues Write-Behind, logs info without secret leaks", func(t *testing.T) {
		logBuf.Reset()
		clearRelationWriteBehindQueue(t, fakeRedis)
		r := buildRelationLoggingRouter(int64(1001), true, "trace-rel-follow-del", secrets)

		w := performRelationRequest(r, http.MethodDelete, "/follow/delete", []byte(`{"target_id":2002}`), secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.Contains(t, w.Body.String(), "UnSubscribe")
		assert.Equal(t, variables.RelationStateNone, cache_service.RelationValue(ctx, 2002, 1001))
		assert.NotEmpty(t, fakeRedis.Keys("request_cache:q:*"), "UnFollow must enqueue Write-Behind event")

		logs := logBuf.String()
		assertRelationNoSecretLeaks(t, logs, w.Body.String(), secrets)
		assertRelationAccessLogOK(t, parseRelationLogEntries(t, logs), "trace-rel-follow-del", 1001, http.MethodDelete, "/follow/delete")
	})

	t.Run("POST /friend/set nominal 200 updates L1, enqueues Write-Behind, logs info without secret leaks", func(t *testing.T) {
		logBuf.Reset()
		clearRelationWriteBehindQueue(t, fakeRedis)
		r := buildRelationLoggingRouter(int64(1001), true, "trace-rel-friend-set", secrets)

		w := performRelationRequest(r, http.MethodPost, "/friend/set", []byte(`{"target_id":2002}`), secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.Contains(t, w.Body.String(), "PromoteToFriend")
		assert.NotEmpty(t, fakeRedis.Keys("request_cache:q:*"), "Friend must enqueue Write-Behind event")

		logs := logBuf.String()
		assertRelationNoSecretLeaks(t, logs, w.Body.String(), secrets)
		assertRelationAccessLogOK(t, parseRelationLogEntries(t, logs), "trace-rel-friend-set", 1001, http.MethodPost, "/friend/set")
	})

	t.Run("POST /friend/get nominal 200 returns hydrated friends and logs info without secret leaks", func(t *testing.T) {
		require.NoError(t, cache_service.UpdateRelationState(ctx, 2002, 1001, variables.RelationStateFriend, domain.NowMillis()))
		logBuf.Reset()
		r := buildRelationLoggingRouter(int64(1001), true, "trace-rel-friend-get", secrets)

		w := performRelationRequest(r, http.MethodPost, "/friend/get", []byte(`{"target_id":2002,"limit":20,"offset":0}`), secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		var out relation_models.GetFriendsOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		require.Len(t, out.Users, 1)
		assert.Equal(t, int64(1001), out.Users[0].User.ID)

		logs := logBuf.String()
		assertRelationNoSecretLeaks(t, logs, w.Body.String(), secrets)
		assertRelationAccessLogOK(t, parseRelationLogEntries(t, logs), "trace-rel-friend-get", 1001, http.MethodPost, "/friend/get")
	})

	t.Run("DELETE /friend/delete nominal 200 demotes L1, enqueues Write-Behind, logs info without secret leaks", func(t *testing.T) {
		require.NoError(t, cache_service.UpdateRelationState(ctx, 2002, 1001, variables.RelationStateFriend, domain.NowMillis()))
		logBuf.Reset()
		clearRelationWriteBehindQueue(t, fakeRedis)
		r := buildRelationLoggingRouter(int64(1001), true, "trace-rel-friend-del", secrets)

		w := performRelationRequest(r, http.MethodDelete, "/friend/delete", []byte(`{"target_id":2002}`), secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.Contains(t, w.Body.String(), "DemoteToFollower")
		assert.NotEmpty(t, fakeRedis.Keys("request_cache:q:*"), "UnFriend must enqueue Write-Behind event")

		logs := logBuf.String()
		assertRelationNoSecretLeaks(t, logs, w.Body.String(), secrets)
		assertRelationAccessLogOK(t, parseRelationLogEntries(t, logs), "trace-rel-friend-del", 1001, http.MethodDelete, "/friend/delete")
	})

	t.Run("POST /block/set nominal 200 updates L1, enqueues Write-Behind, logs info without secret leaks", func(t *testing.T) {
		require.NoError(t, cache_service.UpdateRelationState(ctx, 2002, 1001, variables.RelationStateNone, domain.NowMillis()))
		logBuf.Reset()
		clearRelationWriteBehindQueue(t, fakeRedis)
		r := buildRelationLoggingRouter(int64(1001), true, "trace-rel-block-set", secrets)

		w := performRelationRequest(r, http.MethodPost, "/block/set", []byte(`{"target_id":2002}`), secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.Contains(t, w.Body.String(), "Block")
		assert.Equal(t, variables.RelationStateBlocked, cache_service.RelationValue(ctx, 2002, 1001))
		assert.NotEmpty(t, fakeRedis.Keys("request_cache:q:*"), "Block must enqueue Write-Behind event")

		logs := logBuf.String()
		assertRelationNoSecretLeaks(t, logs, w.Body.String(), secrets)
		assertRelationAccessLogOK(t, parseRelationLogEntries(t, logs), "trace-rel-block-set", 1001, http.MethodPost, "/block/set")
	})

	t.Run("POST /block/get nominal 200 returns hydrated blocked users and logs info without secret leaks", func(t *testing.T) {
		logBuf.Reset()
		r := buildRelationLoggingRouter(int64(1001), true, "trace-rel-block-get", secrets)

		w := performRelationRequest(r, http.MethodPost, "/block/get", []byte(`{"limit":20,"offset":0}`), secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		var out relation_models.GetBlockedOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		require.Len(t, out.Users, 1)
		assert.Equal(t, int64(2002), out.Users[0].User.ID)

		logs := logBuf.String()
		assertRelationNoSecretLeaks(t, logs, w.Body.String(), secrets)
		assertRelationAccessLogOK(t, parseRelationLogEntries(t, logs), "trace-rel-block-get", 1001, http.MethodPost, "/block/get")
	})

	t.Run("DELETE /block/delete nominal 200 updates L1, enqueues Write-Behind, logs info without secret leaks", func(t *testing.T) {
		logBuf.Reset()
		clearRelationWriteBehindQueue(t, fakeRedis)
		r := buildRelationLoggingRouter(int64(1001), true, "trace-rel-block-del", secrets)

		w := performRelationRequest(r, http.MethodDelete, "/block/delete", []byte(`{"target_id":2002}`), secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.Contains(t, w.Body.String(), "UnBlock")
		assert.Equal(t, variables.RelationStateNone, cache_service.RelationValue(ctx, 2002, 1001))
		assert.NotEmpty(t, fakeRedis.Keys("request_cache:q:*"), "UnBlock must enqueue Write-Behind event")

		logs := logBuf.String()
		assertRelationNoSecretLeaks(t, logs, w.Body.String(), secrets)
		assertRelationAccessLogOK(t, parseRelationLogEntries(t, logs), "trace-rel-block-del", 1001, http.MethodDelete, "/block/delete")
	})
}

func TestRelationHandlers_ErrorEnvelopesAndStructuredLogging(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	seedRelationUsersL1(t, 1001, 2002)
	logBuf := captureRelationTestLogger(t)
	secrets := defaultRelationTestSecrets()

	allRoutes := []struct {
		method string
		path   string
		body   []byte
	}{
		{method: http.MethodPost, path: "/follow/set", body: []byte(`{"target_id":2002}`)},
		{method: http.MethodPost, path: "/follow/get", body: []byte(`{"target_id":2002}`)},
		{method: http.MethodDelete, path: "/follow/delete", body: []byte(`{"target_id":2002}`)},
		{method: http.MethodPost, path: "/friend/set", body: []byte(`{"target_id":2002}`)},
		{method: http.MethodPost, path: "/friend/get", body: []byte(`{"target_id":2002}`)},
		{method: http.MethodDelete, path: "/friend/delete", body: []byte(`{"target_id":2002}`)},
		{method: http.MethodPost, path: "/block/set", body: []byte(`{"target_id":2002}`)},
		{method: http.MethodPost, path: "/block/get", body: []byte(`{"limit":10,"offset":0}`)},
		{method: http.MethodDelete, path: "/block/delete", body: []byte(`{"target_id":2002}`)},
	}

	t.Run("missing or corrupt userID across all 9 routes emits 401 warn log with trace_id and zero secret leaks", func(t *testing.T) {
		for _, rt := range allRoutes {
			logBuf.Reset()
			missingRouter := buildRelationLoggingRouter(nil, false, "trace-rel-401-missing", secrets)
			w := performRelationRequest(missingRouter, rt.method, rt.path, rt.body, secrets)
			require.Equal(t, http.StatusUnauthorized, w.Code, "route=%s %s", rt.method, rt.path)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeUserIsNotIdentified, resp.Code)
			assert.Equal(t, "trace-rel-401-missing", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertRelationNoSecretLeaks(t, logs, w.Body.String(), secrets)
			entries := parseRelationLogEntries(t, logs)
			var sawSecWarn bool
			for _, entry := range entries {
				if entry["message"] == "http_security_error_response" {
					sawSecWarn = true
					assert.Equal(t, "warn", entry["level"])
					assert.Equal(t, "trace-rel-401-missing", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, numan_error.CodeUserIsNotIdentified, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusUnauthorized), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawSecWarn, "expected http_security_error_response for %s %s", rt.method, rt.path)

			logBuf.Reset()
			corruptRouter := buildRelationLoggingRouter(struct{}{}, true, "trace-rel-401-corrupt", secrets)
			wCorrupt := performRelationRequest(corruptRouter, rt.method, rt.path, rt.body, secrets)
			require.Equal(t, http.StatusUnauthorized, wCorrupt.Code, "route=%s %s", rt.method, rt.path)

			var corruptResp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wCorrupt.Body.Bytes(), &corruptResp))
			assert.Equal(t, numan_error.CodeUnauthorized, corruptResp.Code)
			assert.Equal(t, "trace-rel-401-corrupt", corruptResp.TraceID)
			assertRelationNoSecretLeaks(t, logBuf.String(), wCorrupt.Body.String(), secrets)
			assert.Contains(t, logBuf.String(), `"error_code":"UNAUTHORIZED"`)
		}
	})

	t.Run("validation and self-action errors produce sanitized 400 PublicErrorResponse and debug log with trace_id and user_id", func(t *testing.T) {
		badStrRouter := buildRelationLoggingRouter("not-a-number", true, "trace-rel-400-uid", secrets)
		for _, rt := range allRoutes {
			logBuf.Reset()
			w := performRelationRequest(badStrRouter, rt.method, rt.path, rt.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "route=%s %s", rt.method, rt.path)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-rel-400-uid", resp.TraceID)
			assertRelationNoSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
		}

		router := buildRelationLoggingRouter(int64(1001), true, "trace-rel-400", secrets)
		badCases := []struct {
			method string
			path   string
			body   []byte
		}{
			{method: http.MethodPost, path: "/follow/set", body: []byte(`{malformed`)},
			{method: http.MethodPost, path: "/follow/set", body: []byte(`{}`)},
			{method: http.MethodPost, path: "/follow/set", body: []byte(`{"target_id":-5}`)},
			{method: http.MethodPost, path: "/follow/set", body: []byte(`{"target_id":1001}`)},
			{method: http.MethodDelete, path: "/follow/delete", body: []byte(`{malformed`)},
			{method: http.MethodDelete, path: "/follow/delete", body: []byte(`{"target_id":1001}`)},
			{method: http.MethodPost, path: "/follow/get", body: []byte(`{malformed`)},
			{method: http.MethodPost, path: "/follow/get", body: []byte(`{}`)},
			{method: http.MethodPost, path: "/follow/get", body: []byte(`{"target_id":2002,"limit":101}`)},
			{method: http.MethodPost, path: "/follow/get", body: []byte(`{"target_id":2002,"offset":-1}`)},
			{method: http.MethodPost, path: "/friend/set", body: []byte(`{malformed`)},
			{method: http.MethodPost, path: "/friend/set", body: []byte(`{"target_id":-1}`)},
			{method: http.MethodPost, path: "/friend/set", body: []byte(`{"target_id":1001}`)},
			{method: http.MethodDelete, path: "/friend/delete", body: []byte(`{malformed`)},
			{method: http.MethodDelete, path: "/friend/delete", body: []byte(`{"target_id":1001}`)},
			{method: http.MethodPost, path: "/friend/get", body: []byte(`{malformed`)},
			{method: http.MethodPost, path: "/friend/get", body: []byte(`{"target_id":2002,"limit":101}`)},
			{method: http.MethodPost, path: "/friend/get", body: []byte(`{"target_id":2002,"offset":-1}`)},
			{method: http.MethodPost, path: "/block/set", body: []byte(`{malformed`)},
			{method: http.MethodPost, path: "/block/set", body: []byte(`{"target_id":-1}`)},
			{method: http.MethodPost, path: "/block/set", body: []byte(`{"target_id":1001}`)},
			{method: http.MethodDelete, path: "/block/delete", body: []byte(`{malformed`)},
			{method: http.MethodDelete, path: "/block/delete", body: []byte(`{"target_id":1001}`)},
			{method: http.MethodPost, path: "/block/get", body: []byte(`{malformed`)},
			{method: http.MethodPost, path: "/block/get", body: []byte(`{"limit":101}`)},
			{method: http.MethodPost, path: "/block/get", body: []byte(`{"offset":-1}`)},
		}

		for _, tc := range badCases {
			logBuf.Reset()
			w := performRelationRequest(router, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "route=%s %s body=%s", tc.method, tc.path, string(tc.body))

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-rel-400", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertRelationNoSecretLeaks(t, logs, w.Body.String(), secrets)
			entries := parseRelationLogEntries(t, logs)
			var sawClientErr bool
			for _, entry := range entries {
				if entry["message"] == "http_client_error_response" {
					sawClientErr = true
					assert.Equal(t, "debug", entry["level"])
					assert.Equal(t, "trace-rel-400", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(1001), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeInvalidPayload, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusBadRequest), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawClientErr, "expected http_client_error_response log for %s %s", tc.method, tc.path)
		}
	})

	t.Run("403 Forbidden on blocked relation and restricted visibility emits warn log with trace_id and user_id", func(t *testing.T) {
		ctx := context.Background()
		require.NoError(t, cache_service.UpdateRelationState(ctx, 2002, 1001, variables.RelationStateBlocked, domain.NowMillis()))
		t.Cleanup(func() {
			_ = cache_service.UpdateRelationState(context.Background(), 2002, 1001, variables.RelationStateNone, domain.NowMillis())
			_ = cache_service.UpdateUserLiteInSpeedCache(context.Background(), lite_models.UserLiteRequest{
				ID: 2002, Username: "user_two", Grade: variables.UserGradeUser, TrustScore: 0.90, HideConnections: variables.ConnectionsVisibilityPublic,
			})
		})

		router := buildRelationLoggingRouter(int64(1001), true, "trace-rel-403", secrets)
		forbiddenBlockedCases := []struct {
			method string
			path   string
			body   []byte
		}{
			{method: http.MethodPost, path: "/follow/set", body: []byte(`{"target_id":2002}`)},
			{method: http.MethodDelete, path: "/follow/delete", body: []byte(`{"target_id":2002}`)},
			{method: http.MethodPost, path: "/friend/set", body: []byte(`{"target_id":2002}`)},
			{method: http.MethodDelete, path: "/friend/delete", body: []byte(`{"target_id":2002}`)},
			{method: http.MethodPost, path: "/follow/get", body: []byte(`{"target_id":2002}`)},
			{method: http.MethodPost, path: "/friend/get", body: []byte(`{"target_id":2002}`)},
		}

		for _, tc := range forbiddenBlockedCases {
			logBuf.Reset()
			w := performRelationRequest(router, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusForbidden, w.Code, "route=%s %s body=%s", tc.method, tc.path, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeForbidden, resp.Code)
			assert.Equal(t, "trace-rel-403", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertRelationNoSecretLeaks(t, logs, w.Body.String(), secrets)
			entries := parseRelationLogEntries(t, logs)
			var sawSecWarn bool
			for _, entry := range entries {
				if entry["message"] == "http_security_error_response" {
					sawSecWarn = true
					assert.Equal(t, "warn", entry["level"])
					assert.Equal(t, "trace-rel-403", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(1001), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeForbidden, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusForbidden), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawSecWarn, "expected http_security_error_response for %s %s", tc.method, tc.path)
		}

		// Also verify ConnectionsVisibilityPrivate rejects non-blocked viewer on /follow/get and /friend/get
		require.NoError(t, cache_service.UpdateRelationState(ctx, 2002, 1001, variables.RelationStateFollow, domain.NowMillis()))
		require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
			ID: 2002, Username: "user_two", Grade: variables.UserGradeUser, TrustScore: 0.90, HideConnections: variables.ConnectionsVisibilityPrivate,
		}))
		for _, path := range []string{"/follow/get", "/friend/get"} {
			logBuf.Reset()
			w := performRelationRequest(router, http.MethodPost, path, []byte(`{"target_id":2002}`), secrets)
			require.Equal(t, http.StatusForbidden, w.Code, "path=%s", path)
			assertRelationNoSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
			assert.Contains(t, logBuf.String(), `"error_code":"FORBIDDEN_ACCESS"`)
		}
	})

	t.Run("404 Not Found when target or caller profile does not exist emits debug log without secret leaks", func(t *testing.T) {
		_, cleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)
		defer cleanup()

		routerExistingCaller := buildRelationLoggingRouter(int64(1001), true, "trace-rel-404", secrets)
		for _, path := range []string{"/follow/get", "/friend/get"} {
			logBuf.Reset()
			w := performRelationRequest(routerExistingCaller, http.MethodPost, path, []byte(`{"target_id":999901}`), secrets)
			require.Equal(t, http.StatusNotFound, w.Code, "path=%s body=%s", path, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeNotFound, resp.Code)
			assert.Equal(t, "trace-rel-404", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertRelationNoSecretLeaks(t, logs, w.Body.String(), secrets)
			entries := parseRelationLogEntries(t, logs)
			var sawClientErr bool
			for _, entry := range entries {
				if entry["message"] == "http_client_error_response" {
					sawClientErr = true
					assert.Equal(t, "debug", entry["level"])
					assert.Equal(t, "trace-rel-404", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(1001), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeNotFound, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusNotFound), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawClientErr, "expected http_client_error_response for %s", path)
		}

		// /block/get checks caller profile existence
		logBuf.Reset()
		routerMissingCaller := buildRelationLoggingRouter(int64(999902), true, "trace-rel-404-block", secrets)
		wBlock := performRelationRequest(routerMissingCaller, http.MethodPost, "/block/get", []byte(`{"limit":10}`), secrets)
		require.Equal(t, http.StatusNotFound, wBlock.Code, "body=%s", wBlock.Body.String())
		assertRelationNoSecretLeaks(t, logBuf.String(), wBlock.Body.String(), secrets)
		assert.Contains(t, logBuf.String(), `"error_code":"RESOURCE_NOT_FOUND"`)
	})

	t.Run("500 Database Error on L3 fallback across read routes sanitizes HTTP response and logs error with trace_id and user_id", func(t *testing.T) {
		_, cleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "func_load_relations_paginated_by_direction") {
				return nil, numan_error.New(secrets.DBInternal)
			}
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)
		defer cleanup()

		router := buildRelationLoggingRouter(int64(1001), true, "trace-rel-500-db", secrets)
		readCases := []struct {
			path string
			body []byte
		}{
			{path: "/follow/get", body: []byte(`{"target_id":2002,"limit":10,"offset":0}`)},
			{path: "/friend/get", body: []byte(`{"target_id":2002,"limit":10,"offset":0}`)},
			{path: "/block/get", body: []byte(`{"limit":10,"offset":0}`)},
		}

		for _, tc := range readCases {
			logBuf.Reset()
			w := performRelationRequest(router, http.MethodPost, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusInternalServerError, w.Code, "path=%s body=%s", tc.path, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeDatabaseError, resp.Code)
			assert.Equal(t, "trace-rel-500-db", resp.TraceID)
			assert.NotEmpty(t, resp.Error)
			assert.NotContains(t, w.Body.String(), secrets.DBInternal)
			assert.NotContains(t, w.Body.String(), "10.0.0.99")

			logs := logBuf.String()
			for _, hdrSecret := range []string{secrets.JWT, secrets.HMACSig, secrets.HMACSecret, secrets.Password, secrets.TOTPSecret, secrets.DeviceID} {
				assert.NotContains(t, logs, hdrSecret)
				assert.NotContains(t, w.Body.String(), hdrSecret)
			}

			entries := parseRelationLogEntries(t, logs)
			var sawErrorLog bool
			for _, entry := range entries {
				if entry["message"] == "http_error_response" {
					sawErrorLog = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, "trace-rel-500-db", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(1001), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeDatabaseError, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawErrorLog, "expected http_error_response for %s", tc.path)
		}
	})

	t.Run("500 Cache Error on mutation routes when Redis unavailable logs error with trace_id and user_id without secret leaks", func(t *testing.T) {
		_, cleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "func_get_relation_state") {
				// Simulate active state in L3 so un-actions reach UpdateRelationState instead of idempotent no-op
				return test.NewMockRows([]string{"func_get_relation_state"}, [][]driver.Value{{int64(variables.RelationStateFollow)}}), nil
			}
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)
		defer cleanup()

		restoreRedis := test.DisableTestRedis(t)
		defer restoreRedis()

		// For un-actions: UnFollow requires RelationStateFollow, UnFriend requires RelationStateFriend, UnBlock requires RelationStateBlocked.
		// Using distinct mock states per route ensures every mutation hits UpdateRelationState -> 500 CACHE_ERROR.
		mutationCases := []struct {
			method       string
			path         string
			mockState    int64
			expectedCode string
		}{
			{method: http.MethodPost, path: "/follow/set", mockState: int64(variables.RelationStateNone), expectedCode: numan_error.CodeCacheError},
			{method: http.MethodDelete, path: "/follow/delete", mockState: int64(variables.RelationStateFollow), expectedCode: numan_error.CodeCacheError},
			{method: http.MethodPost, path: "/friend/set", mockState: int64(variables.RelationStateNone), expectedCode: numan_error.CodeCacheError},
			{method: http.MethodDelete, path: "/friend/delete", mockState: int64(variables.RelationStateFriend), expectedCode: numan_error.CodeCacheError},
			{method: http.MethodPost, path: "/block/set", mockState: int64(variables.RelationStateNone), expectedCode: numan_error.CodeCacheError},
			{method: http.MethodDelete, path: "/block/delete", mockState: int64(variables.RelationStateBlocked), expectedCode: numan_error.CodeCacheError},
		}

		router := buildRelationLoggingRouter(int64(1001), true, "trace-rel-500-redis", secrets)
		for _, tc := range mutationCases {
			_, caseCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "func_get_relation_state") {
					return test.NewMockRows([]string{"func_get_relation_state"}, [][]driver.Value{{tc.mockState}}), nil
				}
				return test.NewMockRows([]string{"id"}, nil), nil
			}, nil)

			logBuf.Reset()
			w := performRelationRequest(router, tc.method, tc.path, []byte(`{"target_id":2002}`), secrets)
			caseCleanup()

			require.Equal(t, http.StatusInternalServerError, w.Code, "route=%s %s body=%s", tc.method, tc.path, w.Body.String())
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, tc.expectedCode, resp.Code)
			assert.Equal(t, "trace-rel-500-redis", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertRelationNoSecretLeaks(t, logs, w.Body.String(), secrets)
			entries := parseRelationLogEntries(t, logs)
			var sawHTTP500 bool
			for _, entry := range entries {
				if entry["message"] == "http_error_response" {
					sawHTTP500 = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, "trace-rel-500-redis", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(1001), entry[numan_log.LogKeyUserID])
					assert.Equal(t, tc.expectedCode, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawHTTP500, "expected http_error_response for %s %s", tc.method, tc.path)
		}
	})
}
