package article_handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/article_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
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

type articleTestSecrets struct {
	JWT        string
	HMACSig    string
	HMACSecret string
	DeviceID   string
}

func defaultArticleTestSecrets() articleTestSecrets {
	return articleTestSecrets{
		JWT:        "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.sentinel_jwt_payload.sentinel_sig",
		HMACSig:    "deadbeefcafebabe_sentinel_hmac_signature_998877",
		HMACSecret: "sentinel_hmac_shared_secret_do_not_log_123456",
		DeviceID:   "sentinel-firebase-device-id-xyz-987654",
	}
}

func captureArticleTestLogger(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	orig := logger.Log
	logger.Log = zerolog.New(&buf)
	t.Cleanup(func() {
		logger.Log = orig
	})
	return &buf
}

func seedArticleLoggingFixtures(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	now := domain.NowMillis()
	pastExp := now - int64(time.Hour/time.Millisecond)

	for _, m := range []media_models.MediaPayload{
		{ID: 9101, OwnerID: 9901, StoragePath: "articles/log_pub.md", Visibility: variables.MediaVisibilityPublic, CreatedAt: now, UpdatedAt: now},
		{ID: 9102, OwnerID: 9901, StoragePath: "articles/log_cover.avif", Visibility: variables.MediaVisibilityPublic, CreatedAt: now, UpdatedAt: now},
		{ID: 9103, OwnerID: 9901, StoragePath: "articles/log_draft.md", Visibility: variables.MediaVisibilityPublic, CreatedAt: now, UpdatedAt: now},
	} {
		require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, m))
	}

	require.NoError(t, object_cache_service.SetArticleInCache(ctx, article_models.ArticlePayload{
		ID:                 9201,
		Title:              "Published Logging Article",
		Summary:            "Summary",
		CoverMediaID:       9102,
		MarkdownMediaID:    9101,
		AttachmentMediaIDs: []int64{9102},
		Visibility:         variables.ArticleVisibilityPublished,
		CreatedAt:          now,
		UpdatedAt:          now,
	}))
	require.NoError(t, object_cache_service.SetArticleInCache(ctx, article_models.ArticlePayload{
		ID:              9202,
		Title:           "Draft Logging Article",
		Summary:         "Internal Draft",
		MarkdownMediaID: 9103,
		Visibility:      variables.ArticleVisibilityDraft,
		CreatedAt:       now + 10,
		UpdatedAt:       now + 10,
	}))
	require.NoError(t, object_cache_service.SetArticleInCache(ctx, article_models.ArticlePayload{
		ID:              9203,
		Title:           "Expired Logging Article",
		Summary:         "Expired",
		MarkdownMediaID: 9101,
		Visibility:      variables.ArticleVisibilityPublished,
		ExpiresAt:       &pastExp,
		CreatedAt:       now + 20,
		UpdatedAt:       now + 20,
	}))
	// Soft-deleted article in L1 HASH directly (simulating stale entry)
	require.NoError(t, object_cache_service.SetArticleInCache(ctx, article_models.ArticlePayload{
		ID:              9204,
		Title:           "Soft Deleted Article",
		MarkdownMediaID: 9101,
		Visibility:      -1,
		CreatedAt:       now + 30,
		UpdatedAt:       now + 30,
	}))

	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(2001), lite_models.UserLiteRequest{
		ID:       2001,
		Username: "regular_article_user",
		Grade:    variables.UserGradeUser,
	}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(9901), lite_models.UserLiteRequest{
		ID:       9901,
		Username: "admin_article_user",
		Grade:    variables.UserGradeAdmin,
	}))
}

func buildArticleLoggingRouter(userIDVal any, hasUser bool, traceID string, secrets articleTestSecrets) *gin.Engine {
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

	r.POST("/articles/list", ListArticlesHandler)
	r.POST("/articles/get", GetArticleHandler)

	admin := r.Group("/admin")
	admin.Use(middleware.AdminGuard())
	admin.POST("/articles/list", ListArticlesHandler)
	admin.POST("/articles/get", GetArticleHandler)

	return r
}

func performArticleRequest(r *gin.Engine, method, path, remoteAddr string, body []byte, secrets articleTestSecrets) *httptest.ResponseRecorder {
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
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func assertNoSecretLeaks(t *testing.T, logs string, respBody string, secrets articleTestSecrets) {
	t.Helper()
	for _, secret := range []string{secrets.JWT, secrets.HMACSig, secrets.HMACSecret, secrets.DeviceID} {
		assert.NotContains(t, logs, secret, "structured logs must never leak secret %q", secret)
		assert.NotContains(t, respBody, secret, "HTTP response must never leak secret %q", secret)
	}
	for _, internalLeak := range []string{"strconv.ParseInt", "sql:", "mongo:", "unexpected query parameters", "invalid character", "redis client is nil"} {
		assert.NotContains(t, respBody, internalLeak, "HTTP response must never leak internal error detail %q", internalLeak)
	}
}

func TestArticleHandlers_SecuredAndAdminRoutes_NoSecretLeaks(t *testing.T) {
	t.Setenv("PUBLIC_MEDIA_BASE_URL", "https://cdn.numan.app/public")
	t.Setenv("WIREGUARD_SUBNET", "10.8.0.0/24")

	_ = test.SetupTestRedis(t)
	seedArticleLoggingFixtures(t)
	logBuf := captureArticleTestLogger(t)
	secrets := defaultArticleTestSecrets()

	t.Run("secured routes nominal 200 preserve trace_id and leak no secrets", func(t *testing.T) {
		logBuf.Reset()
		router := buildArticleLoggingRouter(int64(2001), true, "trace-art-sec-200", secrets)

		wList := performArticleRequest(router, http.MethodPost, "/articles/list", "198.51.100.10:50000", []byte(`{"limit":10,"offset":0}`), secrets)
		require.Equal(t, http.StatusOK, wList.Code)

		var listOut article_models.GetArticlesOutput
		require.NoError(t, json.Unmarshal(wList.Body.Bytes(), &listOut))
		assert.Equal(t, 1, listOut.Total)
		require.Len(t, listOut.Articles, 1)
		assert.Equal(t, int64(9201), listOut.Articles[0].ID)

		wGet := performArticleRequest(router, http.MethodPost, "/articles/get", "198.51.100.10:50000", []byte(`{"article_id":9201}`), secrets)
		require.Equal(t, http.StatusOK, wGet.Code)

		var getOut article_models.GetArticleOutput
		require.NoError(t, json.Unmarshal(wGet.Body.Bytes(), &getOut))
		assert.Equal(t, int64(9201), getOut.Article.ID)

		logs := logBuf.String()
		assertNoSecretLeaks(t, logs, wList.Body.String()+wGet.Body.String(), secrets)
		assert.Contains(t, logs, `"trace_id":"trace-art-sec-200"`)
		assert.Contains(t, logs, `"user_id":2001`)
		assert.Contains(t, logs, `"http_request_completed"`)
	})

	t.Run("admin routes enforce WireGuard stealth 404, non-admin 403, and admin 200", func(t *testing.T) {
		// 1. Non-WireGuard IP -> 404 stealth
		logBuf.Reset()
		adminRouter := buildArticleLoggingRouter(int64(9901), true, "trace-art-adm-nonwg", secrets)
		wNonWGList := performArticleRequest(adminRouter, http.MethodPost, "/admin/articles/list", "203.0.113.55:44321", []byte(`{}`), secrets)
		require.Equal(t, http.StatusNotFound, wNonWGList.Code)
		var respNonWG numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wNonWGList.Body.Bytes(), &respNonWG))
		assert.Equal(t, numan_error.CodeNotFound, respNonWG.Code)
		assert.Equal(t, "trace-art-adm-nonwg", respNonWG.TraceID)
		assertNoSecretLeaks(t, logBuf.String(), wNonWGList.Body.String(), secrets)

		wNonWGGet := performArticleRequest(adminRouter, http.MethodPost, "/admin/articles/get", "203.0.113.55:44321", []byte(`{"article_id":9202}`), secrets)
		require.Equal(t, http.StatusNotFound, wNonWGGet.Code)
		assertNoSecretLeaks(t, logBuf.String(), wNonWGGet.Body.String(), secrets)

		// 2. WireGuard IP + regular user -> 403 FORBIDDEN_ACCESS
		logBuf.Reset()
		nonAdminRouter := buildArticleLoggingRouter(int64(2001), true, "trace-art-adm-403", secrets)
		wForbiddenList := performArticleRequest(nonAdminRouter, http.MethodPost, "/admin/articles/list", "10.8.0.5:44321", []byte(`{}`), secrets)
		require.Equal(t, http.StatusForbidden, wForbiddenList.Code)
		var respForbidden numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wForbiddenList.Body.Bytes(), &respForbidden))
		assert.Equal(t, numan_error.CodeForbidden, respForbidden.Code)
		assert.Equal(t, "trace-art-adm-403", respForbidden.TraceID)
		assert.Contains(t, logBuf.String(), `"level":"warn"`)
		assert.Contains(t, logBuf.String(), `"error_code":"FORBIDDEN_ACCESS"`)
		assertNoSecretLeaks(t, logBuf.String(), wForbiddenList.Body.String(), secrets)

		wForbiddenGet := performArticleRequest(nonAdminRouter, http.MethodPost, "/admin/articles/get", "10.8.0.5:44321", []byte(`{"article_id":9202}`), secrets)
		require.Equal(t, http.StatusForbidden, wForbiddenGet.Code)
		assertNoSecretLeaks(t, logBuf.String(), wForbiddenGet.Body.String(), secrets)

		// 3. WireGuard IP + admin user -> 200 OK (drafts + expired visible; soft-deleted 404)
		logBuf.Reset()
		wAdminList := performArticleRequest(adminRouter, http.MethodPost, "/admin/articles/list", "10.8.0.5:44321", []byte(`{"limit":10,"offset":0}`), secrets)
		require.Equal(t, http.StatusOK, wAdminList.Code)
		var adminListOut article_models.GetArticlesOutput
		require.NoError(t, json.Unmarshal(wAdminList.Body.Bytes(), &adminListOut))
		assert.Equal(t, 3, adminListOut.Total)

		wAdminGetDraft := performArticleRequest(adminRouter, http.MethodPost, "/admin/articles/get", "10.8.0.5:44321", []byte(`{"article_id":9202}`), secrets)
		require.Equal(t, http.StatusOK, wAdminGetDraft.Code)

		wAdminGetSoftDeleted := performArticleRequest(adminRouter, http.MethodPost, "/admin/articles/get", "10.8.0.5:44321", []byte(`{"article_id":9204}`), secrets)
		require.Equal(t, http.StatusNotFound, wAdminGetSoftDeleted.Code)
		var respDeleted numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wAdminGetSoftDeleted.Body.Bytes(), &respDeleted))
		assert.Equal(t, numan_error.CodeNotFound, respDeleted.Code)

		assertNoSecretLeaks(t, logBuf.String(), wAdminList.Body.String()+wAdminGetDraft.Body.String()+wAdminGetSoftDeleted.Body.String(), secrets)
	})
}

func TestArticleHandlers_ErrorEnvelopesAndStructuredLogging(t *testing.T) {
	t.Setenv("WIREGUARD_SUBNET", "10.8.0.0/24")
	_ = test.SetupTestRedis(t)
	logBuf := captureArticleTestLogger(t)
	secrets := defaultArticleTestSecrets()

	t.Run("missing userID emits 401 warn log with trace_id and no secret leak", func(t *testing.T) {
		for _, path := range []string{"/articles/list", "/articles/get"} {
			logBuf.Reset()
			router := buildArticleLoggingRouter(nil, false, "trace-art-unauth", secrets)
			w := performArticleRequest(router, http.MethodPost, path, "198.51.100.11:1234", []byte(`{"article_id":1}`), secrets)
			require.Equal(t, http.StatusUnauthorized, w.Code)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeUserIsNotIdentified, resp.Code)
			assert.Equal(t, "trace-art-unauth", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assert.Contains(t, logs, `"level":"warn"`)
			assert.Contains(t, logs, `"trace_id":"trace-art-unauth"`)
			assert.Contains(t, logs, `"error_code":"USER_NOT_IDENTIFIED"`)
			assertNoSecretLeaks(t, logs, w.Body.String(), secrets)
		}
	})

	t.Run("corrupt userID type returns 401 CodeUnauthorized and invalid string returns 400 CodeInvalidPayload", func(t *testing.T) {
		for _, path := range []string{"/articles/list", "/articles/get"} {
			logBuf.Reset()
			corruptRouter := buildArticleLoggingRouter(struct{}{}, true, "trace-art-corrupt", secrets)
			wCorrupt := performArticleRequest(corruptRouter, http.MethodPost, path, "198.51.100.11:1234", []byte(`{"article_id":1}`), secrets)
			require.Equal(t, http.StatusUnauthorized, wCorrupt.Code)
			var respCorrupt numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wCorrupt.Body.Bytes(), &respCorrupt))
			assert.Equal(t, numan_error.CodeUnauthorized, respCorrupt.Code)
			assert.Equal(t, "trace-art-corrupt", respCorrupt.TraceID)
			assertNoSecretLeaks(t, logBuf.String(), wCorrupt.Body.String(), secrets)

			logBuf.Reset()
			badStrRouter := buildArticleLoggingRouter("not-a-number", true, "trace-art-badstr", secrets)
			wBadStr := performArticleRequest(badStrRouter, http.MethodPost, path, "198.51.100.11:1234", []byte(`{"article_id":1}`), secrets)
			require.Equal(t, http.StatusBadRequest, wBadStr.Code)
			var respBadStr numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wBadStr.Body.Bytes(), &respBadStr))
			assert.Equal(t, numan_error.CodeInvalidPayload, respBadStr.Code)
			assert.Equal(t, "trace-art-badstr", respBadStr.TraceID)
			assertNoSecretLeaks(t, logBuf.String(), wBadStr.Body.String(), secrets)
		}
	})

	t.Run("validation errors produce sanitized PublicErrorResponse with trace_id", func(t *testing.T) {
		router := buildArticleLoggingRouter(int64(2001), true, "trace-art-val", secrets)
		cases := []struct {
			path string
			body []byte
		}{
			{path: "/articles/list?offset=1", body: []byte(`{}`)},
			{path: "/articles/list", body: []byte(`{"limit":10,"offset":-1}`)},
			{path: "/articles/list", body: []byte(`{malformed`)},
			{path: "/articles/get?id=1", body: []byte(`{"article_id":1}`)},
			{path: "/articles/get", body: []byte(`{malformed`)},
			{path: "/articles/get", body: []byte(`{"article_id":0}`)},
		}

		for _, tc := range cases {
			logBuf.Reset()
			w := performArticleRequest(router, http.MethodPost, tc.path, "198.51.100.11:1234", tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "path=%s body=%s", tc.path, string(tc.body))
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-art-val", resp.TraceID)
			assert.NotEmpty(t, resp.Error)
			assertNoSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
		}
	})

	t.Run("Redis unavailable on list returns 500 CodeCacheError and logs error with trace_id and user_id", func(t *testing.T) {
		restoreRedis := test.DisableTestRedis(t)
		defer restoreRedis()

		logBuf.Reset()
		router := buildArticleLoggingRouter(int64(2001), true, "trace-art-500", secrets)
		w := performArticleRequest(router, http.MethodPost, "/articles/list", "198.51.100.11:1234", []byte(`{}`), secrets)
		require.Equal(t, http.StatusInternalServerError, w.Code)

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeCacheError, resp.Code)
		assert.Equal(t, "trace-art-500", resp.TraceID)
		assert.NotEmpty(t, resp.Error)

		logs := logBuf.String()
		assertNoSecretLeaks(t, logs, w.Body.String(), secrets)

		var sawErrorLog bool
		for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
			if line == "" {
				continue
			}
			var entry map[string]any
			require.NoError(t, json.Unmarshal([]byte(line), &entry))
			if entry["message"] == "http_error_response" {
				sawErrorLog = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-art-500", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(2001), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeCacheError, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawErrorLog, "expected http_error_response structured error log")
	})
}
