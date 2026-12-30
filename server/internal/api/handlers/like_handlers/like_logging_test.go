package like_handlers_test

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/like_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/like_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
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

type likeTestSecrets struct {
	JWT        string
	HMACSig    string
	XSecret    string
	Password   string
	TOTP       string
	DeviceID   string
	DBInternal string
}

func defaultLikeTestSecrets() likeTestSecrets {
	return likeTestSecrets{
		JWT:        "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.SENTINEL_LIKE_JWT_PAYLOAD.sentinel_sig",
		HMACSig:    "deadbeef_SENTINEL_LIKE_HMAC_SIG_998877",
		XSecret:    "SENTINEL_LIKE_X_SECRET_RATCHET_XYZ_123",
		Password:   "SENTINEL_LIKE_PASSWORD_BCRYPT_HASH",
		TOTP:       "SENTINEL_LIKE_TOTP_BASE32_SECRET",
		DeviceID:   "SENTINEL_LIKE_FIREBASE_DEVICE_ID_001",
		DBInternal: "pq: password=SENTINEL_LIKE_DB_PASS host=10.0.0.99 sslmode=disable",
	}
}

func captureLikeTestLogger(t *testing.T) *bytes.Buffer {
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

func buildLikeLoggingRouter(userIDVal any, hasUser bool, traceID string, secrets likeTestSecrets) *gin.Engine {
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
		c.Set("hmac_secret", secrets.XSecret)
		c.Next()
	})
	r.POST("/like/post/set", like_handlers.LikePostHandler)
	r.POST("/like/post/get", like_handlers.GetPostLikesHandler)
	r.POST("/like/comment/set", like_handlers.LikeCommentHandler)
	return r
}

func performLikeRequest(r *gin.Engine, path string, body []byte, secrets likeTestSecrets) *httptest.ResponseRecorder {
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

func assertLikeNoSecretLeaks(t *testing.T, logs string, respBody string, secrets likeTestSecrets) {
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
	for _, internalLeak := range []string{
		secrets.DBInternal,
		"SENTINEL_LIKE_DB_PASS",
		"pq:",
		"sql:",
		"mongo:",
		"strconv.ParseInt",
		"invalid character",
		"struct {}",
	} {
		assert.NotContains(t, respBody, internalLeak, "HTTP response must never leak internal detail %q", internalLeak)
	}
}

func parseLikeLogEntries(t *testing.T, rawLogs string) []map[string]any {
	t.Helper()
	trimmed := strings.TrimSpace(rawLogs)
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
		require.NoError(t, json.Unmarshal([]byte(line), &entry), "invalid JSON log line: %s", line)
		entries = append(entries, entry)
	}
	return entries
}

func TestLikeHandlers_NominalWriteBehindAndStructuredLogging(t *testing.T) {
	redisSrv := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	logBuf := captureLikeTestLogger(t)
	secrets := defaultLikeTestSecrets()

	ctx := context.Background()
	now := domain.NowTime().UTC()
	nowMs := domain.TimeToMillis(now)

	const (
		callerID  int64 = 3001
		authorID  int64 = 3002
		postID    int64 = 7101
		postGetID int64 = 7102
		commentID int64 = 8101
	)

	require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
		ID: callerID, Username: "like_caller", Grade: variables.UserGradeUser, TrustScore: 0.90,
	}))
	require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
		ID: authorID, Username: "like_author_log", Grade: variables.UserGradeUser, TrustScore: 0.90,
	}))
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID: postID, UserID: authorID, Content: "Post nominal", Visibility: variables.PostVisibilityAll, CreatedAt: nowMs, UpdatedAt: nowMs,
	}))
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID: postGetID, UserID: authorID, Content: "Post get likes nominal", Visibility: variables.PostVisibilityAll, CreatedAt: nowMs, UpdatedAt: nowMs,
	}))
	require.NoError(t, object_cache_service.SetCommentInObjectCache(ctx, comment_models.CommentPayload{
		ID: commentID, PostID: postID, UserID: authorID, Content: "Comment nominal",
		CreatedAt: now.Format(time.RFC3339), UpdatedAt: now.Format(time.RFC3339),
	}))

	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "func_load_likes") && len(args) >= 2 && args[1].Value == postGetID {
			return test.NewMockRows(
				[]string{"id", "target_type", "target_id", "user_id", "created_at"},
				[][]driver.Value{
					{int64(99001), int64(variables.LikeTargetTypePost), postGetID, callerID, now},
				},
			), nil
		}
		return test.NewMockRows([]string{"id"}, nil), nil
	}, nil)

	router := buildLikeLoggingRouter(callerID, true, "trace-like-nominal-200", secrets)

	// 1. POST /like/post/set (like + unlike) -> L1 LikeCount + Write-Behind enqueue
	wPostLike := performLikeRequest(router, "/like/post/set", []byte(`{"post_id":7101,"action":"like"}`), secrets)
	require.Equal(t, http.StatusOK, wPostLike.Code, "body=%s", wPostLike.Body.String())
	assert.Contains(t, wPostLike.Body.String(), `"operation":"LIKE_ADD"`)
	assert.Contains(t, wPostLike.Body.String(), `"interactions_rev":`)

	cachedPost, errPost := object_cache_service.GetPostFromObjectCache(ctx, postID)
	require.NoError(t, errPost)
	assert.Equal(t, 1, cachedPost.LikeCount)

	wPostUnlike := performLikeRequest(router, "/like/post/set", []byte(`{"post_id":7101,"action":"unlike"}`), secrets)
	require.Equal(t, http.StatusOK, wPostUnlike.Code)

	cachedPostAfterUnlike, errPostAfter := object_cache_service.GetPostFromObjectCache(ctx, postID)
	require.NoError(t, errPostAfter)
	assert.Equal(t, 0, cachedPostAfterUnlike.LikeCount)

	// 2. POST /like/comment/set (like + unlike) -> L1 LikeCount + Write-Behind enqueue
	wCommentLike := performLikeRequest(router, "/like/comment/set", []byte(`{"comment_id":8101,"action":"like"}`), secrets)
	require.Equal(t, http.StatusOK, wCommentLike.Code, "body=%s", wCommentLike.Body.String())
	assert.Contains(t, wCommentLike.Body.String(), "Action prise en compte")

	cachedComment, errComment := object_cache_service.GetCommentFromObjectCache(ctx, commentID)
	require.NoError(t, errComment)
	assert.Equal(t, 1, cachedComment.LikeCount)

	wCommentUnlike := performLikeRequest(router, "/like/comment/set", []byte(`{"comment_id":8101,"action":"unlike"}`), secrets)
	require.Equal(t, http.StatusOK, wCommentUnlike.Code)

	cachedCommentAfterUnlike, errCommentAfter := object_cache_service.GetCommentFromObjectCache(ctx, commentID)
	require.NoError(t, errCommentAfter)
	assert.Equal(t, 0, cachedCommentAfterUnlike.LikeCount)

	// 3. POST /like/post/get -> 200 OK with hydrated user + async L2 rehydrate Write-Behind enqueue
	wGetLikes := performLikeRequest(router, "/like/post/get", []byte(`{"post_id":7102,"limit":20,"offset":0}`), secrets)
	require.Equal(t, http.StatusOK, wGetLikes.Code, "body=%s", wGetLikes.Body.String())

	var getOut like_models.GetPostLikesOutput
	require.NoError(t, json.Unmarshal(wGetLikes.Body.Bytes(), &getOut))
	assert.Equal(t, postGetID, getOut.PostID)
	require.Len(t, getOut.Users, 1)
	assert.Equal(t, callerID, getOut.Users[0].User.ID)

	// Verify Write-Behind queue events (ActionCreate + ActionDelete for post/comment likes + ActionUpdate TargetMongo)
	require.Eventually(t, func() bool {
		events := test.ReadWriteBehindEvents(t, redisSrv)
		var postAdd, postDel, commentAdd, commentDel, l2Hydrate bool
		for _, evt := range events {
			if evt.Type != repoRedis.EntityLike {
				continue
			}
			pMap, ok := evt.Payload.(map[string]any)
			if !ok {
				continue
			}
			targetIDNum, okNum := pMap["target_id"].(json.Number)
			if !okNum {
				continue
			}
			tid, _ := targetIDNum.Int64()
			switch {
			case tid == postID && evt.Action == repoRedis.ActionCreate && evt.Targets == repoRedis.TargetAll:
				postAdd = true
			case tid == postID && evt.Action == repoRedis.ActionDelete && evt.Targets == repoRedis.TargetAll:
				postDel = true
			case tid == commentID && evt.Action == repoRedis.ActionCreate && evt.Targets == repoRedis.TargetAll:
				commentAdd = true
			case tid == commentID && evt.Action == repoRedis.ActionDelete && evt.Targets == repoRedis.TargetAll:
				commentDel = true
			case tid == postGetID && evt.Action == repoRedis.ActionUpdate && evt.Targets == repoRedis.TargetMongo:
				l2Hydrate = true
			}
		}
		return postAdd && postDel && commentAdd && commentDel && l2Hydrate
	}, 2*time.Second, 20*time.Millisecond, "expected Write-Behind EntityLike events in request_cache:q:*")

	// Verify structured access logs and zero secret leaks
	logs := logBuf.String()
	allBodies := wPostLike.Body.String() + wPostUnlike.Body.String() + wCommentLike.Body.String() + wCommentUnlike.Body.String() + wGetLikes.Body.String()
	assertLikeNoSecretLeaks(t, logs, allBodies, secrets)

	entries := parseLikeLogEntries(t, logs)
	routesSeen := map[string]bool{}
	for _, entry := range entries {
		if entry["message"] == "http_request_completed" {
			assert.Equal(t, "info", entry["level"])
			assert.Equal(t, "trace-like-nominal-200", entry[numan_log.LogKeyTraceID])
			assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
			assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			assert.Equal(t, http.MethodPost, entry[numan_log.LogKeyMethod])
			if route, ok := entry[numan_log.LogKeyRoute].(string); ok {
				routesSeen[route] = true
			}
		}
	}
	assert.True(t, routesSeen["/like/post/set"])
	assert.True(t, routesSeen["/like/comment/set"])
	assert.True(t, routesSeen["/like/post/get"])
}

func TestLikeHandlers_ErrorPathsAndZeroSecretLeaks(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	logBuf := captureLikeTestLogger(t)
	secrets := defaultLikeTestSecrets()

	ctx := context.Background()
	now := domain.NowTime().UTC()
	nowMs := domain.TimeToMillis(now)

	const (
		callerID         int64 = 4001
		authorID         int64 = 4002
		deletedPostID    int64 = 7201
		subPostID        int64 = 7202
		friendPostID     int64 = 7203
		blockedPostID    int64 = 7204
		deletedCommentID int64 = 8201
		missingPostID    int64 = 7999
		missingCommentID int64 = 8999
	)

	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID: deletedPostID, UserID: authorID, Content: "Deleted", Visibility: variables.PostVisibilityDeleted, CreatedAt: nowMs, UpdatedAt: nowMs,
	}))
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID: subPostID, UserID: authorID, Content: "Subscribers", Visibility: variables.PostVisibilitySubcriber, CreatedAt: nowMs, UpdatedAt: nowMs,
	}))
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID: friendPostID, UserID: authorID, Content: "Friends", Visibility: variables.PostVisibilityFriend, CreatedAt: nowMs, UpdatedAt: nowMs,
	}))
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID: blockedPostID, UserID: 4003, Content: "Blocked", Visibility: variables.PostVisibilityAll, CreatedAt: nowMs, UpdatedAt: nowMs,
	}))
	require.NoError(t, object_cache_service.SetCommentInObjectCache(ctx, comment_models.CommentPayload{
		ID: deletedCommentID, PostID: subPostID, UserID: authorID, Content: "Deleted comment",
		Visibility: variables.CommentVisibilitySoftDelete,
		CreatedAt:  now.Format(time.RFC3339), UpdatedAt: now.Format(time.RFC3339),
	}))

	// 403 relations setup: caller 4001 is blocked by author 4003, and only follows author 4002
	require.NoError(t, cache_service.UpdateRelationState(ctx, 4003, callerID, variables.RelationStateBlocked, nowMs))
	require.NoError(t, cache_service.UpdateRelationState(ctx, authorID, callerID, variables.RelationStateNone, nowMs))

	t.Run("400 validation errors emit structured debug logs with trace_id and user_id", func(t *testing.T) {
		router := buildLikeLoggingRouter(callerID, true, "trace-like-400", secrets)
		cases := []struct {
			path string
			body []byte
		}{
			{path: "/like/post/set", body: []byte(`{bad-json`)},
			{path: "/like/post/set", body: []byte(`{"post_id":0,"action":"like"}`)},
			{path: "/like/post/set", body: []byte(`{"post_id":7101,"action":"invalid"}`)},
			{path: "/like/post/set", body: []byte(`{"post_id":7101,"action":"like","via_repost_id":-5}`)},
			{path: "/like/post/get", body: []byte(`{bad-json`)},
			{path: "/like/post/get", body: []byte(`{"post_id":0}`)},
			{path: "/like/post/get", body: []byte(`{"post_id":7101,"limit":101}`)},
			{path: "/like/comment/set", body: []byte(`{bad-json`)},
			{path: "/like/comment/set", body: []byte(`{"comment_id":0,"action":"like"}`)},
			{path: "/like/comment/set", body: []byte(`{"comment_id":8101,"action":"nope"}`)},
		}

		for _, tc := range cases {
			logBuf.Reset()
			w := performLikeRequest(router, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "path=%s body=%s resp=%s", tc.path, string(tc.body), w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-like-400", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertLikeNoSecretLeaks(t, logs, w.Body.String(), secrets)

			var sawClientErr, sawAccess bool
			for _, entry := range parseLikeLogEntries(t, logs) {
				if entry["message"] == "http_client_error_response" {
					sawClientErr = true
					assert.Equal(t, "debug", entry["level"])
					assert.Equal(t, "trace-like-400", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeInvalidPayload, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusBadRequest), entry[numan_log.LogKeyHTTPStatus])
				}
				if entry["message"] == "http_request_completed" {
					sawAccess = true
					assert.Equal(t, "debug", entry["level"])
					assert.Equal(t, float64(http.StatusBadRequest), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawClientErr, "expected http_client_error_response for %s", tc.path)
			assert.True(t, sawAccess, "expected http_request_completed for %s", tc.path)
		}
	})

	t.Run("401 missing or corrupt userID emits warn logs without secret leak", func(t *testing.T) {
		paths := []struct {
			path string
			body []byte
		}{
			{path: "/like/post/set", body: []byte(`{"post_id":7101,"action":"like"}`)},
			{path: "/like/post/get", body: []byte(`{"post_id":7101}`)},
			{path: "/like/comment/set", body: []byte(`{"comment_id":8101,"action":"like"}`)},
		}

		for _, tc := range paths {
			// Missing userID -> CodeUserIsNotIdentified
			logBuf.Reset()
			unauthRouter := buildLikeLoggingRouter(nil, false, "trace-like-401-missing", secrets)
			wMissing := performLikeRequest(unauthRouter, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusUnauthorized, wMissing.Code)

			var respMissing numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wMissing.Body.Bytes(), &respMissing))
			assert.Equal(t, numan_error.CodeUserIsNotIdentified, respMissing.Code)
			assert.Equal(t, "trace-like-401-missing", respMissing.TraceID)

			logsMissing := logBuf.String()
			assertLikeNoSecretLeaks(t, logsMissing, wMissing.Body.String(), secrets)
			var sawSecWarn bool
			for _, entry := range parseLikeLogEntries(t, logsMissing) {
				if entry["message"] == "http_security_error_response" {
					sawSecWarn = true
					assert.Equal(t, "warn", entry["level"])
					assert.Equal(t, "trace-like-401-missing", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, numan_error.CodeUserIsNotIdentified, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusUnauthorized), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawSecWarn, "expected http_security_error_response on 401 for %s", tc.path)

			// Corrupt userID type -> CodeUnauthorized
			logBuf.Reset()
			corruptRouter := buildLikeLoggingRouter(struct{}{}, true, "trace-like-401-corrupt", secrets)
			wCorrupt := performLikeRequest(corruptRouter, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusUnauthorized, wCorrupt.Code)

			var respCorrupt numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wCorrupt.Body.Bytes(), &respCorrupt))
			assert.Equal(t, numan_error.CodeUnauthorized, respCorrupt.Code)
			assert.Equal(t, "trace-like-401-corrupt", respCorrupt.TraceID)
			assertLikeNoSecretLeaks(t, logBuf.String(), wCorrupt.Body.String(), secrets)
		}
	})

	t.Run("403 forbidden visibility and block checks on GetPostLikesHandler emit warn logs", func(t *testing.T) {
		router := buildLikeLoggingRouter(callerID, true, "trace-like-403", secrets)

		// 1. Blocked by author
		logBuf.Reset()
		wBlocked := performLikeRequest(router, "/like/post/get", []byte(`{"post_id":7204}`), secrets)
		require.Equal(t, http.StatusForbidden, wBlocked.Code)

		// 2. Subscriber-only post while not subscribed
		logBuf.Reset()
		wSub := performLikeRequest(router, "/like/post/get", []byte(`{"post_id":7202}`), secrets)
		require.Equal(t, http.StatusForbidden, wSub.Code)

		// 3. Friend-only post while only following
		require.NoError(t, cache_service.UpdateRelationState(ctx, authorID, callerID, variables.RelationStateFollow, nowMs))
		logBuf.Reset()
		wFriend := performLikeRequest(router, "/like/post/get", []byte(`{"post_id":7203}`), secrets)
		require.Equal(t, http.StatusForbidden, wFriend.Code)

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wFriend.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeForbidden, resp.Code)
		assert.Equal(t, "trace-like-403", resp.TraceID)

		logs := logBuf.String()
		assertLikeNoSecretLeaks(t, logs, wBlocked.Body.String()+wSub.Body.String()+wFriend.Body.String(), secrets)

		var sawForbiddenLog bool
		for _, entry := range parseLikeLogEntries(t, logs) {
			if entry["message"] == "http_security_error_response" {
				sawForbiddenLog = true
				assert.Equal(t, "warn", entry["level"])
				assert.Equal(t, "trace-like-403", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeForbidden, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusForbidden), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawForbiddenLog, "expected http_security_error_response on 403")
	})

	t.Run("404 not found on soft-deleted or missing post/comment emits debug logs", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "func_get_comment") {
				return nil, sql.ErrNoRows
			}
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)

		router := buildLikeLoggingRouter(callerID, true, "trace-like-404", secrets)
		cases := []struct {
			path string
			body []byte
		}{
			{path: "/like/post/get", body: []byte(`{"post_id":7201}`)},
			{path: "/like/post/get", body: []byte(`{"post_id":7999}`)},
			{path: "/like/comment/set", body: []byte(`{"comment_id":8201,"action":"like"}`)},
			{path: "/like/comment/set", body: []byte(`{"comment_id":8999,"action":"like"}`)},
		}

		for _, tc := range cases {
			logBuf.Reset()
			w := performLikeRequest(router, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusNotFound, w.Code, "path=%s body=%s resp=%s", tc.path, string(tc.body), w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeNotFound, resp.Code)
			assert.Equal(t, "trace-like-404", resp.TraceID)

			logs := logBuf.String()
			assertLikeNoSecretLeaks(t, logs, w.Body.String(), secrets)

			var sawNotFoundLog bool
			for _, entry := range parseLikeLogEntries(t, logs) {
				if entry["message"] == "http_client_error_response" {
					sawNotFoundLog = true
					assert.Equal(t, "debug", entry["level"])
					assert.Equal(t, "trace-like-404", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeNotFound, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusNotFound), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawNotFoundLog, "expected http_client_error_response on 404 for %s", tc.path)
		}

		_ = missingPostID
		_ = missingCommentID
	})

	t.Run("500 internal DB errors sanitize HTTP response and log error with trace_id user_id error_code http_status", func(t *testing.T) {
		require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
			ID: 7301, UserID: callerID, Content: "Post L1 for FuncLoadLikes 500", Visibility: variables.PostVisibilityAll, CreatedAt: nowMs, UpdatedAt: nowMs,
		}))

		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New(secrets.DBInternal)
		}, nil)

		router := buildLikeLoggingRouter(callerID, true, "trace-like-500", secrets)
		cases := []struct {
			path string
			body []byte
		}{
			// Post missing from L1/L2 -> FuncLoadPosts fails in L3
			{path: "/like/post/get", body: []byte(`{"post_id":7399}`)},
			// Post in L1 -> Mongo L2 nil -> FuncLoadLikes fails in L3
			{path: "/like/post/get", body: []byte(`{"post_id":7301}`)},
			// Comment missing from L1/L2 -> FuncGetComment fails in L3
			{path: "/like/comment/set", body: []byte(`{"comment_id":8399,"action":"like"}`)},
		}

		for _, tc := range cases {
			logBuf.Reset()
			w := performLikeRequest(router, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusInternalServerError, w.Code, "path=%s body=%s resp=%s", tc.path, string(tc.body), w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeDatabaseError, resp.Code)
			assert.Equal(t, "trace-like-500", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertLikeNoSecretLeaks(t, logs, w.Body.String(), secrets)

			var sawErrLog, sawAccessErr bool
			for _, entry := range parseLikeLogEntries(t, logs) {
				if entry["message"] == "http_error_response" {
					sawErrLog = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, "trace-like-500", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeDatabaseError, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				}
				if entry["message"] == "http_request_completed" {
					sawAccessErr = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, "trace-like-500", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawErrLog, "expected http_error_response on 500 for %s", tc.path)
			assert.True(t, sawAccessErr, "expected error http_request_completed on 500 for %s", tc.path)
		}
	})
}
