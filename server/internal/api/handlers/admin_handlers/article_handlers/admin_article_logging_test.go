package article_handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/article_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	infraMinio "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/minio"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type adminArticleTestSecrets struct {
	JWT        string
	HMACSig    string
	HMACSecret string
	DeviceID   string
}

func defaultAdminArticleTestSecrets() adminArticleTestSecrets {
	return adminArticleTestSecrets{
		JWT:        "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.sentinel_admin_jwt.sentinel_sig",
		HMACSig:    "deadbeefcafebabe_sentinel_admin_hmac_sig_112233",
		HMACSecret: "sentinel_admin_hmac_secret_do_not_log_987654",
		DeviceID:   "sentinel-admin-firebase-device-id-abc-556677",
	}
}

func captureAdminArticleTestLogger(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	orig := logger.Log
	logger.Log = zerolog.New(&buf)
	t.Cleanup(func() {
		logger.Log = orig
	})
	return &buf
}

func seedAdminArticleUsers(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(9001), lite_models.UserLiteRequest{
		ID:       9001,
		Username: "admin_article_actor",
		Grade:    variables.UserGradeAdmin,
	}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(2001), lite_models.UserLiteRequest{
		ID:       2001,
		Username: "regular_non_admin_user",
		Grade:    variables.UserGradeUser,
	}))
}

func buildAdminArticleLoggingRouter(useAdminGuard bool, userIDVal any, hasUser bool, traceID string, secrets adminArticleTestSecrets) *gin.Engine {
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

	admin := r.Group("/admin")
	if useAdminGuard {
		admin.Use(middleware.AdminGuard())
	}
	admin.POST("/articles/media/upload", UploadArticleAssetHandler)
	admin.POST("/articles/upload", UploadArticleAssetHandler)
	admin.POST("/articles/create", CreateArticleHandler)
	admin.POST("/articles/set", CreateArticleHandler)
	admin.PUT("/articles/update", UpdateArticleHandler)
	admin.DELETE("/articles/delete", DeleteArticleHandler)

	return r
}

func performAdminArticleJSONRequest(r *gin.Engine, method, path, remoteAddr string, body []byte, secrets adminArticleTestSecrets) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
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

func performAdminArticleMultipartRequest(t *testing.T, r *gin.Engine, path, remoteAddr, filename string, content []byte, extraFields map[string]string, secrets adminArticleTestSecrets) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if filename != "" {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, err := mw.CreateFormFile("file", filename)
		require.NoError(t, err)
		_, err = fw.Write(content)
		require.NoError(t, err)
		for k, v := range extraFields {
			require.NoError(t, mw.WriteField(k, v))
		}
		require.NoError(t, mw.Close())

		req = httptest.NewRequest(http.MethodPost, path, &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
	} else {
		req = httptest.NewRequest(http.MethodPost, path, nil)
	}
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

func assertNoAdminArticleSecretLeaks(t *testing.T, logs, respBody string, secrets adminArticleTestSecrets) {
	t.Helper()
	for _, secret := range []string{secrets.JWT, secrets.HMACSig, secrets.HMACSecret, secrets.DeviceID} {
		assert.NotContains(t, logs, secret, "structured logs must never leak secret %q", secret)
		assert.NotContains(t, respBody, secret, "HTTP response must never leak secret %q", secret)
	}
	for _, internalLeak := range []string{
		"redis client is nil",
		"redis core client not initialized",
		"minio client is not initialized",
		"unexpected query parameters",
		"invalid character",
		"strconv.ParseInt",
		"sql:",
		"mongo:",
		"injected redis",
	} {
		assert.NotContains(t, respBody, internalLeak, "HTTP response must never leak internal error detail %q", internalLeak)
	}
}

func readQueueEventsForShard(t *testing.T, srv *test.FakeRedisServer, partitionKey int64) []redis.AsyncEvent {
	t.Helper()
	qKey := redis.QueueShardKey(redis.GetShardID(partitionKey))
	rawList, err := srv.LRange(qKey, 0, -1)
	require.NoError(t, err)

	events := make([]redis.AsyncEvent, 0, len(rawList))
	for _, raw := range rawList {
		var evt redis.AsyncEvent
		require.NoError(t, json.Unmarshal([]byte(raw), &evt))
		events = append(events, evt)
	}
	return events
}

func parseStructuredLogEntries(t *testing.T, logs string) []map[string]any {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(logs), "\n")
	entries := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry))
		entries = append(entries, entry)
	}
	return entries
}

func TestAdminArticleHandlers_NominalL1WriteBehindAndAliasRoutes(t *testing.T) {
	t.Setenv("PUBLIC_MEDIA_BASE_URL", "https://cdn.numan.app/public")
	t.Setenv("MINIO_PUBLIC_BUCKET_NAME", "numan-public")
	t.Setenv("WIREGUARD_SUBNET", "10.8.0.0/24")

	fakeRedis := test.SetupTestRedis(t)
	origMinio := infraMinio.MinioClient
	fakeS3, minioClient := test.SetupTestMinio(t)
	infraMinio.MinioClient = minioClient
	t.Cleanup(func() {
		infraMinio.MinioClient = origMinio
	})
	require.NoError(t, pkg.InitSnowflake(1))
	seedAdminArticleUsers(t)

	logBuf := captureAdminArticleTestLogger(t)
	secrets := defaultAdminArticleTestSecrets()
	router := buildAdminArticleLoggingRouter(true, int64(9001), true, "trace-adm-art-nominal", secrets)

	// 1. Alias upload route: POST /admin/articles/upload -> Markdown (200 + S3 + L1 Pending + Write-Behind EntityMedia ADD)
	logBuf.Reset()
	wUpMD := performAdminArticleMultipartRequest(t, router, "/admin/articles/upload", "10.8.0.5:44321", "guide.md", []byte("# Guide Paris\n\nContenu valide.\n"), nil, secrets)
	require.Equal(t, http.StatusOK, wUpMD.Code, wUpMD.Body.String())

	var mdOut media_models.UploadAdminArticleAssetOutput
	require.NoError(t, json.Unmarshal(wUpMD.Body.Bytes(), &mdOut))
	assert.True(t, fakeS3.HasObject("numan-public", mdOut.StoragePath))

	mdL1, errGetMD := object_cache_service.GetMediaFromObjectCache(context.Background(), mdOut.MediaID)
	require.NoError(t, errGetMD)
	assert.Equal(t, variables.MediaVisibilityPending, mdL1.Visibility)

	// Canonical upload route: POST /admin/articles/media/upload -> PNG -> AVIF
	wUpImg := performAdminArticleMultipartRequest(t, router, "/admin/articles/media/upload", "10.8.0.5:44321", "cover.png", encodeUploadTestPNG(t, 128, 128), map[string]string{"quality": "standard"}, secrets)
	require.Equal(t, http.StatusOK, wUpImg.Code, wUpImg.Body.String())

	var coverOut media_models.UploadAdminArticleAssetOutput
	require.NoError(t, json.Unmarshal(wUpImg.Body.Bytes(), &coverOut))
	assert.True(t, fakeS3.HasObject("numan-public", coverOut.StoragePath))

	wUpImg2 := performAdminArticleMultipartRequest(t, router, "/admin/articles/upload", "10.8.0.5:44321", "cover2.png", encodeUploadTestPNG(t, 128, 128), nil, secrets)
	require.Equal(t, http.StatusOK, wUpImg2.Code)
	var coverOut2 media_models.UploadAdminArticleAssetOutput
	require.NoError(t, json.Unmarshal(wUpImg2.Body.Bytes(), &coverOut2))

	// Verify Write-Behind EntityMedia ActionCreate events enqueued on adminID shard
	mediaEvents := readQueueEventsForShard(t, fakeRedis, 9001)
	var foundMDAdd, foundCoverAdd bool
	for _, evt := range mediaEvents {
		if evt.Type == redis.EntityMedia && evt.Action == redis.ActionCreate && evt.Targets == redis.TargetAll {
			if evt.ID == mdOut.MediaID {
				foundMDAdd = true
			}
			if evt.ID == coverOut.MediaID {
				foundCoverAdd = true
			}
		}
	}
	assert.True(t, foundMDAdd, "expected Write-Behind EntityMedia ADD for markdown upload")
	assert.True(t, foundCoverAdd, "expected Write-Behind EntityMedia ADD for cover upload")
	assertNoAdminArticleSecretLeaks(t, logBuf.String(), wUpMD.Body.String()+wUpImg.Body.String(), secrets)
	assert.Contains(t, logBuf.String(), `"trace_id":"trace-adm-art-nominal"`)
	assert.Contains(t, logBuf.String(), `"user_id":9001`)
	assert.Contains(t, logBuf.String(), `"article_asset_uploaded"`)

	// 2. Alias create route: POST /admin/articles/set (200 + L1 HASH/ZSET + media activated Public + Write-Behind EntityArticle ADD)
	logBuf.Reset()
	visPub := variables.ArticleVisibilityPublished
	createBody, err := json.Marshal(article_models.CreateArticleInput{
		Title:           "Article via Alias Set",
		Summary:         "Créé via /admin/articles/set",
		CoverMediaID:    coverOut.MediaID,
		MarkdownMediaID: mdOut.MediaID,
		Visibility:      &visPub,
	})
	require.NoError(t, err)

	wCreate := performAdminArticleJSONRequest(router, http.MethodPost, "/admin/articles/set", "10.8.0.5:44321", createBody, secrets)
	require.Equal(t, http.StatusOK, wCreate.Code, wCreate.Body.String())

	var createOut article_models.CreateArticleOutput
	require.NoError(t, json.Unmarshal(wCreate.Body.Bytes(), &createOut))
	articleID := createOut.Article.ID
	require.NotZero(t, articleID)

	// Verify L1 HASH + ZSET + init marker
	_, errHGet := fakeRedis.HGet(variables.RedisKeyArticlesIndexData, strconv.FormatInt(articleID, 10))
	require.NoError(t, errHGet)
	_, errZScore := fakeRedis.ZScore(variables.RedisKeyArticlesIndexOrder, strconv.FormatInt(articleID, 10))
	require.NoError(t, errZScore)
	initFlag, errInit := fakeRedis.Get(variables.RedisKeyArticlesIndexInit)
	require.NoError(t, errInit)
	assert.Equal(t, "1", initFlag)

	// Verify Write-Behind EntityArticle ActionCreate
	artEventsCreate := readQueueEventsForShard(t, fakeRedis, articleID)
	var foundArtCreate bool
	for _, evt := range artEventsCreate {
		if evt.Type == redis.EntityArticle && evt.Action == redis.ActionCreate && evt.ID == articleID && evt.Targets == redis.TargetAll {
			foundArtCreate = true
		}
	}
	assert.True(t, foundArtCreate, "expected Write-Behind EntityArticle ADD event")
	assertNoAdminArticleSecretLeaks(t, logBuf.String(), wCreate.Body.String(), secrets)
	assert.Contains(t, logBuf.String(), `"article_created"`)
	assert.Contains(t, logBuf.String(), `"http_request_completed"`)

	// Canonical create route: POST /admin/articles/create
	wCreateCanonical := performAdminArticleJSONRequest(router, http.MethodPost, "/admin/articles/create", "10.8.0.5:44321", createBody, secrets)
	require.Equal(t, http.StatusOK, wCreateCanonical.Code)
	var createOutCanonical article_models.CreateArticleOutput
	require.NoError(t, json.Unmarshal(wCreateCanonical.Body.Bytes(), &createOutCanonical))
	require.NotZero(t, createOutCanonical.Article.ID)

	// 3. Update route: PUT /admin/articles/update (200 + L1 updated + detached media protection + Write-Behind EntityArticle UPD)
	logBuf.Reset()
	newTitle := "Article Mis À Jour"
	expectedTS := createOut.Article.UpdatedAt
	updBody, err := json.Marshal(article_models.UpdateArticleInput{
		ArticleID:         articleID,
		Title:             &newTitle,
		CoverMediaID:      &coverOut2.MediaID,
		ExpectedUpdatedAt: &expectedTS,
	})
	require.NoError(t, err)

	wUpdate := performAdminArticleJSONRequest(router, http.MethodPut, "/admin/articles/update", "10.8.0.5:44321", updBody, secrets)
	require.Equal(t, http.StatusOK, wUpdate.Code, wUpdate.Body.String())

	var updOut article_models.UpdateArticleOutput
	require.NoError(t, json.Unmarshal(wUpdate.Body.Bytes(), &updOut))
	assert.Equal(t, newTitle, updOut.Article.Title)
	// coverOut is still referenced by createOutCanonical, so it must NOT be deactivated
	assert.NotContains(t, updOut.DeactivatedMediaID, coverOut.MediaID)

	artEventsUpd := readQueueEventsForShard(t, fakeRedis, articleID)
	var foundArtUpd bool
	for _, evt := range artEventsUpd {
		if evt.Type == redis.EntityArticle && evt.Action == redis.ActionUpdate && evt.ID == articleID && evt.Targets == redis.TargetAll {
			foundArtUpd = true
		}
	}
	assert.True(t, foundArtUpd, "expected Write-Behind EntityArticle UPD event")
	assertNoAdminArticleSecretLeaks(t, logBuf.String(), wUpdate.Body.String(), secrets)
	assert.Contains(t, logBuf.String(), `"article_updated"`)

	// 4. Delete route: DELETE /admin/articles/delete (200 + L1 removed + orphan media soft-deleted + Write-Behind EntityArticle DEL)
	logBuf.Reset()
	delBody, err := json.Marshal(article_models.DeleteArticleInput{
		ArticleID:         articleID,
		ExpectedUpdatedAt: &updOut.Article.UpdatedAt,
	})
	require.NoError(t, err)

	wDelete := performAdminArticleJSONRequest(router, http.MethodDelete, "/admin/articles/delete", "10.8.0.5:44321", delBody, secrets)
	require.Equal(t, http.StatusOK, wDelete.Code, wDelete.Body.String())

	var delOut article_models.DeleteArticleOutput
	require.NoError(t, json.Unmarshal(wDelete.Body.Bytes(), &delOut))
	assert.Equal(t, 1, delOut.DeletedCount)
	assert.Contains(t, delOut.DeactivatedMediaID, coverOut2.MediaID)

	// Verify L1 HASH + ZSET removed
	_, errHGetAfter := fakeRedis.HGet(variables.RedisKeyArticlesIndexData, strconv.FormatInt(articleID, 10))
	assert.Error(t, errHGetAfter)
	_, errZScoreAfter := fakeRedis.ZScore(variables.RedisKeyArticlesIndexOrder, strconv.FormatInt(articleID, 10))
	assert.Error(t, errZScoreAfter)

	artEventsDel := readQueueEventsForShard(t, fakeRedis, articleID)
	var foundArtDel bool
	for _, evt := range artEventsDel {
		if evt.Type == redis.EntityArticle && evt.Action == redis.ActionDelete && evt.ID == articleID && evt.Targets == redis.TargetAll {
			foundArtDel = true
		}
	}
	assert.True(t, foundArtDel, "expected Write-Behind EntityArticle DEL event")
	assertNoAdminArticleSecretLeaks(t, logBuf.String(), wDelete.Body.String(), secrets)
	assert.Contains(t, logBuf.String(), `"articles_soft_deleted"`)
}

func TestAdminArticleHandlers_GuardSecurity401_403_404_NoSecretLeaks(t *testing.T) {
	t.Setenv("WIREGUARD_SUBNET", "10.8.0.0/24")
	_ = test.SetupTestRedis(t)
	seedAdminArticleUsers(t)

	logBuf := captureAdminArticleTestLogger(t)
	secrets := defaultAdminArticleTestSecrets()

	allRoutes := []struct {
		method    string
		path      string
		multipart bool
	}{
		{method: http.MethodPost, path: "/admin/articles/media/upload", multipart: true},
		{method: http.MethodPost, path: "/admin/articles/upload", multipart: true},
		{method: http.MethodPost, path: "/admin/articles/create"},
		{method: http.MethodPost, path: "/admin/articles/set"},
		{method: http.MethodPut, path: "/admin/articles/update"},
		{method: http.MethodDelete, path: "/admin/articles/delete"},
	}

	sendRoute := func(r *gin.Engine, method, path, remoteAddr string, isMultipart bool) *httptest.ResponseRecorder {
		if isMultipart {
			return performAdminArticleMultipartRequest(t, r, path, remoteAddr, "doc.md", []byte("# Doc"), nil, secrets)
		}
		return performAdminArticleJSONRequest(r, method, path, remoteAddr, []byte(`{"article_id":1,"title":"T","markdown_media_id":1}`), secrets)
	}

	t.Run("non-WireGuard IP returns 404 stealth across all 6 routes", func(t *testing.T) {
		router := buildAdminArticleLoggingRouter(true, int64(9001), true, "trace-adm-art-nonwg", secrets)
		for _, rt := range allRoutes {
			logBuf.Reset()
			w := sendRoute(router, rt.method, rt.path, "203.0.113.55:44321", rt.multipart)
			require.Equal(t, http.StatusNotFound, w.Code, rt.path)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeNotFound, resp.Code)
			assert.Equal(t, "trace-adm-art-nonwg", resp.TraceID)
			assertNoAdminArticleSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
		}
	})

	t.Run("non-admin user inside WireGuard returns 403 FORBIDDEN_ACCESS across all 6 routes", func(t *testing.T) {
		router := buildAdminArticleLoggingRouter(true, int64(2001), true, "trace-adm-art-403", secrets)
		for _, rt := range allRoutes {
			logBuf.Reset()
			w := sendRoute(router, rt.method, rt.path, "10.8.0.5:44321", rt.multipart)
			require.Equal(t, http.StatusForbidden, w.Code, rt.path)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeForbidden, resp.Code)
			assert.Equal(t, "trace-adm-art-403", resp.TraceID)
			logs := logBuf.String()
			assert.Contains(t, logs, `"level":"warn"`)
			assert.Contains(t, logs, `"error_code":"FORBIDDEN_ACCESS"`)
			assertNoAdminArticleSecretLeaks(t, logs, w.Body.String(), secrets)
		}
	})

	t.Run("missing userID returns 401 USER_NOT_IDENTIFIED across all 6 routes", func(t *testing.T) {
		router := buildAdminArticleLoggingRouter(true, nil, false, "trace-adm-art-401", secrets)
		for _, rt := range allRoutes {
			logBuf.Reset()
			w := sendRoute(router, rt.method, rt.path, "10.8.0.5:44321", rt.multipart)
			require.Equal(t, http.StatusUnauthorized, w.Code, rt.path)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeUserIsNotIdentified, resp.Code)
			assert.Equal(t, "trace-adm-art-401", resp.TraceID)
			logs := logBuf.String()
			assert.Contains(t, logs, `"level":"warn"`)
			assert.Contains(t, logs, `"error_code":"USER_NOT_IDENTIFIED"`)
			assertNoAdminArticleSecretLeaks(t, logs, w.Body.String(), secrets)
		}
	})

	t.Run("corrupt userID type returns 401 UNAUTHORIZED and invalid string returns 400 INVALID_PAYLOAD directly in handlers", func(t *testing.T) {
		corruptRouter := buildAdminArticleLoggingRouter(false, struct{}{}, true, "trace-adm-art-corrupt", secrets)
		badStrRouter := buildAdminArticleLoggingRouter(false, "not-an-int64", true, "trace-adm-art-badstr", secrets)

		for _, rt := range allRoutes {
			logBuf.Reset()
			wCorrupt := sendRoute(corruptRouter, rt.method, rt.path, "10.8.0.5:44321", rt.multipart)
			require.Equal(t, http.StatusUnauthorized, wCorrupt.Code, rt.path)
			var respCorrupt numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wCorrupt.Body.Bytes(), &respCorrupt))
			assert.Equal(t, numan_error.CodeUnauthorized, respCorrupt.Code)
			assert.Equal(t, "trace-adm-art-corrupt", respCorrupt.TraceID)
			assertNoAdminArticleSecretLeaks(t, logBuf.String(), wCorrupt.Body.String(), secrets)

			logBuf.Reset()
			wBad := sendRoute(badStrRouter, rt.method, rt.path, "10.8.0.5:44321", rt.multipart)
			require.Equal(t, http.StatusBadRequest, wBad.Code, rt.path)
			var respBad numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wBad.Body.Bytes(), &respBad))
			assert.Equal(t, numan_error.CodeInvalidPayload, respBad.Code)
			assert.Equal(t, "trace-adm-art-badstr", respBad.TraceID)
			assertNoAdminArticleSecretLeaks(t, logBuf.String(), wBad.Body.String(), secrets)
		}
	})
}

func TestAdminArticleHandlers_ErrorPaths400_403_404_409_500_Logging(t *testing.T) {
	t.Setenv("WIREGUARD_SUBNET", "10.8.0.0/24")
	t.Setenv("MINIO_PUBLIC_BUCKET_NAME", "numan-public")

	fakeRedis := test.SetupTestRedis(t)
	origMinio := infraMinio.MinioClient
	fakeS3, minioClient := test.SetupTestMinio(t)
	infraMinio.MinioClient = minioClient
	t.Cleanup(func() {
		infraMinio.MinioClient = origMinio
	})
	require.NoError(t, pkg.InitSnowflake(1))
	seedAdminArticleUsers(t)

	now := domain.NowMillis()
	require.NoError(t, object_cache_service.SetMediaInObjectCache(context.Background(), media_models.MediaPayload{
		ID: 8101, OwnerID: 9001, StoragePath: "articles/rejected.md", Visibility: variables.MediaVisibilityRejected, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, object_cache_service.SetMediaInObjectCache(context.Background(), media_models.MediaPayload{
		ID: 8102, OwnerID: 9001, StoragePath: "users/9001/private.md", Visibility: variables.MediaVisibilityPublic, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, object_cache_service.SetMediaInObjectCache(context.Background(), media_models.MediaPayload{
		ID: 8103, OwnerID: 9001, StoragePath: "articles/valid.md", Visibility: variables.MediaVisibilityPublic, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, object_cache_service.SetArticleInCache(context.Background(), article_models.ArticlePayload{
		ID: 8201, Title: "Existing Article", MarkdownMediaID: 8103, Visibility: variables.ArticleVisibilityPublished, CreatedAt: now, UpdatedAt: now,
	}))

	logBuf := captureAdminArticleTestLogger(t)
	secrets := defaultAdminArticleTestSecrets()
	router := buildAdminArticleLoggingRouter(true, int64(9001), true, "trace-adm-art-err", secrets)

	t.Run("400 validation errors across upload, alias, create, update, delete", func(t *testing.T) {
		for _, tc := range []struct {
			path   string
			fields map[string]string
		}{
			{path: "/admin/articles/upload?foo=bar", fields: nil},
			{path: "/admin/articles/upload", fields: map[string]string{"kind": "video"}},
			{path: "/admin/articles/media/upload", fields: map[string]string{"quality": "8k"}},
		} {
			logBuf.Reset()
			w := performAdminArticleMultipartRequest(t, router, tc.path, "10.8.0.5:44321", "doc.md", []byte("# Doc"), tc.fields, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, tc.path)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-adm-art-err", resp.TraceID)
			assertNoAdminArticleSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
		}

		jsonBadCases := []struct {
			method string
			path   string
			body   []byte
		}{
			{method: http.MethodPost, path: "/admin/articles/set?x=1", body: []byte(`{}`)},
			{method: http.MethodPost, path: "/admin/articles/set", body: []byte(`{malformed`)},
			{method: http.MethodPost, path: "/admin/articles/create", body: []byte(`{"title":"","markdown_media_id":8103}`)},
			{method: http.MethodPut, path: "/admin/articles/update?id=1", body: []byte(`{}`)},
			{method: http.MethodPut, path: "/admin/articles/update", body: []byte(`{malformed`)},
			{method: http.MethodDelete, path: "/admin/articles/delete?id=1", body: []byte(`{}`)},
			{method: http.MethodDelete, path: "/admin/articles/delete", body: []byte(`{malformed`)},
		}
		for _, tc := range jsonBadCases {
			logBuf.Reset()
			w := performAdminArticleJSONRequest(router, tc.method, tc.path, "10.8.0.5:44321", tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "%s %s", tc.method, tc.path)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-adm-art-err", resp.TraceID)
			assertNoAdminArticleSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
		}
	})

	t.Run("403 private media and rejected media on create/set and update", func(t *testing.T) {
		for _, tc := range []struct {
			method       string
			path         string
			body         string
			expectedCode string
		}{
			{method: http.MethodPost, path: "/admin/articles/set", body: `{"title":"Priv","markdown_media_id":8102}`, expectedCode: numan_error.CodeForbidden},
			{method: http.MethodPost, path: "/admin/articles/create", body: `{"title":"Rej","markdown_media_id":8101}`, expectedCode: numan_error.CodeMediaRejected},
			{method: http.MethodPut, path: "/admin/articles/update", body: `{"article_id":8201,"markdown_media_id":8101}`, expectedCode: numan_error.CodeMediaRejected},
		} {
			logBuf.Reset()
			w := performAdminArticleJSONRequest(router, tc.method, tc.path, "10.8.0.5:44321", []byte(tc.body), secrets)
			require.Equal(t, http.StatusForbidden, w.Code, tc.path)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, tc.expectedCode, resp.Code)
			assert.Equal(t, "trace-adm-art-err", resp.TraceID)
			assertNoAdminArticleSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
		}
	})

	t.Run("404 and 409 on update and delete", func(t *testing.T) {
		for _, tc := range []struct {
			method     string
			path       string
			body       string
			wantStatus int
			wantCode   string
		}{
			{method: http.MethodPut, path: "/admin/articles/update", body: `{"article_id":999999,"title":"Missing"}`, wantStatus: http.StatusNotFound, wantCode: numan_error.CodeNotFound},
			{method: http.MethodDelete, path: "/admin/articles/delete", body: `{"article_id":999999}`, wantStatus: http.StatusNotFound, wantCode: numan_error.CodeNotFound},
			{method: http.MethodPut, path: "/admin/articles/update", body: `{"article_id":8201,"title":"Conflict","expected_updated_at":123}`, wantStatus: http.StatusConflict, wantCode: numan_error.CodeConflict},
			{method: http.MethodDelete, path: "/admin/articles/delete", body: `{"article_id":8201,"expected_updated_at":123}`, wantStatus: http.StatusConflict, wantCode: numan_error.CodeConflict},
		} {
			logBuf.Reset()
			w := performAdminArticleJSONRequest(router, tc.method, tc.path, "10.8.0.5:44321", []byte(tc.body), secrets)
			require.Equal(t, tc.wantStatus, w.Code, tc.path)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, tc.wantCode, resp.Code)
			assert.Equal(t, "trace-adm-art-err", resp.TraceID)
			assertNoAdminArticleSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
		}
	})

	t.Run("500 MinIO nil on upload logs http_error_response with trace_id and user_id and no secret leaks", func(t *testing.T) {
		savedClient := infraMinio.MinioClient
		infraMinio.MinioClient = nil
		t.Cleanup(func() {
			infraMinio.MinioClient = savedClient
		})

		logBuf.Reset()
		w := performAdminArticleMultipartRequest(t, router, "/admin/articles/media/upload", "10.8.0.5:44321", "doc.md", []byte("# Doc"), nil, secrets)
		require.Equal(t, http.StatusInternalServerError, w.Code)

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeInternalError, resp.Code)
		assert.Equal(t, "trace-adm-art-err", resp.TraceID)
		assertNoAdminArticleSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)

		entries := parseStructuredLogEntries(t, logBuf.String())
		var sawErrorLog bool
		for _, entry := range entries {
			if entry["message"] == "http_error_response" {
				sawErrorLog = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-adm-art-err", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(9001), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeInternalError, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawErrorLog, "expected http_error_response structured error log")
	})

	t.Run("500 Redis command failures on create, update, delete, upload log http_error_response and roll back safely", func(t *testing.T) {
		directRouter := buildAdminArticleLoggingRouter(false, int64(9001), true, "trace-adm-art-500-cmd", secrets)

		// 1. Upload: HSET failure -> 500 CACHE_ERROR + S3 rollback (bucket remains empty)
		fakeRedis.SetFailCmd("SET", errors.New("injected redis set failure"))
		logBuf.Reset()
		wUpFail := performAdminArticleMultipartRequest(t, directRouter, "/admin/articles/upload", "10.8.0.5:44321", "rollback.md", []byte("# Rollback"), nil, secrets)
		fakeRedis.SetFailCmd("SET", nil)
		require.Equal(t, http.StatusInternalServerError, wUpFail.Code)
		assert.Empty(t, fakeS3.Buckets["numan-public"], "S3 upload must be rolled back on L1 cache failure")
		assertNoAdminArticleSecretLeaks(t, logBuf.String(), wUpFail.Body.String(), secrets)

		// 2. Create / Set / Update / Delete: RPUSH failure -> 500 + L1 rollback + error log
		fakeRedis.SetFailCmd("RPUSH", errors.New("injected redis rpush failure"))
		t.Cleanup(func() {
			fakeRedis.SetFailCmd("RPUSH", nil)
		})

		cases := []struct {
			method string
			path   string
			body   string
		}{
			{method: http.MethodPost, path: "/admin/articles/create", body: `{"title":"FailCreate","markdown_media_id":8103}`},
			{method: http.MethodPost, path: "/admin/articles/set", body: `{"title":"FailSet","markdown_media_id":8103}`},
			{method: http.MethodPut, path: "/admin/articles/update", body: `{"article_id":8201,"title":"FailUpdate"}`},
			{method: http.MethodDelete, path: "/admin/articles/delete", body: `{"article_id":8201}`},
		}

		for _, tc := range cases {
			logBuf.Reset()
			w := performAdminArticleJSONRequest(directRouter, tc.method, tc.path, "10.8.0.5:44321", []byte(tc.body), secrets)
			require.Equal(t, http.StatusInternalServerError, w.Code, "%s %s", tc.method, tc.path)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, "trace-adm-art-500-cmd", resp.TraceID)
			assertNoAdminArticleSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)

			entries := parseStructuredLogEntries(t, logBuf.String())
			var sawErrorLog bool
			for _, entry := range entries {
				if entry["message"] == "http_error_response" {
					sawErrorLog = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, "trace-adm-art-500-cmd", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(9001), entry[numan_log.LogKeyUserID])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawErrorLog, "expected http_error_response structured error log for %s", tc.path)
		}

		fakeRedis.SetFailCmd("RPUSH", nil)
		// Verify 8201 was rolled back cleanly in L1 after update/delete RPUSH failures
		artAfter, errGet := object_cache_service.GetArticleFromCache(context.Background(), 8201)
		require.NoError(t, errGet)
		assert.Equal(t, "Existing Article", artAfter.Title)
	})
}
