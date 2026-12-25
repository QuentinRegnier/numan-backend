package post_handlers_test

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/post_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type postTestSecrets struct {
	JWT        string
	HMACSig    string
	HMACSecret string
	Password   string
	TOTPSecret string
	DeviceID   string
	DBInternal string
}

func defaultPostTestSecrets() postTestSecrets {
	return postTestSecrets{
		JWT:        "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.SENTINEL_POST_JWT_PAYLOAD.sentinel_sig",
		HMACSig:    "deadbeefcafebabe_SENTINEL_POST_HMAC_SIG_998877",
		HMACSecret: "SENTINEL_POST_HMAC_SECRET_DO_NOT_LOG_123456",
		Password:   "SENTINEL_POST_PASSWORD_HASH_BCRYPT",
		TOTPSecret: "SENTINEL_POST_TOTP_BASE32_SECRET",
		DeviceID:   "SENTINEL_POST_FIREBASE_DEVICE_ID_987654",
		DBInternal: "pq: password=SENTINEL_POST_DB_PASS host=10.0.0.99",
	}
}

type safePostLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *safePostLogBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *safePostLogBuffer) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf.Reset()
}

func (s *safePostLogBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func capturePostTestLogger(t *testing.T) *safePostLogBuffer {
	t.Helper()
	buf := &safePostLogBuffer{}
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

func buildPostLoggingRouter(userIDVal any, hasUser bool, traceID, sessionID string, secrets postTestSecrets) *gin.Engine {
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
		c.Set("totp_secret", secrets.TOTPSecret)
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	})

	r.POST("/posts/get", post_handlers.GetPostHandler)
	r.POST("/posts/user/get", post_handlers.GetUserPostsHandler)
	r.POST("/posts/set", middleware.TrustScoreMiddleware(), post_handlers.CreatePostHandler)
	r.PUT("/posts/update", post_handlers.UpdatePostHandler)
	r.DELETE("/posts/delete", post_handlers.DeletePostHandler)

	return r
}

func performPostRequest(r *gin.Engine, method, path string, body []byte, secrets postTestSecrets) *httptest.ResponseRecorder {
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
	req.RemoteAddr = "198.51.100.25:41234"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func assertPostNoSecretLeaks(t *testing.T, logs, respBody string, secrets postTestSecrets) {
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

func parsePostLogEntries(t *testing.T, raw string) []map[string]any {
	t.Helper()
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	var entries []map[string]any
	for _, line := range strings.Split(trimmed, "\n") {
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

func TestPostHandlers_NominalStructuredLoggingAndWriteBehind(t *testing.T) {
	fakeRedis := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	seedPostL1(t, 5301, 1001)
	logBuf := capturePostTestLogger(t)
	secrets := defaultPostTestSecrets()

	ctx := context.Background()
	now := domain.NowMillis()
	require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
		ID: 9601, OwnerID: 1001, StoragePath: "posts/9601.avif", Visibility: variables.MediaVisibilityPending, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
		ID: 1002, Username: "quarantined_author", Grade: variables.UserGradeUser, TrustScore: 0.25,
	}))
	require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
		ID: 9602, OwnerID: 1002, StoragePath: "posts/9602.avif", Visibility: variables.MediaVisibilityPending, CreatedAt: now, UpdatedAt: now,
	}))

	t.Run("POST /posts/set nominal 201 creates post, enqueues write-behind, emits info access log without secrets", func(t *testing.T) {
		logBuf.Reset()
		r := buildPostLoggingRouter(int64(1001), true, "trace-post-set-201", "sess-post-set-201", secrets)
		body, _ := json.Marshal(post_models.CreatePostInput{
			Content:    "Publication nominale Numan #golang",
			Hashtags:   []string{"golang"},
			MediaIDs:   []int64{9601},
			Visibility: variables.PostVisibilityAll,
			LangISO:    "fr",
		})

		w := performPostRequest(r, http.MethodPost, "/posts/set", body, secrets)
		require.Equal(t, http.StatusCreated, w.Code, "body=%s", w.Body.String())

		var resp post_models.CreatePostResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Greater(t, resp.PostID, int64(0))
		assert.Equal(t, variables.PostVisibilityAll, resp.Visibility)
		assert.False(t, resp.RequiresModeration)

		cachedPost, errCache := object_cache_service.GetPostFromObjectCache(ctx, resp.PostID)
		require.NoError(t, errCache)
		assert.Equal(t, int64(1001), cachedPost.UserID)
		assert.Equal(t, variables.PostVisibilityAll, cachedPost.Visibility)

		events := test.ReadWriteBehindEvents(t, fakeRedis)
		var foundCreate bool
		for _, evt := range events {
			if evt.Type == redis.EntityPost && evt.Action == redis.ActionCreate && evt.ID == resp.PostID {
				foundCreate = true
				assert.Equal(t, redis.TargetAll, evt.Targets)
			}
		}
		assert.True(t, foundCreate, "CreatePost must enqueue Write-Behind EntityPost ActionCreate")

		logs := logBuf.String()
		assertPostNoSecretLeaks(t, logs, w.Body.String(), secrets)
		entries := parsePostLogEntries(t, logs)
		var sawAccessLog bool
		for _, e := range entries {
			if e["message"] == "http_request_completed" {
				sawAccessLog = true
				assert.Equal(t, "info", e["level"])
				assert.Equal(t, "trace-post-set-201", e[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(1001), e[numan_log.LogKeyUserID])
				assert.Equal(t, "sess-post-set-201", e[numan_log.LogKeySessionID])
				assert.Equal(t, http.MethodPost, e[numan_log.LogKeyMethod])
				assert.Equal(t, "/posts/set", e[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusCreated), e[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccessLog, "expected http_request_completed log entry")
	})

	t.Run("POST /posts/set with TrustScoreMiddleware (<0.40) enforces quarantine visibility=3 and requires_moderation=true", func(t *testing.T) {
		logBuf.Reset()
		r := buildPostLoggingRouter(int64(1002), true, "trace-post-quarantine-201", "sess-post-quarantine", secrets)
		body, _ := json.Marshal(post_models.CreatePostInput{
			Content:    "Post en quarantaine TrustScore",
			Hashtags:   []string{"test"},
			MediaIDs:   []int64{9602},
			Visibility: variables.PostVisibilityAll,
			LangISO:    "fr",
		})

		w := performPostRequest(r, http.MethodPost, "/posts/set", body, secrets)
		require.Equal(t, http.StatusCreated, w.Code, "body=%s", w.Body.String())

		var resp post_models.CreatePostResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Greater(t, resp.PostID, int64(0))
		assert.Equal(t, variables.PostVisibilityQuarantine, resp.Visibility)
		assert.True(t, resp.RequiresModeration)
		assert.NotEmpty(t, resp.Message)

		cachedPost, errCache := object_cache_service.GetPostFromObjectCache(ctx, resp.PostID)
		require.NoError(t, errCache)
		assert.Equal(t, variables.PostVisibilityQuarantine, cachedPost.Visibility)

		// Quarantined posts must not be indexed in the public UserTimeline ZSET
		timelineIDs, _ := cache_service.GetTopUserPostIDs(ctx, 1002, 0, 10)
		assert.NotContains(t, timelineIDs, resp.PostID)

		logs := logBuf.String()
		assertPostNoSecretLeaks(t, logs, w.Body.String(), secrets)
		entries := parsePostLogEntries(t, logs)
		var sawAccessLog bool
		for _, e := range entries {
			if e["message"] == "http_request_completed" {
				sawAccessLog = true
				assert.Equal(t, "info", e["level"])
				assert.Equal(t, "trace-post-quarantine-201", e[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(1002), e[numan_log.LogKeyUserID])
				assert.Equal(t, "/posts/set", e[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusCreated), e[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccessLog, "expected http_request_completed log entry")
	})

	t.Run("POST /posts/get nominal 200 emits info access log and leaks no secrets", func(t *testing.T) {
		logBuf.Reset()
		r := buildPostLoggingRouter(int64(1001), true, "trace-post-get-200", "sess-post-get-200", secrets)
		body, _ := json.Marshal(post_models.GetPostInput{PostIDs: []int64{5301}})

		w := performPostRequest(r, http.MethodPost, "/posts/get", body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out []post_models.GetPostOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		require.Len(t, out, 1)
		assert.Equal(t, int64(5301), out[0].PostID)

		logs := logBuf.String()
		assertPostNoSecretLeaks(t, logs, w.Body.String(), secrets)
		entries := parsePostLogEntries(t, logs)
		var sawAccessLog bool
		for _, e := range entries {
			if e["message"] == "http_request_completed" {
				sawAccessLog = true
				assert.Equal(t, "info", e["level"])
				assert.Equal(t, "trace-post-get-200", e[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(1001), e[numan_log.LogKeyUserID])
				assert.Equal(t, http.MethodPost, e[numan_log.LogKeyMethod])
				assert.Equal(t, "/posts/get", e[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), e[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccessLog)
	})

	t.Run("POST /posts/user/get nominal 200 emits info access log and leaks no secrets", func(t *testing.T) {
		logBuf.Reset()
		r := buildPostLoggingRouter(int64(1001), true, "trace-post-user-200", "sess-post-user-200", secrets)
		body, _ := json.Marshal(post_models.GetUserPostsInput{TargetUserID: 1001, Limit: 10, Offset: 0})

		w := performPostRequest(r, http.MethodPost, "/posts/user/get", body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out []post_models.GetPostOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		require.NotEmpty(t, out)

		logs := logBuf.String()
		assertPostNoSecretLeaks(t, logs, w.Body.String(), secrets)
		entries := parsePostLogEntries(t, logs)
		var sawAccessLog bool
		for _, e := range entries {
			if e["message"] == "http_request_completed" {
				sawAccessLog = true
				assert.Equal(t, "info", e["level"])
				assert.Equal(t, "trace-post-user-200", e[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(1001), e[numan_log.LogKeyUserID])
				assert.Equal(t, http.MethodPost, e[numan_log.LogKeyMethod])
				assert.Equal(t, "/posts/user/get", e[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), e[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccessLog)
	})

	t.Run("PUT /posts/update nominal 200 updates L1, enqueues write-behind, emits info access log", func(t *testing.T) {
		logBuf.Reset()
		r := buildPostLoggingRouter(int64(1001), true, "trace-post-upd-200", "sess-post-upd-200", secrets)
		body, _ := json.Marshal(post_models.UpdatePostInput{
			PostID:     5301,
			Content:    "Contenu mis à jour proprement",
			Visibility: variables.PostVisibilityAll,
		})

		w := performPostRequest(r, http.MethodPut, "/posts/update", body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		updated, errCache := object_cache_service.GetPostFromObjectCache(ctx, 5301)
		require.NoError(t, errCache)
		assert.Equal(t, "Contenu mis à jour proprement", updated.Content)

		events := test.ReadWriteBehindEvents(t, fakeRedis)
		var foundUpdate bool
		for _, evt := range events {
			if evt.Type == redis.EntityPost && evt.Action == redis.ActionUpdate && evt.ID == 5301 {
				foundUpdate = true
			}
		}
		assert.True(t, foundUpdate, "UpdatePost must enqueue Write-Behind EntityPost ActionUpdate")

		logs := logBuf.String()
		assertPostNoSecretLeaks(t, logs, w.Body.String(), secrets)
		entries := parsePostLogEntries(t, logs)
		var sawAccessLog bool
		for _, e := range entries {
			if e["message"] == "http_request_completed" {
				sawAccessLog = true
				assert.Equal(t, "info", e["level"])
				assert.Equal(t, "trace-post-upd-200", e[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(1001), e[numan_log.LogKeyUserID])
				assert.Equal(t, http.MethodPut, e[numan_log.LogKeyMethod])
				assert.Equal(t, "/posts/update", e[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), e[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccessLog)
	})

	t.Run("DELETE /posts/delete nominal 200 tombstones L1, enqueues write-behind, emits info access log", func(t *testing.T) {
		logBuf.Reset()
		r := buildPostLoggingRouter(int64(1001), true, "trace-post-del-200", "sess-post-del-200", secrets)
		body, _ := json.Marshal(post_models.DeletePostInput{PostID: 5301})

		w := performPostRequest(r, http.MethodDelete, "/posts/delete", body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		tombstone, errCache := object_cache_service.GetPostFromObjectCache(ctx, 5301)
		require.NoError(t, errCache)
		assert.Equal(t, variables.PostVisibilityDeleted, tombstone.Visibility)

		events := test.ReadWriteBehindEvents(t, fakeRedis)
		var foundDelete bool
		for _, evt := range events {
			if evt.Type == redis.EntityPost && evt.Action == redis.ActionDelete && evt.ID == 5301 {
				foundDelete = true
			}
		}
		assert.True(t, foundDelete, "DeletePost must enqueue Write-Behind EntityPost ActionDelete")

		logs := logBuf.String()
		assertPostNoSecretLeaks(t, logs, w.Body.String(), secrets)
		entries := parsePostLogEntries(t, logs)
		var sawAccessLog bool
		for _, e := range entries {
			if e["message"] == "http_request_completed" {
				sawAccessLog = true
				assert.Equal(t, "info", e["level"])
				assert.Equal(t, "trace-post-del-200", e[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(1001), e[numan_log.LogKeyUserID])
				assert.Equal(t, http.MethodDelete, e[numan_log.LogKeyMethod])
				assert.Equal(t, "/posts/delete", e[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), e[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccessLog)
	})
}

func TestPostHandlers_ErrorEnvelopesAndStructuredLogging(t *testing.T) {
	fakeRedis := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	seedPostL1(t, 5401, 1001)
	logBuf := capturePostTestLogger(t)
	secrets := defaultPostTestSecrets()

	routes := []struct {
		method string
		path   string
		body   []byte
	}{
		{method: http.MethodPost, path: "/posts/get", body: []byte(`{"post_ids":[5401]}`)},
		{method: http.MethodPost, path: "/posts/user/get", body: []byte(`{"user_id":1001}`)},
		{method: http.MethodPost, path: "/posts/set", body: []byte(`{"content":"hi","media_ids":[1],"visibility":0}`)},
		{method: http.MethodPut, path: "/posts/update", body: []byte(`{"post_id":5401,"content":"upd","visibility":0}`)},
		{method: http.MethodDelete, path: "/posts/delete", body: []byte(`{"post_id":5401}`)},
	}

	t.Run("401 missing or corrupt userID emits warn log with trace_id and zero secret leaks", func(t *testing.T) {
		for _, rt := range routes {
			logBuf.Reset()
			rMissing := buildPostLoggingRouter(nil, false, "trace-post-401-missing", "sess-post-unauth", secrets)
			w := performPostRequest(rMissing, rt.method, rt.path, rt.body, secrets)
			require.Equal(t, http.StatusUnauthorized, w.Code, "route=%s %s", rt.method, rt.path)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeUserIsNotIdentified, resp.Code)
			assert.Equal(t, "trace-post-401-missing", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertPostNoSecretLeaks(t, logs, w.Body.String(), secrets)
			assert.Contains(t, logs, `"level":"warn"`)
			assert.Contains(t, logs, `"trace_id":"trace-post-401-missing"`)
			assert.Contains(t, logs, `"error_code":"USER_NOT_IDENTIFIED"`)

			logBuf.Reset()
			rCorrupt := buildPostLoggingRouter(struct{}{}, true, "trace-post-401-corrupt", "sess-post-corrupt", secrets)
			wCorrupt := performPostRequest(rCorrupt, rt.method, rt.path, rt.body, secrets)
			require.Equal(t, http.StatusUnauthorized, wCorrupt.Code, "route=%s %s", rt.method, rt.path)

			var corruptResp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wCorrupt.Body.Bytes(), &corruptResp))
			assert.Equal(t, numan_error.CodeUnauthorized, corruptResp.Code)
			assert.Equal(t, "trace-post-401-corrupt", corruptResp.TraceID)
			assertPostNoSecretLeaks(t, logBuf.String(), wCorrupt.Body.String(), secrets)
			assert.Contains(t, logBuf.String(), `"error_code":"UNAUTHORIZED"`)
		}
	})

	t.Run("400 validation errors emit debug log with trace_id and user_id without leaks", func(t *testing.T) {
		router := buildPostLoggingRouter(int64(1001), true, "trace-post-400", "sess-post-400", secrets)
		cases := []struct {
			method string
			path   string
			body   []byte
		}{
			{method: http.MethodPost, path: "/posts/get", body: []byte(`{malformed`)},
			{method: http.MethodPost, path: "/posts/get", body: []byte(`{}`)},
			{method: http.MethodPost, path: "/posts/get", body: []byte(`{"post_ids":[0]}`)},
			{method: http.MethodPost, path: "/posts/user/get", body: []byte(`{malformed`)},
			{method: http.MethodPost, path: "/posts/user/get", body: []byte(`{"user_id":1001,"offset":-1}`)},
			{method: http.MethodPost, path: "/posts/user/get", body: []byte(`{"user_id":1001,"limit":101}`)},
			{method: http.MethodPost, path: "/posts/set", body: []byte(`{malformed`)},
			{method: http.MethodPost, path: "/posts/set", body: []byte(`{"content":"no media","visibility":0}`)},
			{method: http.MethodPost, path: "/posts/set", body: []byte(`{"content":"bad lang","media_ids":[1],"visibility":0,"lang_iso":"zz"}`)},
			{method: http.MethodPut, path: "/posts/update", body: []byte(`{malformed`)},
			{method: http.MethodPut, path: "/posts/update", body: []byte(`{"post_id":-1,"content":"bad","visibility":0}`)},
			{method: http.MethodDelete, path: "/posts/delete", body: []byte(`{malformed`)},
			{method: http.MethodDelete, path: "/posts/delete", body: []byte(`{"post_id":-1}`)},
		}

		for _, tc := range cases {
			logBuf.Reset()
			w := performPostRequest(router, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "route=%s %s body=%s", tc.method, tc.path, string(tc.body))

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-post-400", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertPostNoSecretLeaks(t, logs, w.Body.String(), secrets)
			entries := parsePostLogEntries(t, logs)
			var sawClientErr bool
			for _, e := range entries {
				if e["message"] == "http_client_error_response" {
					sawClientErr = true
					assert.Equal(t, "debug", e["level"])
					assert.Equal(t, "trace-post-400", e[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(1001), e[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeInvalidPayload, e[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusBadRequest), e[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawClientErr, "expected http_client_error_response log for %s %s", tc.method, tc.path)
		}
	})

	t.Run("403 Forbidden via TrustScoreMiddleware bans and non-owner update/delete emits warn log", func(t *testing.T) {
		ctx := context.Background()
		require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
			ID: 3001, Username: "hard_banned_user", Grade: variables.UserGradeUser, TrustScore: 0.0,
		}))
		require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
			ID: 3002, Username: "stegano_banned_user", Grade: variables.UserGradeUser, TrustScore: 0.90,
		}))
		require.NoError(t, redis.SteganoBanlist.SAdd(ctx, "global", fmt.Sprintf("%d", 3002)))

		forbiddenCases := []struct {
			name     string
			callerID int64
			method   string
			path     string
			body     []byte
			wantCode string
		}{
			{
				name:     "POST /posts/set hard ban TrustScore=0",
				callerID: 3001,
				method:   http.MethodPost,
				path:     "/posts/set",
				body:     []byte(`{"content":"blocked","media_ids":[1],"visibility":0}`),
				wantCode: numan_error.CodeUserBanned,
			},
			{
				name:     "POST /posts/set stegano ban",
				callerID: 3002,
				method:   http.MethodPost,
				path:     "/posts/set",
				body:     []byte(`{"content":"blocked","media_ids":[1],"visibility":0}`),
				wantCode: numan_error.CodeSteganoBanned,
			},
			{
				name:     "PUT /posts/update non-owner",
				callerID: 2002,
				method:   http.MethodPut,
				path:     "/posts/update",
				body:     []byte(`{"post_id":5401,"content":"hijack","visibility":0}`),
				wantCode: numan_error.CodeForbidden,
			},
			{
				name:     "DELETE /posts/delete non-owner",
				callerID: 2002,
				method:   http.MethodDelete,
				path:     "/posts/delete",
				body:     []byte(`{"post_id":5401}`),
				wantCode: numan_error.CodeForbidden,
			},
		}

		for _, tc := range forbiddenCases {
			logBuf.Reset()
			router := buildPostLoggingRouter(tc.callerID, true, "trace-post-403", "sess-post-403", secrets)
			w := performPostRequest(router, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusForbidden, w.Code, "%s body=%s", tc.name, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, tc.wantCode, resp.Code)
			assert.Equal(t, "trace-post-403", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertPostNoSecretLeaks(t, logs, w.Body.String(), secrets)
			entries := parsePostLogEntries(t, logs)
			var sawSecWarn bool
			for _, e := range entries {
				if e["message"] == "http_security_error_response" {
					sawSecWarn = true
					assert.Equal(t, "warn", e["level"])
					assert.Equal(t, "trace-post-403", e[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(tc.callerID), e[numan_log.LogKeyUserID])
					assert.Equal(t, tc.wantCode, e[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusForbidden), e[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawSecWarn, "expected http_security_error_response warn log for %s", tc.name)
		}
	})

	t.Run("404 Not Found on empty timeline and missing posts emits debug log without leaks", func(t *testing.T) {
		_, cleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)
		defer cleanup()

		router := buildPostLoggingRouter(int64(1001), true, "trace-post-404", "sess-post-404", secrets)
		notFoundCases := []struct {
			method string
			path   string
			body   []byte
		}{
			{method: http.MethodPost, path: "/posts/user/get", body: []byte(`{"user_id":999901}`)},
			{method: http.MethodPut, path: "/posts/update", body: []byte(`{"post_id":999902,"content":"missing","visibility":0}`)},
			{method: http.MethodDelete, path: "/posts/delete", body: []byte(`{"post_id":999903}`)},
		}

		for _, tc := range notFoundCases {
			logBuf.Reset()
			w := performPostRequest(router, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusNotFound, w.Code, "route=%s %s body=%s", tc.method, tc.path, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeNotFound, resp.Code)
			assert.Equal(t, "trace-post-404", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertPostNoSecretLeaks(t, logs, w.Body.String(), secrets)
			entries := parsePostLogEntries(t, logs)
			var sawNotFound bool
			for _, e := range entries {
				if e["message"] == "http_client_error_response" {
					sawNotFound = true
					assert.Equal(t, "debug", e["level"])
					assert.Equal(t, "trace-post-404", e[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(1001), e[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeNotFound, e[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusNotFound), e[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawNotFound, "expected http_client_error_response log for %s %s", tc.method, tc.path)
		}
	})

	t.Run("500 Database Error on L3 fallback sanitizes HTTP response and emits error log with trace_id and user_id", func(t *testing.T) {
		_, cleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New(secrets.DBInternal)
		}, nil)
		defer cleanup()

		// Seed a post with CommentCount=1 and no L1 PostComments ZSET so /posts/get hits comment L3 fallback
		nowMs := domain.NowMillis()
		require.NoError(t, object_cache_service.SetPostInObjectCache(context.Background(), post_models.PostPayload{
			ID: 5402, UserID: 1001, Content: "Post sans commentaires L1", Visibility: variables.PostVisibilityAll,
			CommentCount: 1, CreatedAt: nowMs, UpdatedAt: nowMs,
		}))

		router := buildPostLoggingRouter(int64(1001), true, "trace-post-500-db", "sess-post-500-db", secrets)
		dbErrorCases := []struct {
			method string
			path   string
			body   []byte
		}{
			{method: http.MethodPost, path: "/posts/get", body: []byte(`{"post_ids":[5402]}`)},
			{method: http.MethodPost, path: "/posts/user/get", body: []byte(`{"user_id":1001,"force":true}`)},
			{method: http.MethodPut, path: "/posts/update", body: []byte(`{"post_id":888802,"content":"db fail","visibility":0}`)},
			{method: http.MethodDelete, path: "/posts/delete", body: []byte(`{"post_id":888803}`)},
		}

		for _, tc := range dbErrorCases {
			logBuf.Reset()
			w := performPostRequest(router, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusInternalServerError, w.Code, "route=%s %s body=%s", tc.method, tc.path, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeDatabaseError, resp.Code)
			assert.Equal(t, "trace-post-500-db", resp.TraceID)
			assert.NotEmpty(t, resp.Error)
			assert.NotContains(t, w.Body.String(), secrets.DBInternal)
			assert.NotContains(t, w.Body.String(), "10.0.0.99")

			logs := logBuf.String()
			for _, hdrSecret := range []string{secrets.JWT, secrets.HMACSig, secrets.HMACSecret, secrets.Password, secrets.TOTPSecret, secrets.DeviceID} {
				assert.NotContains(t, logs, hdrSecret)
				assert.NotContains(t, w.Body.String(), hdrSecret)
			}

			entries := parsePostLogEntries(t, logs)
			var sawErrorLog, sawAccessErrorLog bool
			for _, e := range entries {
				if e["message"] == "http_error_response" {
					sawErrorLog = true
					assert.Equal(t, "error", e["level"])
					assert.Equal(t, "trace-post-500-db", e[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(1001), e[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeDatabaseError, e[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusInternalServerError), e[numan_log.LogKeyHTTPStatus])
				}
				if e["message"] == "http_request_completed" {
					sawAccessErrorLog = true
					assert.Equal(t, "error", e["level"])
					assert.Equal(t, float64(http.StatusInternalServerError), e[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawErrorLog, "expected http_error_response log for %s %s", tc.method, tc.path)
			assert.True(t, sawAccessErrorLog, "expected http_request_completed error log for %s %s", tc.method, tc.path)
		}
	})

	t.Run("500 Write-Behind EnqueueDB failure across set/update/delete emits error log without leaks", func(t *testing.T) {
		ctx := context.Background()
		now := domain.NowMillis()
		require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
			ID: 9603, OwnerID: 1001, StoragePath: "posts/9603.avif", Visibility: variables.MediaVisibilityPending, CreatedAt: now, UpdatedAt: now,
		}))

		fakeRedis.SetFailCmd("RPUSH", numan_error.New("sentinel redis rpush failure"))
		t.Cleanup(func() {
			fakeRedis.SetFailCmd("RPUSH", nil)
		})

		router := buildPostLoggingRouter(int64(1001), true, "trace-post-500-wb", "sess-post-500-wb", secrets)
		cases := []struct {
			method          string
			path            string
			body            []byte
			expectedService string
		}{
			{
				method: http.MethodPost,
				path:   "/posts/set",
				body:   []byte(`{"content":"wb fail","media_ids":[9603],"visibility":0}`),
			},
			{
				method:          http.MethodPut,
				path:            "/posts/update",
				body:            []byte(`{"post_id":5401,"content":"wb fail","visibility":0}`),
				expectedService: "post_update_enqueue_failed",
			},
			{
				method:          http.MethodDelete,
				path:            "/posts/delete",
				body:            []byte(`{"post_id":5401}`),
				expectedService: "post_delete_enqueue_failed",
			},
		}

		for _, tc := range cases {
			logBuf.Reset()
			w := performPostRequest(router, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusInternalServerError, w.Code, "route=%s %s body=%s", tc.method, tc.path, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInternalError, resp.Code)
			assert.Equal(t, "trace-post-500-wb", resp.TraceID)
			assert.NotEmpty(t, resp.Error)
			assert.NotContains(t, w.Body.String(), "sentinel redis rpush failure")

			logs := logBuf.String()
			assertPostNoSecretLeaks(t, logs, w.Body.String(), secrets)

			entries := parsePostLogEntries(t, logs)
			var sawHTTP500, sawServiceErr bool
			for _, e := range entries {
				if e["message"] == "http_error_response" {
					sawHTTP500 = true
					assert.Equal(t, "error", e["level"])
					assert.Equal(t, "trace-post-500-wb", e[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(1001), e[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeInternalError, e[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusInternalServerError), e[numan_log.LogKeyHTTPStatus])
				}
				if tc.expectedService != "" && e["message"] == tc.expectedService {
					sawServiceErr = true
					assert.Equal(t, "error", e["level"])
					assert.Equal(t, "trace-post-500-wb", e[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(1001), e[numan_log.LogKeyUserID])
					assert.Equal(t, numan_log.DepRedis, e[numan_log.LogKeyDependency])
				}
			}
			assert.True(t, sawHTTP500, "expected http_error_response log for %s %s", tc.method, tc.path)
			if tc.expectedService != "" {
				assert.True(t, sawServiceErr, "expected %s log for %s %s", tc.expectedService, tc.method, tc.path)
			}
		}
	})
}
