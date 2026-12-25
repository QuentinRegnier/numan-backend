package search_handlers_test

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

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/search_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/search_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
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

type searchTestSecrets struct {
	JWT        string
	HMACSig    string
	HMACSecret string
	Password   string
	TOTPSecret string
	DeviceID   string
	DBInternal string
}

func defaultSearchTestSecrets() searchTestSecrets {
	return searchTestSecrets{
		JWT:        "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.SENTINEL_SEARCH_JWT_PAYLOAD.sentinel_sig",
		HMACSig:    "deadbeefcafebabe_SENTINEL_SEARCH_HMAC_SIG_998877",
		HMACSecret: "SENTINEL_SEARCH_HMAC_SECRET_DO_NOT_LOG_123456",
		Password:   "SENTINEL_SEARCH_PASSWORD_HASH_BCRYPT",
		TOTPSecret: "SENTINEL_SEARCH_TOTP_BASE32_SECRET",
		DeviceID:   "SENTINEL_SEARCH_FIREBASE_DEVICE_ID_987654",
		DBInternal: "pq: password=SENTINEL_DB_PASS host=10.0.0.99 dbname=numan",
	}
}

type safeSearchLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *safeSearchLogBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *safeSearchLogBuffer) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf.Reset()
}

func (s *safeSearchLogBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func captureSearchTestLogger(t *testing.T) *safeSearchLogBuffer {
	t.Helper()
	buf := &safeSearchLogBuffer{}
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

func buildSearchLoggingRouter(userIDVal any, hasUser bool, traceID, sessionID string, secrets searchTestSecrets) *gin.Engine {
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
	r.POST("/search/autocomplete/text", search_handlers.AutocompleteTextHandler)
	r.POST("/search/autocomplete/tags", search_handlers.AutocompleteTagHandler)
	r.POST("/search/post", search_handlers.SearchPostHandler)
	return r
}

func performSearchRequest(r *gin.Engine, method, path string, body []byte, secrets searchTestSecrets) *httptest.ResponseRecorder {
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

func assertNoSearchSecretLeaks(t *testing.T, logs, respBody string, secrets searchTestSecrets) {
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
		"PostgresDB",
		"10.0.0.99",
		"SENTINEL_DB_PASS",
	} {
		assert.NotContains(t, respBody, internalLeak, "HTTP response must never leak internal detail %q", internalLeak)
	}
}

func parseSearchLogEntries(t *testing.T, raw string) []map[string]any {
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

func seedSearchLoggingFixtures(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	nowMs := domain.NowMillis()

	for _, tag := range []string{"golang", "gopher", "rust"} {
		require.NoError(t, cache_service.StoreTagInSpeedCache(ctx, tag))
	}
	require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
		ID:         501,
		Username:   "golang_dev",
		Grade:      variables.UserGradeUser,
		TrustScore: 0.90,
	}))
	require.NoError(t, cache_service.StoreCommunityLiteInSpeedCache(ctx, lite_models.CommunityLiteRequest{
		ID:          601,
		Name:        "golang_club",
		Description: "Go community",
		MemberCount: 15,
	}))

	post := post_models.PostPayload{
		ID:         7001,
		UserID:     501,
		Content:    "Searchable #golang post",
		Hashtags:   []string{"golang"},
		Visibility: variables.PostVisibilityAll,
		LikeCount:  42,
		Lang:       variables.DefaultContentLanguage,
		CreatedAt:  nowMs,
		UpdatedAt:  nowMs,
	}
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post))
	cache_service.UpdatePostRecommendationScore(ctx, post)
}

func TestSearchHandlers_NominalStructuredLoggingAndZeroSecretLeaks(t *testing.T) {
	_ = test.SetupTestRedis(t)
	seedSearchLoggingFixtures(t)
	logBuf := captureSearchTestLogger(t)
	secrets := defaultSearchTestSecrets()

	t.Run("POST /search/autocomplete/tags nominal 200 emits info access log without secret leaks", func(t *testing.T) {
		logBuf.Reset()
		r := buildSearchLoggingRouter(int64(42), true, "trace-search-tags-200", "sess-search-tags-200", secrets)
		w := performSearchRequest(r, http.MethodPost, "/search/autocomplete/tags", []byte(`{"query":"go","offset":0,"limit":10}`), secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out search_models.AutocompleteTagOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Contains(t, out.Tags, "golang")
		assert.Contains(t, out.Tags, "gopher")

		logs := logBuf.String()
		assertNoSearchSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseSearchLogEntries(t, logs)
		var sawAccess bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawAccess = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-search-tags-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
				assert.Equal(t, "sess-search-tags-200", entry[numan_log.LogKeySessionID])
				assert.Equal(t, http.MethodPost, entry[numan_log.LogKeyMethod])
				assert.Equal(t, "/search/autocomplete/tags", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccess, "expected http_request_completed structured log")
	})

	t.Run("POST /search/autocomplete/text nominal 200 emits info access log without secret leaks", func(t *testing.T) {
		logBuf.Reset()
		r := buildSearchLoggingRouter(int64(42), true, "trace-search-text-200", "sess-search-text-200", secrets)
		w := performSearchRequest(r, http.MethodPost, "/search/autocomplete/text", []byte(`{"query":"golang","offset":0,"limit":10}`), secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out search_models.AutocompleteTextOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.NotEmpty(t, out.Users.Users)
		assert.NotEmpty(t, out.Communities.Communities)

		logs := logBuf.String()
		assertNoSearchSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseSearchLogEntries(t, logs)
		var sawAccess bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawAccess = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-search-text-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
				assert.Equal(t, "sess-search-text-200", entry[numan_log.LogKeySessionID])
				assert.Equal(t, http.MethodPost, entry[numan_log.LogKeyMethod])
				assert.Equal(t, "/search/autocomplete/text", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccess, "expected http_request_completed structured log")
	})

	t.Run("POST /search/post nominal 200 across L1 ranking, L1 tag, and L3 full-text emits info access log without leaks", func(t *testing.T) {
		_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "func_search_post_ids_by_text") {
				return test.NewMockRows([]string{"id"}, [][]driver.Value{{int64(7001)}}), nil
			}
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)
		defer dbCleanup()

		for _, tc := range []struct {
			name    string
			body    string
			traceID string
		}{
			{
				name:    "filter_only_likes_L1",
				body:    `{"query":"","filter":"likes","offset":0,"limit":10}`,
				traceID: "trace-search-post-l1-200",
			},
			{
				name:    "hashtag_recent_L1",
				body:    `{"query":"#golang","filter":"recent","offset":0,"limit":10}`,
				traceID: "trace-search-post-tag-200",
			},
			{
				name:    "fulltext_L3_hydrated",
				body:    `{"query":"golang","offset":0,"limit":10}`,
				traceID: "trace-search-post-ft-200",
			},
		} {
			logBuf.Reset()
			r := buildSearchLoggingRouter(int64(42), true, tc.traceID, "sess-search-post-200", secrets)
			w := performSearchRequest(r, http.MethodPost, "/search/post", []byte(tc.body), secrets)
			require.Equal(t, http.StatusOK, w.Code, "case=%s body=%s", tc.name, w.Body.String())

			var out search_models.SearchPostOutput
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
			assert.NotNil(t, out.Posts)
			if tc.name == "fulltext_L3_hydrated" {
				require.Len(t, out.Posts, 1)
				assert.Equal(t, int64(7001), out.Posts[0].PostID)
			}

			logs := logBuf.String()
			assertNoSearchSecretLeaks(t, logs, w.Body.String(), secrets)

			entries := parseSearchLogEntries(t, logs)
			var sawAccess bool
			for _, entry := range entries {
				if entry["message"] == "http_request_completed" {
					sawAccess = true
					assert.Equal(t, "info", entry["level"])
					assert.Equal(t, tc.traceID, entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
					assert.Equal(t, "sess-search-post-200", entry[numan_log.LogKeySessionID])
					assert.Equal(t, http.MethodPost, entry[numan_log.LogKeyMethod])
					assert.Equal(t, "/search/post", entry[numan_log.LogKeyRoute])
					assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawAccess, "expected http_request_completed structured log for %s", tc.name)
		}
	})

	t.Run("POST /search/post L3 tag/author fallback failures emit warn logs with trace_id and user_id", func(t *testing.T) {
		_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "func_search_post_ids_by_tag") || strings.Contains(query, "func_search_post_ids_by_users") {
				return nil, numan_error.New(secrets.DBInternal)
			}
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)
		defer dbCleanup()

		// 1. Hashtag with non-recent sort triggers search_posts_by_tag_l3_failed warn log and falls back cleanly
		logBuf.Reset()
		rTag := buildSearchLoggingRouter(int64(42), true, "trace-search-tag-warn", "sess-search-warn", secrets)
		wTag := performSearchRequest(rTag, http.MethodPost, "/search/post", []byte(`{"query":"#golang","filter":"likes","offset":0,"limit":10}`), secrets)
		require.Equal(t, http.StatusOK, wTag.Code)
		assertNoSearchSecretLeaks(t, logBuf.String(), wTag.Body.String(), secrets)

		var sawTagWarn bool
		for _, entry := range parseSearchLogEntries(t, logBuf.String()) {
			if entry["message"] == "search_posts_by_tag_l3_failed" {
				sawTagWarn = true
				assert.Equal(t, "warn", entry["level"])
				assert.Equal(t, numan_log.DepPostgres, entry[numan_log.LogKeyDependency])
				assert.Equal(t, "trace-search-tag-warn", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
			}
		}
		assert.True(t, sawTagWarn, "expected search_posts_by_tag_l3_failed warn log")

		// 2. Author search triggers search_posts_by_author_l3_failed warn log and falls back cleanly
		logBuf.Reset()
		rAuthor := buildSearchLoggingRouter(int64(42), true, "trace-search-author-warn", "sess-search-warn", secrets)
		wAuthor := performSearchRequest(rAuthor, http.MethodPost, "/search/post", []byte(`{"query":"@golang_dev","filter":"recent","offset":0,"limit":10}`), secrets)
		require.Equal(t, http.StatusOK, wAuthor.Code)
		assertNoSearchSecretLeaks(t, logBuf.String(), wAuthor.Body.String(), secrets)

		var sawAuthorWarn bool
		for _, entry := range parseSearchLogEntries(t, logBuf.String()) {
			if entry["message"] == "search_posts_by_author_l3_failed" {
				sawAuthorWarn = true
				assert.Equal(t, "warn", entry["level"])
				assert.Equal(t, numan_log.DepPostgres, entry[numan_log.LogKeyDependency])
				assert.Equal(t, "trace-search-author-warn", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
				assert.Equal(t, float64(501), entry[numan_log.LogKeyTargetUserID])
			}
		}
		assert.True(t, sawAuthorWarn, "expected search_posts_by_author_l3_failed warn log")
	})
}

func TestSearchHandlers_ErrorPathsAndStructuredLogging_ZeroSecretLeaks(t *testing.T) {
	_ = test.SetupTestRedis(t)
	logBuf := captureSearchTestLogger(t)
	secrets := defaultSearchTestSecrets()

	t.Run("400 validation and userID format errors emit debug logs with trace_id and user_id without leaks", func(t *testing.T) {
		router := buildSearchLoggingRouter(int64(42), true, "trace-search-400", "sess-search-400", secrets)
		tooLong101 := strings.Repeat("a", 101)
		tooLong201 := strings.Repeat("b", 201)

		cases := []struct {
			path string
			body []byte
		}{
			{path: "/search/autocomplete/tags", body: []byte(`{malformed-json`)},
			{path: "/search/autocomplete/tags", body: []byte(`{"query":"   ","limit":10}`)},
			{path: "/search/autocomplete/tags", body: []byte(`{"query":"` + tooLong101 + `","limit":10}`)},
			{path: "/search/autocomplete/tags", body: []byte(`{"query":"go","offset":-1,"limit":10}`)},
			{path: "/search/autocomplete/tags", body: []byte(`{"query":"go","offset":0,"limit":51}`)},
			{path: "/search/autocomplete/text", body: []byte(`{malformed-json`)},
			{path: "/search/autocomplete/text", body: []byte(`{"query":"   ","limit":10}`)},
			{path: "/search/autocomplete/text", body: []byte(`{"query":"` + tooLong101 + `","limit":10}`)},
			{path: "/search/autocomplete/text", body: []byte(`{"query":"go","offset":-1,"limit":10}`)},
			{path: "/search/autocomplete/text", body: []byte(`{"query":"go","offset":0,"limit":51}`)},
			{path: "/search/post", body: []byte(`{malformed-json`)},
			{path: "/search/post", body: []byte(`{"query":"   ","offset":0,"limit":10}`)},
			{path: "/search/post", body: []byte(`{"query":"` + tooLong201 + `","offset":0,"limit":10}`)},
			{path: "/search/post", body: []byte(`{"query":"go","filter":"invalid","offset":0,"limit":10}`)},
			{path: "/search/post", body: []byte(`{"query":"go","offset":-1,"limit":10}`)},
			{path: "/search/post", body: []byte(`{"query":"go","offset":0,"limit":51}`)},
		}

		for _, tc := range cases {
			logBuf.Reset()
			w := performSearchRequest(router, http.MethodPost, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "path=%s body=%s", tc.path, string(tc.body))

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-search-400", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertNoSearchSecretLeaks(t, logs, w.Body.String(), secrets)

			entries := parseSearchLogEntries(t, logs)
			var sawClientErr, sawAccess bool
			for _, entry := range entries {
				switch entry["message"] {
				case "http_client_error_response":
					sawClientErr = true
					assert.Equal(t, "debug", entry["level"])
					assert.Equal(t, "trace-search-400", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeInvalidPayload, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusBadRequest), entry[numan_log.LogKeyHTTPStatus])
				case "http_request_completed":
					sawAccess = true
					assert.Equal(t, "debug", entry["level"])
					assert.Equal(t, float64(http.StatusBadRequest), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawClientErr, "expected http_client_error_response debug log for %s", tc.path)
			assert.True(t, sawAccess, "expected http_request_completed debug log for %s", tc.path)
		}

		// Invalid string userID -> 400 CodeInvalidPayload across all 3 routes
		for _, path := range []string{"/search/autocomplete/tags", "/search/autocomplete/text", "/search/post"} {
			logBuf.Reset()
			rBadUID := buildSearchLoggingRouter("not-a-number", true, "trace-search-400-baduid", "", secrets)
			w := performSearchRequest(rBadUID, http.MethodPost, path, []byte(`{"query":"go","limit":10}`), secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "path=%s", path)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-search-400-baduid", resp.TraceID)
			assertNoSearchSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
		}
	})

	t.Run("401 missing or corrupt userID and JWT+HMAC middleware rejections emit warn logs without leaking secrets", func(t *testing.T) {
		routes := []string{"/search/autocomplete/tags", "/search/autocomplete/text", "/search/post"}
		for _, tc := range []struct {
			name      string
			userIDVal any
			hasUser   bool
			wantCode  string
		}{
			{name: "missing_uid", userIDVal: nil, hasUser: false, wantCode: numan_error.CodeUserIsNotIdentified},
			{name: "corrupt_uid", userIDVal: struct{}{}, hasUser: true, wantCode: numan_error.CodeUnauthorized},
		} {
			for _, path := range routes {
				logBuf.Reset()
				r := buildSearchLoggingRouter(tc.userIDVal, tc.hasUser, "trace-search-401-"+tc.name, "", secrets)
				w := performSearchRequest(r, http.MethodPost, path, []byte(`{"query":"go","limit":10}`), secrets)
				require.Equal(t, http.StatusUnauthorized, w.Code, "case=%s path=%s", tc.name, path)

				var resp numan_error.PublicErrorResponse
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
				assert.Equal(t, tc.wantCode, resp.Code)
				assert.Equal(t, "trace-search-401-"+tc.name, resp.TraceID)

				logs := logBuf.String()
				assertNoSearchSecretLeaks(t, logs, w.Body.String(), secrets)

				entries := parseSearchLogEntries(t, logs)
				var sawSecWarn, sawAccessWarn bool
				for _, entry := range entries {
					switch entry["message"] {
					case "http_security_error_response":
						sawSecWarn = true
						assert.Equal(t, "warn", entry["level"])
						assert.Equal(t, "trace-search-401-"+tc.name, entry[numan_log.LogKeyTraceID])
						assert.Equal(t, tc.wantCode, entry[numan_log.LogKeyErrorCode])
						assert.Equal(t, float64(http.StatusUnauthorized), entry[numan_log.LogKeyHTTPStatus])
					case "http_request_completed":
						sawAccessWarn = true
						assert.Equal(t, "warn", entry["level"])
						assert.Equal(t, float64(http.StatusUnauthorized), entry[numan_log.LogKeyHTTPStatus])
					}
				}
				assert.True(t, sawSecWarn, "expected http_security_error_response warn log for %s", path)
				assert.True(t, sawAccessWarn, "expected http_request_completed warn log for %s", path)
			}
		}

		// Real JWTMiddleware + HMACMiddleware pipeline mounted on all 3 search routes
		t.Setenv("JWT_SECRET", "unit_test_jwt_signing_key_search")
		validTokenObj := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"sub": int64(42),
			"dev": secrets.DeviceID,
			"exp": time.Now().Add(time.Hour).Unix(),
		})
		signedValidJWT, errSign := validTokenObj.SignedString([]byte("unit_test_jwt_signing_key_search"))
		require.NoError(t, errSign)

		require.NoError(t, cache_service.SetSessionInCache(context.Background(), auth_models.SessionsPayload{
			ID:                     8801,
			UserID:                 42,
			FirebaseInstallationID: secrets.DeviceID,
			CurrentSecret:          secrets.HMACSecret,
			ExpiresAt:              domain.NowMillis() + 3600000,
		}))

		secRouter := gin.New()
		secRouter.Use(middleware.AccessLogMiddleware())
		secRouter.Use(func(c *gin.Context) {
			c.Set(numan_log.LogKeyTraceID, "trace-search-mw-401")
			c.Request = c.Request.WithContext(numan_log.WithTraceID(c.Request.Context(), "trace-search-mw-401"))
			c.Next()
		})
		secGroup := secRouter.Group("/")
		secGroup.Use(middleware.JWTMiddleware())
		secGroup.Use(middleware.HMACMiddleware())
		secGroup.POST("/search/autocomplete/tags", search_handlers.AutocompleteTagHandler)
		secGroup.POST("/search/autocomplete/text", search_handlers.AutocompleteTextHandler)
		secGroup.POST("/search/post", search_handlers.SearchPostHandler)

		for _, path := range routes {
			// 1. Invalid sentinel JWT -> 401 INVALID_TOKEN
			logBuf.Reset()
			wInvalidJWT := performSearchRequest(secRouter, http.MethodPost, path, []byte(`{"query":"go","limit":10}`), secrets)
			require.Equal(t, http.StatusUnauthorized, wInvalidJWT.Code)
			var respJWT numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wInvalidJWT.Body.Bytes(), &respJWT))
			assert.Equal(t, numan_error.CodeInvalidToken, respJWT.Code)
			assert.Equal(t, "trace-search-mw-401", respJWT.TraceID)
			assertNoSearchSecretLeaks(t, logBuf.String(), wInvalidJWT.Body.String(), secrets)
			assert.NotContains(t, logBuf.String(), signedValidJWT)

			// 2. Valid JWT + invalid sentinel HMAC signature -> 401 INVALID_HMAC
			logBuf.Reset()
			reqBadHMAC := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(`{"query":"go","limit":10}`))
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
			assert.Equal(t, "trace-search-mw-401", respHMAC.TraceID)
			assertNoSearchSecretLeaks(t, logBuf.String(), wBadHMAC.Body.String(), secrets)
			assert.NotContains(t, logBuf.String(), signedValidJWT)
			assert.Contains(t, logBuf.String(), `"http_security_error_response"`)
		}
	})

	t.Run("403 and 404 security/route error logging emits structured logs without secret leaks", func(t *testing.T) {
		t.Setenv("WIREGUARD_SUBNET", "10.8.0.0/24")
		require.NoError(t, redis.UsersLite.SetObject(context.Background(), int64(3001), lite_models.UserLiteRequest{
			ID:       3001,
			Username: "non_admin_search",
			Grade:    variables.UserGradeUser,
		}))

		// Note: The 3 /search/* routes are user-scoped secured routes returning 200 empty arrays
		// on missing results. We verify 404 unmatched route access logging plus AdminGuard 403/404
		// structured security logging with the same logger/context contract.
		router := buildSearchLoggingRouter(int64(3001), true, "trace-search-403-404", "sess-search-403-404", secrets)
		adminProbe := router.Group("/admin")
		adminProbe.Use(middleware.AdminGuard())
		adminProbe.POST("/search/post", search_handlers.SearchPostHandler)

		// 1. Unmatched route -> 404 logged by AccessLogMiddleware
		logBuf.Reset()
		wUnmatched := performSearchRequest(router, http.MethodPost, "/search/unknown", []byte(`{}`), secrets)
		require.Equal(t, http.StatusNotFound, wUnmatched.Code)
		logs404 := logBuf.String()
		assertNoSearchSecretLeaks(t, logs404, wUnmatched.Body.String(), secrets)
		assert.Contains(t, logs404, `"http_request_completed"`)
		assert.Contains(t, logs404, `"route":"unmatched"`)
		assert.Contains(t, logs404, `"http_status":404`)

		// 2. Non-WireGuard IP on guarded route -> 404 stealth
		logBuf.Reset()
		reqNonWG := httptest.NewRequest(http.MethodPost, "/admin/search/post", bytes.NewBufferString(`{"query":"go"}`))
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
		assert.Equal(t, "trace-search-403-404", respStealth.TraceID)
		assertNoSearchSecretLeaks(t, logBuf.String(), wStealth.Body.String(), secrets)
		assert.Contains(t, logBuf.String(), `"http_client_error_response"`)

		// 3. WireGuard IP + non-admin caller -> 403 FORBIDDEN_ACCESS warn log
		logBuf.Reset()
		reqWG := httptest.NewRequest(http.MethodPost, "/admin/search/post", bytes.NewBufferString(`{"query":"go"}`))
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
		assert.Equal(t, "trace-search-403-404", respForbidden.TraceID)
		assertNoSearchSecretLeaks(t, logBuf.String(), wForbidden.Body.String(), secrets)

		var sawSecWarn bool
		for _, entry := range parseSearchLogEntries(t, logBuf.String()) {
			if entry["message"] == "http_security_error_response" {
				sawSecWarn = true
				assert.Equal(t, "warn", entry["level"])
				assert.Equal(t, "trace-search-403-404", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(3001), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeForbidden, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusForbidden), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawSecWarn, "expected http_security_error_response warn log on 403")
	})

	t.Run("500 Redis unavailable and PostgreSQL failure emit error logs with trace_id and user_id without leaks", func(t *testing.T) {
		// 1. PostgreSQL error containing internal DSN/password -> 500 DATABASE_ERROR sanitized HTTP body
		_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New(secrets.DBInternal)
		}, nil)
		defer dbCleanup()

		logBuf.Reset()
		rPG := buildSearchLoggingRouter(int64(42), true, "trace-search-500-pg", "sess-search-500-pg", secrets)
		wPG := performSearchRequest(rPG, http.MethodPost, "/search/post", []byte(`{"query":"golang","offset":0,"limit":10}`), secrets)
		require.Equal(t, http.StatusInternalServerError, wPG.Code, "body=%s", wPG.Body.String())

		var respPG numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wPG.Body.Bytes(), &respPG))
		assert.Equal(t, numan_error.CodeDatabaseError, respPG.Code)
		assert.Equal(t, "trace-search-500-pg", respPG.TraceID)
		assert.NotEmpty(t, respPG.Error)

		logsPG := logBuf.String()
		assertNoSearchSecretLeaks(t, logsPG, wPG.Body.String(), secrets)
		var sawPGErr, sawPGAccess bool
		for _, entry := range parseSearchLogEntries(t, logsPG) {
			switch entry["message"] {
			case "http_error_response":
				sawPGErr = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-search-500-pg", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeDatabaseError, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			case "http_request_completed":
				sawPGAccess = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawPGErr, "expected http_error_response error log on PG failure")
		assert.True(t, sawPGAccess, "expected http_request_completed error log on PG failure")

		// 2. Uninitialized PostgresDB -> 500 DATABASE_ERROR
		origDB := infradb.PostgresDB
		origReadDB := infradb.PostgresReadDB
		infradb.PostgresDB = nil
		infradb.PostgresReadDB = nil
		t.Cleanup(func() {
			infradb.PostgresDB = origDB
			infradb.PostgresReadDB = origReadDB
		})

		logBuf.Reset()
		wNilPG := performSearchRequest(rPG, http.MethodPost, "/search/post", []byte(`{"query":"golang","offset":0,"limit":10}`), secrets)
		require.Equal(t, http.StatusInternalServerError, wNilPG.Code)
		var respNilPG numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wNilPG.Body.Bytes(), &respNilPG))
		assert.Equal(t, numan_error.CodeDatabaseError, respNilPG.Code)
		assertNoSearchSecretLeaks(t, logBuf.String(), wNilPG.Body.String(), secrets)

		// 3. Redis unavailable across all 3 search endpoints -> 500 CACHE_ERROR
		restoreRedis := test.DisableTestRedis(t)
		defer restoreRedis()

		redisFailCases := []struct {
			path string
			body []byte
		}{
			{path: "/search/autocomplete/tags", body: []byte(`{"query":"go","offset":0,"limit":10}`)},
			{path: "/search/autocomplete/text", body: []byte(`{"query":"go","offset":0,"limit":10}`)},
			{path: "/search/post", body: []byte(`{"query":"","filter":"likes","offset":0,"limit":10}`)},
		}

		for _, tc := range redisFailCases {
			logBuf.Reset()
			rRedis := buildSearchLoggingRouter(int64(42), true, "trace-search-500-redis", "sess-search-500-redis", secrets)
			wRedis := performSearchRequest(rRedis, http.MethodPost, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusInternalServerError, wRedis.Code, "path=%s body=%s", tc.path, wRedis.Body.String())

			var respRedis numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wRedis.Body.Bytes(), &respRedis))
			assert.Equal(t, numan_error.CodeCacheError, respRedis.Code)
			assert.Equal(t, "trace-search-500-redis", respRedis.TraceID)
			assert.NotEmpty(t, respRedis.Error)

			logsRedis := logBuf.String()
			assertNoSearchSecretLeaks(t, logsRedis, wRedis.Body.String(), secrets)

			var sawErr, sawAccessErr, sawUsersPartialWarn, sawCommPartialWarn bool
			for _, entry := range parseSearchLogEntries(t, logsRedis) {
				switch entry["message"] {
				case "http_error_response":
					sawErr = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, "trace-search-500-redis", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(42), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeCacheError, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				case "http_request_completed":
					sawAccessErr = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				case "autocomplete_users_partial_failed":
					sawUsersPartialWarn = true
					assert.Equal(t, "warn", entry["level"])
				case "autocomplete_communities_partial_failed":
					sawCommPartialWarn = true
					assert.Equal(t, "warn", entry["level"])
				}
			}
			assert.True(t, sawErr, "expected http_error_response error log for %s", tc.path)
			assert.True(t, sawAccessErr, "expected http_request_completed error log for %s", tc.path)
			if tc.path == "/search/autocomplete/text" {
				assert.True(t, sawUsersPartialWarn, "expected autocomplete_users_partial_failed warn log")
				assert.True(t, sawCommPartialWarn, "expected autocomplete_communities_partial_failed warn log")
			}
		}
	})
}
