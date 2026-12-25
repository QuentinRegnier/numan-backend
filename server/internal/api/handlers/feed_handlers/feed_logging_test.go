package feed_handlers_test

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

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/feed_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/feed_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/algorithm_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type feedTestSecrets struct {
	JWT        string
	HMACSig    string
	HMACSecret string
	Password   string
	TOTP       string
	DeviceID   string
	DBInternal string
}

func defaultFeedTestSecrets() feedTestSecrets {
	return feedTestSecrets{
		JWT:        "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.sentinel_feed_jwt_payload.sentinel_sig",
		HMACSig:    "deadbeefcafebabe_sentinel_feed_hmac_signature_998877",
		HMACSecret: "sentinel_feed_hmac_shared_secret_do_not_log_123456",
		Password:   "sentinel_feed_password_hash_bcrypt_do_not_log",
		TOTP:       "sentinel_feed_totp_base32_secret_do_not_log",
		DeviceID:   "sentinel-feed-firebase-device-id-xyz-987654",
		DBInternal: "postgres://numan:sentinel_db_pass@10.0.0.99:5432/numan",
	}
}

type safeLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *safeLogBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *safeLogBuffer) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf.Reset()
}

func (s *safeLogBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func captureFeedTestLogger(t *testing.T) *safeLogBuffer {
	t.Helper()
	buf := &safeLogBuffer{}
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

func buildFeedLoggingRouter(userIDVal any, hasUser bool, traceID, sessionID string, secrets feedTestSecrets) *gin.Engine {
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
	r.POST("/feed/get", feed_handlers.GetFeedHandler)
	r.POST("/feed/get/force", feed_handlers.GetFeedHandler)
	return r
}

func performFeedRequest(r *gin.Engine, path string, body []byte, secrets feedTestSecrets) *httptest.ResponseRecorder {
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
	req.Header.Set("X-Password-Hash", secrets.Password)
	req.Header.Set("X-TOTP-Secret", secrets.TOTP)
	req.RemoteAddr = "198.51.100.42:54321"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func assertNoFeedSecretLeaks(t *testing.T, logs, respBody string, secrets feedTestSecrets) {
	t.Helper()
	for _, secret := range []string{
		secrets.JWT,
		secrets.HMACSig,
		secrets.HMACSecret,
		secrets.Password,
		secrets.TOTP,
		secrets.DeviceID,
		secrets.DBInternal,
	} {
		assert.NotContains(t, logs, secret, "structured logs must never leak secret %q", secret)
		assert.NotContains(t, respBody, secret, "HTTP response must never leak secret %q", secret)
	}
	for _, internalLeak := range []string{
		"strconv.ParseInt",
		"clé 'userID' introuvable",
		"invalid character",
		"PostgresDB",
		"sql:",
		"mongo:",
	} {
		assert.NotContains(t, respBody, internalLeak, "HTTP response must never leak internal detail %q", internalLeak)
	}
}

func parseJSONLogEntries(t *testing.T, raw string) []map[string]any {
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

func seedFeedLoggingFixtures(t *testing.T, callerID int64, withCommentsInL1 bool) {
	t.Helper()
	ctx := context.Background()
	nowMs := domain.NowMillis()

	userVec := make([]float32, variables.VectorDimTotal)
	userVec[0] = 1.0

	require.NoError(t, object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{
		ID:                   callerID,
		UserID:               callerID,
		DisplayAndContent:    user_settings_models.DisplayAndContentSettings{Language: variables.LangFR},
		TelemetryVector:      userVec,
		TelemetryTags:        []string{"golang"},
		TelemetryTimestamp:   nowMs,
		TelemetryLangWeights: map[int]float64{variables.LangFR: 1.0},
		CreatedAt:            nowMs,
		UpdatedAt:            nowMs,
	}))
	require.NoError(t, cache_service.SetTelemetryProfile(ctx, callerID, lite_models.TelemetryProfileLite{
		Vector:          userVec,
		TopTags:         []string{"golang"},
		ConfidenceScore: 0.75,
		TimestampMs:     nowMs,
		LangWeights:     map[int]float64{variables.LangFR: 1.0},
	}))
	require.NoError(t, redis.UserRepostsIndex.ZAdd(ctx, callerID, 0, variables.UserRepostsEmptyMarker))

	type contentVecPayload struct {
		Vector        []float32 `json:"v"`
		LSHHash       uint32    `json:"lsh"`
		AuthorID      int64     `json:"author_id"`
		PriorityLevel int       `json:"priority"`
	}

	require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
		ID:         1,
		Username:   "feed_author_1",
		Grade:      variables.UserGradeUser,
		TrustScore: 0.90,
	}))
	require.NoError(t, cache_service.UpdateRelationState(ctx, 1, callerID, variables.RelationStateFriend, nowMs))
	require.NoError(t, redis.HashtagLeaderboard.ZAdd(ctx, variables.HashtagLeaderboardSubKey(variables.LangFR), 100, "golang"))

	for i := int64(0); i < 55; i++ {
		pid := int64(70001) + i
		cid := int64(900001) + i
		post := post_models.PostPayload{
			ID:                pid,
			UserID:            1,
			Content:           "Feed logging fixture #golang",
			Hashtags:          []string{"golang"},
			Visibility:        variables.PostVisibilityAll,
			LikeCount:         15,
			CommentCount:      1,
			ViewCount:         120,
			Lang:              variables.LangFR,
			Vector:            userVec,
			VectorVersion:     2,
			TelemetryDwellSum: 42.5,
			TelemetryDwellSq:  180.0,
			TelemetryClicks:   7,
			CreatedAt:         nowMs - 3600000 - i*1000,
			UpdatedAt:         nowMs - 3600000 - i*1000,
		}
		cache_service.UpdatePostRecommendationScore(ctx, post)
		require.NoError(t, redis.ContentVectors.SetObject(ctx, pid, contentVecPayload{
			Vector:        userVec,
			LSHHash:       0,
			AuthorID:      1,
			PriorityLevel: 0,
		}))
		require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post))
		if withCommentsInL1 {
			require.NoError(t, object_cache_service.SetCommentInObjectCache(ctx, comment_models.CommentPayload{
				ID:        cid,
				PostID:    pid,
				UserID:    1,
				Content:   "Great post!",
				LikeCount: 2,
				CreatedAt: domain.NowTime().UTC().Format(time.RFC3339),
				UpdatedAt: domain.NowTime().UTC().Format(time.RFC3339),
			}))
			require.NoError(t, redis.PostComments.ZAdd(ctx, pid, float64(nowMs-3600000), strconv.FormatInt(cid, 10)))
		}
	}
	require.NoError(t, redis.FeedsMailbox.ZAdd(ctx, callerID, float64(nowMs-3600000), "70001:1"))
}

func TestFeedHandlers_NominalPathsAndStructuredLogging_NoSecretLeaks(t *testing.T) {
	_ = test.SetupTestRedis(t)
	t.Cleanup(algorithm_service.WaitPendingAsyncWarmups)

	const callerID = int64(91001)
	seedFeedLoggingFixtures(t, callerID, true)

	logBuf := captureFeedTestLogger(t)
	secrets := defaultFeedTestSecrets()

	for _, tc := range []struct {
		name      string
		reqPath   string
		routeTpl  string
		body      string
		traceID   string
		sessionID string
	}{
		{
			name:      "POST /feed/get/force nominal 200",
			reqPath:   "/feed/get/force",
			routeTpl:  "/feed/get/force",
			body:      `{"last_seen_index":0}`,
			traceID:   "trace-feed-force-200",
			sessionID: "sess-feed-force-200",
		},
		{
			name:      "POST /feed/get nominal 200",
			reqPath:   "/feed/get",
			routeTpl:  "/feed/get",
			body:      `{"last_seen_index":0,"force":false}`,
			traceID:   "trace-feed-get-200",
			sessionID: "sess-feed-get-200",
		},
		{
			name:      "POST /feed/get?force=true query alias nominal 200",
			reqPath:   "/feed/get?force=true",
			routeTpl:  "/feed/get",
			body:      `{"last_seen_index":0}`,
			traceID:   "trace-feed-query-force-200",
			sessionID: "sess-feed-query-force-200",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logBuf.Reset()
			router := buildFeedLoggingRouter(callerID, true, tc.traceID, tc.sessionID, secrets)
			w := performFeedRequest(router, tc.reqPath, []byte(tc.body), secrets)
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

			var out feed_models.GetFeedOutput
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
			require.NotEmpty(t, out.Posts)
			for _, item := range out.Posts {
				assert.Nil(t, item.Post.Data.Vector)
				assert.Zero(t, item.Post.Data.VectorVersion)
				assert.Zero(t, item.Post.Data.TelemetryDwellSum)
				assert.Zero(t, item.Post.Data.TelemetryDwellSq)
				assert.Zero(t, item.Post.Data.TelemetryClicks)
			}

			logs := logBuf.String()
			assertNoFeedSecretLeaks(t, logs, w.Body.String(), secrets)

			entries := parseJSONLogEntries(t, logs)
			var sawAccessLog bool
			for _, e := range entries {
				if e["message"] == "http_request_completed" {
					sawAccessLog = true
					assert.Equal(t, "info", e["level"])
					assert.Equal(t, tc.traceID, e[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(callerID), e[numan_log.LogKeyUserID])
					assert.Equal(t, tc.sessionID, e[numan_log.LogKeySessionID])
					assert.Equal(t, http.MethodPost, e[numan_log.LogKeyMethod])
					assert.Equal(t, tc.routeTpl, e[numan_log.LogKeyRoute])
					assert.Equal(t, float64(http.StatusOK), e[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawAccessLog, "expected http_request_completed log entry")
		})
	}
}

func TestFeedHandlers_ErrorPathsAndStructuredLogging_NoSecretLeaks(t *testing.T) {
	_ = test.SetupTestRedis(t)
	t.Cleanup(algorithm_service.WaitPendingAsyncWarmups)

	logBuf := captureFeedTestLogger(t)
	secrets := defaultFeedTestSecrets()

	t.Run("401 and 400 auth context errors emit structured logs without leaks", func(t *testing.T) {
		for _, path := range []string{"/feed/get", "/feed/get/force"} {
			// Missing userID -> 401 USER_NOT_IDENTIFIED
			logBuf.Reset()
			rMissing := buildFeedLoggingRouter(nil, false, "trace-feed-missing-uid", "sess-feed-unauth", secrets)
			wMissing := performFeedRequest(rMissing, path, []byte(`{"last_seen_index":0}`), secrets)
			require.Equal(t, http.StatusUnauthorized, wMissing.Code)
			var respMissing numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wMissing.Body.Bytes(), &respMissing))
			assert.Equal(t, numan_error.CodeUserIsNotIdentified, respMissing.Code)
			assert.Equal(t, "trace-feed-missing-uid", respMissing.TraceID)
			assertNoFeedSecretLeaks(t, logBuf.String(), wMissing.Body.String(), secrets)

			entries := parseJSONLogEntries(t, logBuf.String())
			var sawWarn bool
			for _, e := range entries {
				if e["message"] == "http_security_error_response" {
					sawWarn = true
					assert.Equal(t, "warn", e["level"])
					assert.Equal(t, "trace-feed-missing-uid", e[numan_log.LogKeyTraceID])
					assert.Equal(t, numan_error.CodeUserIsNotIdentified, e[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusUnauthorized), e[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawWarn, "expected http_security_error_response warn log on %s", path)

			// Corrupt userID type -> 401 UNAUTHORIZED
			logBuf.Reset()
			rCorrupt := buildFeedLoggingRouter(struct{}{}, true, "trace-feed-corrupt-uid", "sess-feed-corrupt", secrets)
			wCorrupt := performFeedRequest(rCorrupt, path, []byte(`{"last_seen_index":0}`), secrets)
			require.Equal(t, http.StatusUnauthorized, wCorrupt.Code)
			var respCorrupt numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wCorrupt.Body.Bytes(), &respCorrupt))
			assert.Equal(t, numan_error.CodeUnauthorized, respCorrupt.Code)
			assert.Equal(t, "trace-feed-corrupt-uid", respCorrupt.TraceID)
			assertNoFeedSecretLeaks(t, logBuf.String(), wCorrupt.Body.String(), secrets)

			// Invalid string userID -> 400 INVALID_PAYLOAD
			logBuf.Reset()
			rBadStr := buildFeedLoggingRouter("not-a-number", true, "trace-feed-badstr-uid", "sess-feed-badstr", secrets)
			wBadStr := performFeedRequest(rBadStr, path, []byte(`{"last_seen_index":0}`), secrets)
			require.Equal(t, http.StatusBadRequest, wBadStr.Code)
			var respBadStr numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wBadStr.Body.Bytes(), &respBadStr))
			assert.Equal(t, numan_error.CodeInvalidPayload, respBadStr.Code)
			assert.Equal(t, "trace-feed-badstr-uid", respBadStr.TraceID)
			assertNoFeedSecretLeaks(t, logBuf.String(), wBadStr.Body.String(), secrets)
		}
	})

	t.Run("400 validation errors emit debug log with trace_id and user_id", func(t *testing.T) {
		const callerID = int64(91002)
		router := buildFeedLoggingRouter(callerID, true, "trace-feed-val-400", "sess-feed-val", secrets)

		for _, tc := range []struct {
			path string
			body []byte
		}{
			{path: "/feed/get", body: []byte(`{malformed`)},
			{path: "/feed/get/force", body: []byte(`{malformed`)},
			{path: "/feed/get", body: []byte(`{"last_seen_index":-1}`)},
			{path: "/feed/get/force", body: []byte(`{"last_seen_index":-5}`)},
		} {
			logBuf.Reset()
			w := performFeedRequest(router, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-feed-val-400", resp.TraceID)
			assertNoFeedSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)

			entries := parseJSONLogEntries(t, logBuf.String())
			var sawDebug bool
			for _, e := range entries {
				if e["message"] == "http_client_error_response" {
					sawDebug = true
					assert.Equal(t, "debug", e["level"])
					assert.Equal(t, "trace-feed-val-400", e[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(callerID), e[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeInvalidPayload, e[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusBadRequest), e[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawDebug, "expected http_client_error_response debug log on %s", tc.path)
		}

		// Non-positive callerID (0) -> 400 INVALID_PAYLOAD
		logBuf.Reset()
		rZero := buildFeedLoggingRouter(int64(0), true, "trace-feed-zero-uid", "sess-feed-zero", secrets)
		wZero := performFeedRequest(rZero, "/feed/get", []byte(`{"last_seen_index":0}`), secrets)
		require.Equal(t, http.StatusBadRequest, wZero.Code)
		var respZero numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wZero.Body.Bytes(), &respZero))
		assert.Equal(t, numan_error.CodeInvalidPayload, respZero.Code)
		assert.Equal(t, "trace-feed-zero-uid", respZero.TraceID)
		assertNoFeedSecretLeaks(t, logBuf.String(), wZero.Body.String(), secrets)
	})

	t.Run("404 missing telemetry and empty feed emit structured logs without leaks", func(t *testing.T) {
		// 1. Missing telemetry profile -> 404 TELEMETRY_SYNC_REQUIRED
		const noTelCaller = int64(91003)
		for _, path := range []string{"/feed/get", "/feed/get/force"} {
			logBuf.Reset()
			router := buildFeedLoggingRouter(noTelCaller, true, "trace-feed-notel-404", "sess-feed-notel", secrets)
			w := performFeedRequest(router, path, []byte(`{"last_seen_index":0}`), secrets)
			require.Equal(t, http.StatusNotFound, w.Code)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeTelemetrySyncRequired, resp.Code)
			assert.Equal(t, "trace-feed-notel-404", resp.TraceID)
			assertNoFeedSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)

			entries := parseJSONLogEntries(t, logBuf.String())
			var sawClientErr bool
			for _, e := range entries {
				if e["message"] == "http_client_error_response" {
					sawClientErr = true
					assert.Equal(t, "debug", e["level"])
					assert.Equal(t, "trace-feed-notel-404", e[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(noTelCaller), e[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeTelemetrySyncRequired, e[numan_log.LogKeyErrorCode])
				}
			}
			assert.True(t, sawClientErr)
		}

		// 2. Telemetry profile present, empty feed ZSETs -> 404 RESOURCE_NOT_FOUND
		_ = test.SetupTestRedis(t)
		const emptyFeedCaller = int64(91004)
		userVec := make([]float32, variables.VectorDimTotal)
		userVec[0] = 1.0
		require.NoError(t, cache_service.SetTelemetryProfile(context.Background(), emptyFeedCaller, lite_models.TelemetryProfileLite{
			Vector:          userVec,
			TopTags:         []string{"golang"},
			ConfidenceScore: 0.75,
			TimestampMs:     domain.NowMillis(),
			LangWeights:     map[int]float64{variables.LangFR: 1.0},
		}))

		logBuf.Reset()
		rEmpty := buildFeedLoggingRouter(emptyFeedCaller, true, "trace-feed-empty-404", "sess-feed-empty", secrets)
		wEmpty := performFeedRequest(rEmpty, "/feed/get/force", []byte(`{"last_seen_index":0}`), secrets)
		require.Equal(t, http.StatusNotFound, wEmpty.Code)
		var respEmpty numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wEmpty.Body.Bytes(), &respEmpty))
		assert.Equal(t, numan_error.CodeNotFound, respEmpty.Code)
		assert.Equal(t, "trace-feed-empty-404", respEmpty.TraceID)
		assertNoFeedSecretLeaks(t, logBuf.String(), wEmpty.Body.String(), secrets)
	})

	t.Run("500 downstream database failure emits error log with trace_id and user_id without leaks", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		origDB := infradb.PostgresDB
		origReadDB := infradb.PostgresReadDB
		infradb.PostgresDB = nil
		infradb.PostgresReadDB = nil
		t.Cleanup(func() {
			infradb.PostgresDB = origDB
			infradb.PostgresReadDB = origReadDB
		})

		const callerID = int64(91005)
		// Seed posts with CommentCount=1 but no L1 PostComments ZSET so GetPosts triggers comment fallback to uninitialized Postgres.
		seedFeedLoggingFixtures(t, callerID, false)

		logBuf.Reset()
		router := buildFeedLoggingRouter(callerID, true, "trace-feed-db-500", "sess-feed-500", secrets)
		w := performFeedRequest(router, "/feed/get/force", []byte(`{"last_seen_index":0}`), secrets)
		require.Equal(t, http.StatusInternalServerError, w.Code, "body=%s", w.Body.String())

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeDatabaseError, resp.Code)
		assert.Equal(t, "trace-feed-db-500", resp.TraceID)
		assert.NotEmpty(t, resp.Error)

		logs := logBuf.String()
		assertNoFeedSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseJSONLogEntries(t, logs)
		var sawErrorLog, sawAccessErrorLog bool
		for _, e := range entries {
			if e["message"] == "http_error_response" {
				sawErrorLog = true
				assert.Equal(t, "error", e["level"])
				assert.Equal(t, "trace-feed-db-500", e[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), e[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeDatabaseError, e[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusInternalServerError), e[numan_log.LogKeyHTTPStatus])
			}
			if e["message"] == "http_request_completed" {
				sawAccessErrorLog = true
				assert.Equal(t, "error", e["level"])
				assert.Equal(t, float64(http.StatusInternalServerError), e[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawErrorLog, "expected http_error_response error log")
		assert.True(t, sawAccessErrorLog, "expected http_request_completed error log")
	})

	t.Run("Redis unavailable emits warn dependency log and sanitized response without secret leaks", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		restoreRedis := test.DisableTestRedis(t)
		defer restoreRedis()

		const callerID = int64(91006)
		logBuf.Reset()
		router := buildFeedLoggingRouter(callerID, true, "trace-feed-redis-down", "sess-feed-redis-down", secrets)
		w := performFeedRequest(router, "/feed/get", []byte(`{"last_seen_index":0}`), secrets)
		require.Equal(t, http.StatusNotFound, w.Code)

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeTelemetrySyncRequired, resp.Code)
		assert.Equal(t, "trace-feed-redis-down", resp.TraceID)

		// Allow detached warmup-schedule goroutine to emit its warn log before restoring Redis.
		time.Sleep(25 * time.Millisecond)

		logs := logBuf.String()
		assertNoFeedSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseJSONLogEntries(t, logs)
		var sawFriendsWarn bool
		for _, e := range entries {
			if e["message"] == "feed_friends_l1_read_failed" {
				sawFriendsWarn = true
				assert.Equal(t, "warn", e["level"])
				assert.Equal(t, numan_log.DepRedis, e[numan_log.LogKeyDependency])
				assert.Equal(t, "trace-feed-redis-down", e[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), e[numan_log.LogKeyUserID])
			}
		}
		assert.True(t, sawFriendsWarn, "expected feed_friends_l1_read_failed warn log when Redis is down")
	})
}
