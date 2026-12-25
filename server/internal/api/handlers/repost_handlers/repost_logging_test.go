package repost_handlers_test

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/repost_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/repost_models"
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

type repostTestSecrets struct {
	JWT        string
	HMACSig    string
	XSecret    string
	Password   string
	TOTP       string
	DeviceID   string
	DBInternal string
}

func defaultRepostTestSecrets() repostTestSecrets {
	return repostTestSecrets{
		JWT:        "eyJhbGciOiJIUzI1NiJ9.SENTINEL_REPOST_JWT_TOKEN.sig",
		HMACSig:    "SENTINEL_REPOST_HMAC_SIG_99887766",
		XSecret:    "SENTINEL_REPOST_RATCHET_X_SECRET_XYZ",
		Password:   "SENTINEL_REPOST_PASSWORD_BCRYPT_HASH",
		TOTP:       "SENTINEL_REPOST_TOTP_BASE32_SECRET",
		DeviceID:   "SENTINEL_REPOST_FIREBASE_DEVICE_ID_001",
		DBInternal: "pq: password=SENTINEL_REPOST_DB_PASS host=10.0.0.99",
	}
}

func captureRepostTestLogger(t *testing.T) *bytes.Buffer {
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

func buildRepostLoggingRouter(userIDVal any, hasUser bool, traceID string, secrets repostTestSecrets) *gin.Engine {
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
		ctx = numan_log.WithSessionID(ctx, "sess-repost-test")
		c.Set("firebaseInstallationID", secrets.DeviceID)
		c.Set("hmac_secret", secrets.XSecret)
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	})
	r.POST("/repost/set", repost_handlers.CreateRepostHandler)
	r.POST("/repost/delete", repost_handlers.DeleteRepostHandler)
	r.POST("/repost/user/get", repost_handlers.GetUserRepostsHandler)
	return r
}

func performRepostRequest(r *gin.Engine, path string, body []byte, secrets repostTestSecrets) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+secrets.JWT)
	req.Header.Set("X-Signature", secrets.HMACSig)
	req.Header.Set("X-Secret", secrets.XSecret)
	req.Header.Set("X-Device-ID", secrets.DeviceID)
	req.Header.Set("X-Password-Hash", secrets.Password)
	req.Header.Set("X-TOTP-Secret", secrets.TOTP)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func assertRepostNoSecretLeaks(t *testing.T, logs, respBody string, secrets repostTestSecrets) {
	t.Helper()
	for _, secret := range []string{
		secrets.JWT,
		secrets.HMACSig,
		secrets.XSecret,
		secrets.Password,
		secrets.TOTP,
		secrets.DeviceID,
	} {
		assert.NotContains(t, logs, secret, "structured logs must never leak secret %q", secret)
		assert.NotContains(t, respBody, secret, "HTTP response must never leak secret %q", secret)
	}
	for _, internal := range []string{
		secrets.DBInternal,
		"pq:",
		"sql:",
		"mongo:",
		"strconv.ParseInt",
		"invalid character",
		"PostgresDB",
	} {
		assert.NotContains(t, respBody, internal, "HTTP response must never leak internal detail %q", internal)
	}
}

func parseJSONLogLines(t *testing.T, raw string) []map[string]any {
	t.Helper()
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	lines := strings.Split(trimmed, "\n")
	entries := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry), "invalid json log line: %s", line)
		entries = append(entries, entry)
	}
	return entries
}

func TestRepostHandlers_NominalWriteBehindAndStructuredLogging(t *testing.T) {
	srv := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	logBuf := captureRepostTestLogger(t)
	secrets := defaultRepostTestSecrets()

	const (
		authorID   int64 = 1101
		reposter1  int64 = 2102
		reposter2  int64 = 2103
		rootPostID int64 = 5501
	)
	seedRepostFixtures(t, rootPostID, authorID, reposter1)
	require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(context.Background(), lite_models.UserLiteRequest{
		ID: reposter2, Username: "reposter_2", Grade: variables.UserGradeUser, TrustScore: 0.90,
	}))

	// 1. POST /repost/set -> 201 Created + L1 update + Write-Behind ADD event + structured logs
	logBuf.Reset()
	r1 := buildRepostLoggingRouter(reposter1, true, "trace-repost-set-201", secrets)
	wCreate := performRepostRequest(r1, "/repost/set", []byte(`{"post_id":5501}`), secrets)
	require.Equal(t, http.StatusCreated, wCreate.Code, "body=%s", wCreate.Body.String())

	var createOut repost_models.CreateRepostOutput
	require.NoError(t, json.Unmarshal(wCreate.Body.Bytes(), &createOut))
	assert.Greater(t, createOut.RepostID, int64(0))
	assert.Equal(t, rootPostID, createOut.OriginalPostID)
	assert.Greater(t, createOut.CreatedAt, int64(0))
	assert.True(t, cache_service.HasUserReposted(context.Background(), rootPostID, reposter1))

	postAfterCreate, err := object_cache_service.GetPostFromObjectCache(context.Background(), rootPostID)
	require.NoError(t, err)
	assert.Equal(t, 1, postAfterCreate.RepostCount)

	eventsAfterCreate := test.ReadWriteBehindEvents(t, srv)
	require.Len(t, eventsAfterCreate, 1)
	assert.Equal(t, redis.EntityRepost, eventsAfterCreate[0].Type)
	assert.Equal(t, redis.ActionCreate, eventsAfterCreate[0].Action)
	assert.Equal(t, createOut.RepostID, eventsAfterCreate[0].ID)
	assert.Equal(t, redis.TargetAll, eventsAfterCreate[0].Targets)

	assertRepostNoSecretLeaks(t, logBuf.String(), wCreate.Body.String(), secrets)
	createLogs := parseJSONLogLines(t, logBuf.String())
	var sawRepostCreated, sawSetCompleted bool
	for _, entry := range createLogs {
		assert.Equal(t, "trace-repost-set-201", entry[numan_log.LogKeyTraceID])
		assert.Equal(t, float64(reposter1), entry[numan_log.LogKeyUserID])
		if entry["message"] == "repost_created" {
			sawRepostCreated = true
			assert.Equal(t, "info", entry["level"])
			assert.Equal(t, float64(rootPostID), entry[numan_log.LogKeyPostID])
		}
		if entry["message"] == "http_request_completed" {
			sawSetCompleted = true
			assert.Equal(t, "info", entry["level"])
			assert.Equal(t, float64(http.StatusCreated), entry[numan_log.LogKeyHTTPStatus])
			assert.Equal(t, "/repost/set", entry[numan_log.LogKeyRoute])
		}
	}
	assert.True(t, sawRepostCreated)
	assert.True(t, sawSetCompleted)

	// 2. Anti-chain check: reposting createOut.RepostID resolves to rootPostID and enqueues a 2nd ADD event
	logBuf.Reset()
	r2 := buildRepostLoggingRouter(reposter2, true, "trace-repost-antichain", secrets)
	chainBody, err := json.Marshal(repost_models.CreateRepostInput{PostID: createOut.RepostID})
	require.NoError(t, err)
	wChain := performRepostRequest(r2, "/repost/set", chainBody, secrets)
	require.Equal(t, http.StatusCreated, wChain.Code)

	var chainOut repost_models.CreateRepostOutput
	require.NoError(t, json.Unmarshal(wChain.Body.Bytes(), &chainOut))
	assert.Equal(t, rootPostID, chainOut.OriginalPostID)
	assert.NotEqual(t, createOut.RepostID, chainOut.RepostID)
	eventsAfterChain := test.ReadWriteBehindEvents(t, srv)
	require.Len(t, eventsAfterChain, 2)
	assert.Equal(t, redis.ActionCreate, eventsAfterChain[1].Action)
	assertRepostNoSecretLeaks(t, logBuf.String(), wChain.Body.String(), secrets)

	// 3. POST /repost/user/get -> 200 OK + structured logs
	logBuf.Reset()
	wGet := performRepostRequest(r1, "/repost/user/get", []byte(`{"user_id":2102,"limit":10,"offset":0}`), secrets)
	require.Equal(t, http.StatusOK, wGet.Code, "body=%s", wGet.Body.String())

	var getOut repost_models.GetUserRepostsOutput
	require.NoError(t, json.Unmarshal(wGet.Body.Bytes(), &getOut))
	require.Len(t, getOut.Items, 1)
	assert.Equal(t, createOut.RepostID, getOut.Items[0].RepostID)
	assert.Equal(t, rootPostID, getOut.Items[0].OriginalPostID)

	assertRepostNoSecretLeaks(t, logBuf.String(), wGet.Body.String(), secrets)
	getLogs := parseJSONLogLines(t, logBuf.String())
	require.NotEmpty(t, getLogs)
	var sawGetCompleted bool
	for _, entry := range getLogs {
		if entry["message"] == "http_request_completed" {
			sawGetCompleted = true
			assert.Equal(t, "trace-repost-set-201", entry[numan_log.LogKeyTraceID])
			assert.Equal(t, float64(reposter1), entry[numan_log.LogKeyUserID])
			assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			assert.Equal(t, "/repost/user/get", entry[numan_log.LogKeyRoute])
		}
	}
	assert.True(t, sawGetCompleted)

	// 4. POST /repost/delete -> 200 OK + Write-Behind DEL event + idempotent repeat emits no extra event
	logBuf.Reset()
	wDel := performRepostRequest(r1, "/repost/delete", []byte(`{"post_id":5501}`), secrets)
	require.Equal(t, http.StatusOK, wDel.Code, "body=%s", wDel.Body.String())
	assert.False(t, cache_service.HasUserReposted(context.Background(), rootPostID, reposter1))

	eventsAfterDel := test.ReadWriteBehindEvents(t, srv)
	require.Len(t, eventsAfterDel, 3)
	assert.Equal(t, redis.EntityRepost, eventsAfterDel[2].Type)
	assert.Equal(t, redis.ActionDelete, eventsAfterDel[2].Action)
	assert.Equal(t, redis.TargetAll, eventsAfterDel[2].Targets)

	// Idempotent repeat delete must succeed and NOT enqueue another Write-Behind event
	wDelRepeat := performRepostRequest(r1, "/repost/delete", []byte(`{"post_id":5501}`), secrets)
	require.Equal(t, http.StatusOK, wDelRepeat.Code)
	assert.Len(t, test.ReadWriteBehindEvents(t, srv), 3)

	assertRepostNoSecretLeaks(t, logBuf.String(), wDel.Body.String()+wDelRepeat.Body.String(), secrets)
	delLogs := parseJSONLogLines(t, logBuf.String())
	var sawRepostDeleted, sawDelCompleted bool
	for _, entry := range delLogs {
		if entry["message"] == "repost_deleted" {
			sawRepostDeleted = true
			assert.Equal(t, "info", entry["level"])
			assert.Equal(t, "trace-repost-set-201", entry[numan_log.LogKeyTraceID])
			assert.Equal(t, float64(reposter1), entry[numan_log.LogKeyUserID])
		}
		if entry["message"] == "http_request_completed" {
			sawDelCompleted = true
			assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			assert.Equal(t, "/repost/delete", entry[numan_log.LogKeyRoute])
		}
	}
	assert.True(t, sawRepostDeleted)
	assert.True(t, sawDelCompleted)
}

func TestRepostHandlers_ErrorPathsLoggingAndZeroSecretLeaks(t *testing.T) {
	srv := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	logBuf := captureRepostTestLogger(t)
	secrets := defaultRepostTestSecrets()

	const (
		authorPublicID  int64 = 1201
		authorBlockedID int64 = 1202
		callerID        int64 = 2202
		publicPostID    int64 = 5601
		privatePostID   int64 = 5602
		deletedPostID   int64 = 5603
		blockedPostID   int64 = 5604
	)
	nowMs := domain.NowMillis()
	ctx := context.Background()

	seedRepostFixtures(t, publicPostID, authorPublicID, callerID)
	require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
		ID: authorBlockedID, Username: "blocked_author", Grade: variables.UserGradeUser, TrustScore: 0.90,
	}))
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID: privatePostID, UserID: authorPublicID, Content: "Private post", Visibility: variables.PostVisibilityFriend, CreatedAt: nowMs, UpdatedAt: nowMs,
	}))
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID: deletedPostID, UserID: authorPublicID, Content: "Deleted post", Visibility: variables.PostVisibilityDeleted, CreatedAt: nowMs, UpdatedAt: nowMs,
	}))
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID: blockedPostID, UserID: authorBlockedID, Content: "Blocked author post", Visibility: variables.PostVisibilityAll, CreatedAt: nowMs, UpdatedAt: nowMs,
	}))
	require.NoError(t, cache_service.UpdateRelationState(ctx, authorBlockedID, callerID, variables.RelationStateBlocked, nowMs))

	t.Run("400 Bad Request validation and malformed JSON across all 3 routes", func(t *testing.T) {
		cases := []struct {
			path    string
			body    []byte
			userVal any
		}{
			{path: "/repost/set", body: []byte(`{bad-json`), userVal: callerID},
			{path: "/repost/set", body: []byte(`{"post_id":-1}`), userVal: callerID},
			{path: "/repost/delete", body: []byte(`{bad-json`), userVal: callerID},
			{path: "/repost/delete", body: []byte(`{"post_id":-5}`), userVal: callerID},
			{path: "/repost/user/get", body: []byte(`{bad-json`), userVal: callerID},
			{path: "/repost/user/get", body: []byte(`{"user_id":2202,"limit":101}`), userVal: callerID},
			{path: "/repost/user/get", body: []byte(`{"user_id":2202,"offset":-1}`), userVal: callerID},
			{path: "/repost/set", body: []byte(`{"post_id":5601}`), userVal: "not-an-int"},
		}

		for _, tc := range cases {
			logBuf.Reset()
			r := buildRepostLoggingRouter(tc.userVal, true, "trace-repost-400", secrets)
			w := performRepostRequest(r, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "path=%s body=%s", tc.path, string(tc.body))

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-repost-400", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			assertRepostNoSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
			entries := parseJSONLogLines(t, logBuf.String())
			var sawErrLog bool
			for _, entry := range entries {
				if entry["message"] == "http_client_error_response" {
					sawErrLog = true
					assert.Equal(t, "trace-repost-400", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, numan_error.CodeInvalidPayload, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusBadRequest), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawErrLog, "expected http_client_error_response log for %s", tc.path)
		}
	})

	t.Run("401 Unauthorized missing or corrupt userID across all 3 routes", func(t *testing.T) {
		for _, path := range []string{"/repost/set", "/repost/delete", "/repost/user/get"} {
			// Missing userID
			logBuf.Reset()
			rMissing := buildRepostLoggingRouter(nil, false, "trace-repost-401-missing", secrets)
			wMissing := performRepostRequest(rMissing, path, []byte(`{"post_id":5601,"user_id":2202}`), secrets)
			require.Equal(t, http.StatusUnauthorized, wMissing.Code)

			var respMissing numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wMissing.Body.Bytes(), &respMissing))
			assert.Equal(t, numan_error.CodeUserIsNotIdentified, respMissing.Code)
			assert.Equal(t, "trace-repost-401-missing", respMissing.TraceID)
			assertRepostNoSecretLeaks(t, logBuf.String(), wMissing.Body.String(), secrets)

			var sawSecWarn bool
			for _, entry := range parseJSONLogLines(t, logBuf.String()) {
				if entry["message"] == "http_security_error_response" {
					sawSecWarn = true
					assert.Equal(t, "warn", entry["level"])
					assert.Equal(t, "trace-repost-401-missing", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, numan_error.CodeUserIsNotIdentified, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusUnauthorized), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawSecWarn)

			// Corrupt userID type
			logBuf.Reset()
			rCorrupt := buildRepostLoggingRouter(struct{}{}, true, "trace-repost-401-corrupt", secrets)
			wCorrupt := performRepostRequest(rCorrupt, path, []byte(`{"post_id":5601,"user_id":2202}`), secrets)
			require.Equal(t, http.StatusUnauthorized, wCorrupt.Code)

			var respCorrupt numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wCorrupt.Body.Bytes(), &respCorrupt))
			assert.Equal(t, numan_error.CodeUnauthorized, respCorrupt.Code)
			assert.Equal(t, "trace-repost-401-corrupt", respCorrupt.TraceID)
			assertRepostNoSecretLeaks(t, logBuf.String(), wCorrupt.Body.String(), secrets)
		}
	})

	t.Run("403 Forbidden on private post", func(t *testing.T) {
		logBuf.Reset()
		r := buildRepostLoggingRouter(callerID, true, "trace-repost-403", secrets)
		w := performRepostRequest(r, "/repost/set", []byte(`{"post_id":5602}`), secrets)
		require.Equal(t, http.StatusForbidden, w.Code)

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeForbidden, resp.Code)
		assert.Equal(t, "trace-repost-403", resp.TraceID)
		assertRepostNoSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)

		var sawWarn bool
		for _, entry := range parseJSONLogLines(t, logBuf.String()) {
			if entry["message"] == "http_security_error_response" {
				sawWarn = true
				assert.Equal(t, "warn", entry["level"])
				assert.Equal(t, "trace-repost-403", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeForbidden, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusForbidden), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawWarn)
	})

	t.Run("404 Not Found on deleted, missing, and blocked-author posts", func(t *testing.T) {
		r := buildRepostLoggingRouter(callerID, true, "trace-repost-404", secrets)
		for _, body := range [][]byte{
			[]byte(`{"post_id":5603}`),
			[]byte(`{"post_id":999999}`),
			[]byte(`{"post_id":5604}`),
		} {
			logBuf.Reset()
			w := performRepostRequest(r, "/repost/set", body, secrets)
			require.Equal(t, http.StatusNotFound, w.Code, "body=%s", string(body))

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeNotFound, resp.Code)
			assert.Equal(t, "trace-repost-404", resp.TraceID)
			assertRepostNoSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)

			var saw404Log bool
			for _, entry := range parseJSONLogLines(t, logBuf.String()) {
				if entry["message"] == "http_client_error_response" {
					saw404Log = true
					assert.Equal(t, "trace-repost-404", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeNotFound, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusNotFound), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, saw404Log)
		}
	})

	t.Run("409 Conflict on duplicate repost", func(t *testing.T) {
		r := buildRepostLoggingRouter(callerID, true, "trace-repost-409", secrets)
		wFirst := performRepostRequest(r, "/repost/set", []byte(`{"post_id":5601}`), secrets)
		require.Equal(t, http.StatusCreated, wFirst.Code)

		logBuf.Reset()
		wDup := performRepostRequest(r, "/repost/set", []byte(`{"post_id":5601}`), secrets)
		require.Equal(t, http.StatusConflict, wDup.Code)

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wDup.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeAlreadyReposted, resp.Code)
		assert.Equal(t, "trace-repost-409", resp.TraceID)
		assertRepostNoSecretLeaks(t, logBuf.String(), wDup.Body.String(), secrets)

		var saw409Log bool
		for _, entry := range parseJSONLogLines(t, logBuf.String()) {
			if entry["message"] == "http_client_error_response" {
				saw409Log = true
				assert.Equal(t, "trace-repost-409", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeAlreadyReposted, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusConflict), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, saw409Log)
	})

	t.Run("500 Internal Server Error on Write-Behind RPUSH failure and L3 DB failure", func(t *testing.T) {
		// 1. DeleteRepost Write-Behind failure -> 500 INTERNAL_SERVER_ERROR
		// (callerID already reposted 5601 in the 409 test above)
		srv.SetFailCmd("RPUSH", numan_error.New(secrets.DBInternal))
		logBuf.Reset()
		rDel500 := buildRepostLoggingRouter(callerID, true, "trace-repost-del-500", secrets)
		wDel500 := performRepostRequest(rDel500, "/repost/delete", []byte(`{"post_id":5601}`), secrets)
		srv.SetFailCmd("RPUSH", nil)
		require.Equal(t, http.StatusInternalServerError, wDel500.Code)

		var respDel500 numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wDel500.Body.Bytes(), &respDel500))
		assert.Equal(t, numan_error.CodeInternalError, respDel500.Code)
		assert.Equal(t, "trace-repost-del-500", respDel500.TraceID)
		assertRepostNoSecretLeaks(t, logBuf.String(), wDel500.Body.String(), secrets)

		var sawDelErr bool
		for _, entry := range parseJSONLogLines(t, logBuf.String()) {
			if entry["message"] == "http_error_response" {
				sawDelErr = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-repost-del-500", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeInternalError, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawDelErr)

		// 2. CreateRepost Write-Behind failure -> 500 INTERNAL_SERVER_ERROR + L1 rollback
		srv.SetFailCmd("RPUSH", numan_error.New(secrets.DBInternal))
		logBuf.Reset()
		rSet500 := buildRepostLoggingRouter(int64(2299), true, "trace-repost-set-500", secrets)
		wSet500 := performRepostRequest(rSet500, "/repost/set", []byte(`{"post_id":5601}`), secrets)
		srv.SetFailCmd("RPUSH", nil)
		require.Equal(t, http.StatusInternalServerError, wSet500.Code)
		assert.False(t, cache_service.HasUserReposted(ctx, publicPostID, 2299))

		var respSet500 numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wSet500.Body.Bytes(), &respSet500))
		assert.Equal(t, numan_error.CodeInternalError, respSet500.Code)
		assert.Equal(t, "trace-repost-set-500", respSet500.TraceID)
		assertRepostNoSecretLeaks(t, logBuf.String(), wSet500.Body.String(), secrets)

		var sawSetErr bool
		for _, entry := range parseJSONLogLines(t, logBuf.String()) {
			if entry["message"] == "http_error_response" {
				sawSetErr = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-repost-set-500", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(2299), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeInternalError, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawSetErr)

		// 3. GetUserReposts L3 PostgreSQL failure -> 500 DATABASE_ERROR (sanitized response)
		_, cleanupDB := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New(secrets.DBInternal)
		}, nil)
		defer cleanupDB()

		logBuf.Reset()
		rGet500 := buildRepostLoggingRouter(callerID, true, "trace-repost-get-500", secrets)
		wGet500 := performRepostRequest(rGet500, "/repost/user/get", []byte(`{"user_id":2202,"force":true}`), secrets)
		require.Equal(t, http.StatusInternalServerError, wGet500.Code)

		var respGet500 numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wGet500.Body.Bytes(), &respGet500))
		assert.Equal(t, numan_error.CodeDatabaseError, respGet500.Code)
		assert.Equal(t, "trace-repost-get-500", respGet500.TraceID)
		assert.NotEmpty(t, respGet500.Error)
		assertRepostNoSecretLeaks(t, logBuf.String(), wGet500.Body.String(), secrets)

		var sawGetErr bool
		for _, entry := range parseJSONLogLines(t, logBuf.String()) {
			if entry["message"] == "http_error_response" {
				sawGetErr = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-repost-get-500", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeDatabaseError, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawGetErr)
	})
}
