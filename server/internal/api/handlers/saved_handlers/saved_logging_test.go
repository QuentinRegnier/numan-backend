package saved_handlers_test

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

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/saved_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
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
	"github.com/golang-jwt/jwt/v5"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type savedTestSecrets struct {
	JWT        string
	HMACSig    string
	XSecret    string
	Password   string
	TOTP       string
	DeviceID   string
	DBInternal string
}

func defaultSavedTestSecrets() savedTestSecrets {
	return savedTestSecrets{
		JWT:        "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.SENTINEL_SAVED_JWT_PAYLOAD.sentinel_sig",
		HMACSig:    "deadbeef_SENTINEL_SAVED_HMAC_SIG_998877",
		XSecret:    "SENTINEL_SAVED_X_SECRET_RATCHET_XYZ_123",
		Password:   "SENTINEL_SAVED_PASSWORD_BCRYPT_HASH",
		TOTP:       "SENTINEL_SAVED_TOTP_BASE32_SECRET",
		DeviceID:   "SENTINEL_SAVED_FIREBASE_DEVICE_ID_001",
		DBInternal: "pq: password=SENTINEL_SAVED_DB_PASS host=10.0.0.99 sslmode=disable",
	}
}

type safeSavedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *safeSavedLogBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *safeSavedLogBuffer) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf.Reset()
}

func (s *safeSavedLogBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func captureSavedTestLogger(t *testing.T) *safeSavedLogBuffer {
	t.Helper()
	buf := &safeSavedLogBuffer{}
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

func buildSavedLoggingRouter(userIDVal any, hasUser bool, traceID string, secrets savedTestSecrets) *gin.Engine {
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
		c.Set("password_hash", secrets.Password)
		c.Set("totp_secret", secrets.TOTP)
		c.Next()
	})
	r.POST("/saved/get", saved_handlers.GetSavedPostsHandler)
	r.POST("/saved/set", saved_handlers.SavePostHandler)
	r.DELETE("/saved/delete", saved_handlers.UnsavePostHandler)
	return r
}

func performSavedLoggingRequest(r *gin.Engine, method, path string, body []byte, secrets savedTestSecrets) *httptest.ResponseRecorder {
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
	req.Header.Set("X-Timestamp", strconv.FormatInt(domain.TimeToSeconds(domain.NowTime()), 10))
	req.Header.Set("X-Secret", secrets.XSecret)
	req.Header.Set("X-Device-ID", secrets.DeviceID)
	req.Header.Set("X-Password-Hash", secrets.Password)
	req.Header.Set("X-TOTP-Secret", secrets.TOTP)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func assertSavedNoSecretLeaks(t *testing.T, logs string, respBody string, secrets savedTestSecrets) {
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
		"SENTINEL_SAVED_DB_PASS",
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

func parseSavedLogEntries(t *testing.T, rawLogs string) []map[string]any {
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

func TestSavedHandlers_NominalWriteBehindAndStructuredLogging(t *testing.T) {
	fakeRedis := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	logBuf := captureSavedTestLogger(t)
	secrets := defaultSavedTestSecrets()

	ctx := context.Background()
	now := domain.NowTime().UTC()
	nowMs := domain.TimeToMillis(now)

	const (
		callerID    int64 = 5101
		callerL3ID  int64 = 5102
		authorID    int64 = 5201
		blockedByID int64 = 5202
		postID      int64 = 6101
		blockedPost int64 = 6102
	)

	seedSavedPostAndUser(t, callerID, authorID, postID)
	require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
		ID: callerL3ID, Username: "l3_saver", Grade: variables.UserGradeUser, TrustScore: 0.90,
	}))
	require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
		ID: blockedByID, Username: "blocking_author", Grade: variables.UserGradeUser, TrustScore: 0.90,
	}))
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID:         blockedPost,
		UserID:     blockedByID,
		Content:    "Blocked author secret post",
		Visibility: variables.PostVisibilityAll,
		CreatedAt:  nowMs,
		UpdatedAt:  nowMs,
	}))
	require.NoError(t, cache_service.UpdateRelationState(ctx, blockedByID, callerID, variables.RelationStateBlocked, nowMs))

	_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "func_load_saved_posts_keyset") && len(args) >= 1 && args[0].Value == callerL3ID {
			return test.NewMockRows(
				[]string{"id", "user_id", "post_id", "created_at"},
				[][]driver.Value{
					{int64(88001), callerL3ID, postID, nowMs},
				},
			), nil
		}
		return test.NewMockRows([]string{"id", "user_id", "post_id", "created_at"}, nil), nil
	}, nil)
	t.Cleanup(dbCleanup)

	router := buildSavedLoggingRouter(callerID, true, "trace-saved-nominal-200", secrets)

	// 1. POST /saved/set -> 200 OK + L1 ZSET + Write-Behind ActionCreate TargetAll
	wSet := performSavedLoggingRequest(router, http.MethodPost, "/saved/set", []byte(`{"post_id":6101}`), secrets)
	require.Equal(t, http.StatusOK, wSet.Code, "body=%s", wSet.Body.String())
	assert.Contains(t, wSet.Body.String(), `"operation":"SAVE_ADD"`)

	// Idempotent re-save returns 200 OK (saved_handlers uses upsert semantics, no 409 conflict)
	wSetIdem := performSavedLoggingRequest(router, http.MethodPost, "/saved/set", []byte(`{"post_id":6101}`), secrets)
	require.Equal(t, http.StatusOK, wSetIdem.Code, "body=%s", wSetIdem.Body.String())

	idsAfterSet, err := object_cache_service.GetSavedPostIDs(ctx, callerID, 0, 10)
	require.NoError(t, err)
	assert.Contains(t, idsAfterSet, postID)

	// Seed a blocked-author saved post to confirm /saved/get enforces visibility filtering cleanly
	require.NoError(t, object_cache_service.AddSavedToZSET(ctx, callerID, blockedPost, float64(nowMs+10)))

	// 2. POST /saved/get (L1 hit) -> 200 OK + hydrated post + blocked post filtered inline
	wGet := performSavedLoggingRequest(router, http.MethodPost, "/saved/get", []byte(`{"limit":20,"offset":0}`), secrets)
	require.Equal(t, http.StatusOK, wGet.Code, "body=%s", wGet.Body.String())

	var out []post_models.GetPostOutput
	require.NoError(t, json.Unmarshal(wGet.Body.Bytes(), &out))
	require.Len(t, out, 2)
	assert.NotContains(t, wGet.Body.String(), "Blocked author secret post")

	// 3. DELETE /saved/delete -> 200 OK + L1 ZSET removal + Write-Behind ActionDelete TargetAll
	wDel := performSavedLoggingRequest(router, http.MethodDelete, "/saved/delete", []byte(`{"post_id":6101}`), secrets)
	require.Equal(t, http.StatusOK, wDel.Code, "body=%s", wDel.Body.String())
	assert.Contains(t, wDel.Body.String(), `"operation":"SAVE_REMOVE"`)

	idsAfterDel, err := object_cache_service.GetSavedPostIDs(ctx, callerID, 0, 10)
	require.NoError(t, err)
	assert.NotContains(t, idsAfterDel, postID)

	// 4. POST /saved/get (L1/L2 miss -> L3 Postgres fallback + L1/L2 auto-heal Write-Behind ActionUpdate TargetMongo)
	routerL3 := buildSavedLoggingRouter(callerL3ID, true, "trace-saved-nominal-200", secrets)
	wGetL3 := performSavedLoggingRequest(routerL3, http.MethodPost, "/saved/get", []byte(`{"limit":20,"offset":0}`), secrets)
	require.Equal(t, http.StatusOK, wGetL3.Code, "body=%s", wGetL3.Body.String())

	var outL3 []post_models.GetPostOutput
	require.NoError(t, json.Unmarshal(wGetL3.Body.Bytes(), &outL3))
	require.Len(t, outL3, 1)
	assert.Equal(t, postID, outL3[0].PostID)

	healedIDs, err := object_cache_service.GetSavedPostIDs(ctx, callerL3ID, 0, 10)
	require.NoError(t, err)
	assert.Contains(t, healedIDs, postID)

	// Verify all expected Write-Behind EntitySaved events in request_cache:q:*
	require.Eventually(t, func() bool {
		events := test.ReadWriteBehindEvents(t, fakeRedis)
		var sawCreate, sawDelete, sawL2Heal bool
		for _, evt := range events {
			if evt.Type != repoRedis.EntitySaved {
				continue
			}
			pMap, ok := evt.Payload.(map[string]any)
			if !ok {
				continue
			}
			postNum, okPost := pMap["post_id"].(json.Number)
			userNum, okUser := pMap["user_id"].(json.Number)
			if !okPost || !okUser {
				continue
			}
			pid, _ := postNum.Int64()
			uid, _ := userNum.Int64()
			switch {
			case uid == callerID && pid == postID && evt.Action == repoRedis.ActionCreate && evt.Targets == repoRedis.TargetAll:
				sawCreate = true
			case uid == callerID && pid == postID && evt.Action == repoRedis.ActionDelete && evt.Targets == repoRedis.TargetAll:
				sawDelete = true
			case uid == callerL3ID && pid == postID && evt.Action == repoRedis.ActionUpdate && evt.Targets == repoRedis.TargetMongo:
				sawL2Heal = true
			}
		}
		return sawCreate && sawDelete && sawL2Heal
	}, 2*time.Second, 20*time.Millisecond, "expected EntitySaved Create, Delete, and L2-heal Update events in request_cache:q:*")

	// Verify structured access logs and zero secret leaks
	logs := logBuf.String()
	allBodies := wSet.Body.String() + wSetIdem.Body.String() + wGet.Body.String() + wDel.Body.String() + wGetL3.Body.String()
	assertSavedNoSecretLeaks(t, logs, allBodies, secrets)

	entries := parseSavedLogEntries(t, logs)
	routesSeen := map[string]bool{}
	for _, entry := range entries {
		if entry["message"] == "http_request_completed" {
			assert.Equal(t, "info", entry["level"])
			assert.Equal(t, "trace-saved-nominal-200", entry[numan_log.LogKeyTraceID])
			assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			assert.NotNil(t, entry[numan_log.LogKeyLatency])
			if route, ok := entry[numan_log.LogKeyRoute].(string); ok {
				routesSeen[route] = true
			}
		}
	}
	assert.True(t, routesSeen["/saved/set"])
	assert.True(t, routesSeen["/saved/get"])
	assert.True(t, routesSeen["/saved/delete"])
}

func TestSavedHandlers_ErrorPathsAndZeroSecretLeaks(t *testing.T) {
	fakeRedis := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	logBuf := captureSavedTestLogger(t)
	secrets := defaultSavedTestSecrets()

	const (
		callerID    int64 = 5301
		authorID    int64 = 5302
		validPostID int64 = 6301
	)
	seedSavedPostAndUser(t, callerID, authorID, validPostID)

	t.Run("400 validation and userID format errors emit debug logs with trace_id and user_id", func(t *testing.T) {
		router := buildSavedLoggingRouter(callerID, true, "trace-saved-400", secrets)
		cases := []struct {
			method string
			path   string
			body   []byte
		}{
			{method: http.MethodPost, path: "/saved/get", body: []byte(`{bad-json`)},
			{method: http.MethodPost, path: "/saved/get", body: []byte(`{"limit":500,"offset":0}`)},
			{method: http.MethodPost, path: "/saved/get", body: []byte(`{"limit":10,"offset":-1}`)},
			{method: http.MethodPost, path: "/saved/get", body: []byte(`{"limit":10,"before_id":0}`)},
			{method: http.MethodPost, path: "/saved/set", body: []byte(`{bad-json`)},
			{method: http.MethodPost, path: "/saved/set", body: []byte(`{}`)},
			{method: http.MethodPost, path: "/saved/set", body: []byte(`{"post_id":-5}`)},
			{method: http.MethodDelete, path: "/saved/delete", body: []byte(`{bad-json`)},
			{method: http.MethodDelete, path: "/saved/delete", body: []byte(`{}`)},
			{method: http.MethodDelete, path: "/saved/delete", body: []byte(`{"post_id":-1}`)},
		}

		for _, tc := range cases {
			logBuf.Reset()
			w := performSavedLoggingRequest(router, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "method=%s path=%s body=%s resp=%s", tc.method, tc.path, string(tc.body), w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-saved-400", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertSavedNoSecretLeaks(t, logs, w.Body.String(), secrets)

			var sawClientErr, sawAccess bool
			for _, entry := range parseSavedLogEntries(t, logs) {
				if entry["message"] == "http_client_error_response" {
					sawClientErr = true
					assert.Equal(t, "debug", entry["level"])
					assert.Equal(t, "trace-saved-400", entry[numan_log.LogKeyTraceID])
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
			assert.True(t, sawClientErr, "expected http_client_error_response for %s %s", tc.method, tc.path)
			assert.True(t, sawAccess, "expected http_request_completed for %s %s", tc.method, tc.path)
		}

		// Invalid string userID -> 400 CodeInvalidPayload across all 3 handlers
		badStrRouter := buildSavedLoggingRouter("not-a-number", true, "trace-saved-400-uid", secrets)
		for _, tc := range []struct {
			method string
			path   string
			body   []byte
		}{
			{method: http.MethodPost, path: "/saved/get", body: []byte(`{"limit":10}`)},
			{method: http.MethodPost, path: "/saved/set", body: []byte(`{"post_id":6301}`)},
			{method: http.MethodDelete, path: "/saved/delete", body: []byte(`{"post_id":6301}`)},
		} {
			logBuf.Reset()
			w := performSavedLoggingRequest(badStrRouter, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-saved-400-uid", resp.TraceID)
			assertSavedNoSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
		}

		// Non-positive int64 userID (0) -> service returns 400 CodeInvalidPayload across all 3 handlers
		zeroUIDRouter := buildSavedLoggingRouter(int64(0), true, "trace-saved-400-zerouid", secrets)
		for _, tc := range []struct {
			method string
			path   string
			body   []byte
		}{
			{method: http.MethodPost, path: "/saved/get", body: []byte(`{"limit":10}`)},
			{method: http.MethodPost, path: "/saved/set", body: []byte(`{"post_id":6301}`)},
			{method: http.MethodDelete, path: "/saved/delete", body: []byte(`{"post_id":6301}`)},
		} {
			logBuf.Reset()
			w := performSavedLoggingRequest(zeroUIDRouter, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-saved-400-zerouid", resp.TraceID)
			assertSavedNoSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
		}
	})

	t.Run("401 missing or corrupt userID and JWT/HMAC middleware rejections emit warn logs without secret leak", func(t *testing.T) {
		routes := []struct {
			method string
			path   string
			body   []byte
		}{
			{method: http.MethodPost, path: "/saved/get", body: []byte(`{"limit":10}`)},
			{method: http.MethodPost, path: "/saved/set", body: []byte(`{"post_id":6301}`)},
			{method: http.MethodDelete, path: "/saved/delete", body: []byte(`{"post_id":6301}`)},
		}

		for _, tc := range routes {
			// Missing userID -> CodeUserIsNotIdentified
			logBuf.Reset()
			unauthRouter := buildSavedLoggingRouter(nil, false, "trace-saved-401-missing", secrets)
			wMissing := performSavedLoggingRequest(unauthRouter, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusUnauthorized, wMissing.Code)

			var respMissing numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wMissing.Body.Bytes(), &respMissing))
			assert.Equal(t, numan_error.CodeUserIsNotIdentified, respMissing.Code)
			assert.Equal(t, "trace-saved-401-missing", respMissing.TraceID)

			logsMissing := logBuf.String()
			assertSavedNoSecretLeaks(t, logsMissing, wMissing.Body.String(), secrets)

			var sawSecWarn, sawAccessWarn bool
			for _, entry := range parseSavedLogEntries(t, logsMissing) {
				if entry["message"] == "http_security_error_response" {
					sawSecWarn = true
					assert.Equal(t, "warn", entry["level"])
					assert.Equal(t, "trace-saved-401-missing", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, numan_error.CodeUserIsNotIdentified, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusUnauthorized), entry[numan_log.LogKeyHTTPStatus])
				}
				if entry["message"] == "http_request_completed" {
					sawAccessWarn = true
					assert.Equal(t, "warn", entry["level"])
					assert.Equal(t, float64(http.StatusUnauthorized), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawSecWarn, "expected http_security_error_response on 401 for %s %s", tc.method, tc.path)
			assert.True(t, sawAccessWarn, "expected warn http_request_completed on 401 for %s %s", tc.method, tc.path)

			// Corrupt userID type -> CodeUnauthorized
			logBuf.Reset()
			corruptRouter := buildSavedLoggingRouter(struct{}{}, true, "trace-saved-401-corrupt", secrets)
			wCorrupt := performSavedLoggingRequest(corruptRouter, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusUnauthorized, wCorrupt.Code)

			var respCorrupt numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wCorrupt.Body.Bytes(), &respCorrupt))
			assert.Equal(t, numan_error.CodeUnauthorized, respCorrupt.Code)
			assert.Equal(t, "trace-saved-401-corrupt", respCorrupt.TraceID)
			assertSavedNoSecretLeaks(t, logBuf.String(), wCorrupt.Body.String(), secrets)
		}

		// Real JWTMiddleware + HMACMiddleware rejection paths -> 401 without leaking JWT, HMAC secret, or DeviceID
		t.Setenv("JWT_SECRET", "test-saved-jwt-signing-secret")
		nowSec := domain.TimeToSeconds(domain.NowTime())
		require.NoError(t, cache_service.SetSessionInCache(context.Background(), auth_models.SessionsPayload{
			ID:                     77001,
			UserID:                 callerID,
			MasterToken:            "sentinel-master-token",
			FirebaseInstallationID: secrets.DeviceID,
			CurrentSecret:          secrets.XSecret,
			CreatedAt:              domain.NowMillis(),
			ExpiresAt:              domain.NowMillis() + 3600_000,
		}))

		validJWT, errSign := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"sub": callerID,
			"dev": secrets.DeviceID,
			"exp": nowSec + 3600,
		}).SignedString([]byte("test-saved-jwt-signing-secret"))
		require.NoError(t, errSign)

		secRouter := gin.New()
		secRouter.Use(middleware.AccessLogMiddleware())
		secRouter.Use(func(c *gin.Context) {
			c.Set(numan_log.LogKeyTraceID, "trace-saved-401-mw")
			c.Request = c.Request.WithContext(numan_log.WithTraceID(c.Request.Context(), "trace-saved-401-mw"))
			c.Next()
		})
		secRouter.Use(middleware.JWTMiddleware())
		secRouter.Use(middleware.HMACMiddleware())
		secRouter.POST("/saved/set", saved_handlers.SavePostHandler)

		// Invalid JWT -> 401 CodeInvalidToken
		logBuf.Reset()
		wBadJWT := performSavedLoggingRequest(secRouter, http.MethodPost, "/saved/set", []byte(`{"post_id":6301}`), secrets)
		require.Equal(t, http.StatusUnauthorized, wBadJWT.Code)
		assertSavedNoSecretLeaks(t, logBuf.String(), wBadJWT.Body.String(), secrets)

		// Valid JWT + invalid HMAC signature -> 401 CodeInvalidHMAC
		logBuf.Reset()
		validJWTSecrets := secrets
		validJWTSecrets.JWT = validJWT
		wBadHMAC := performSavedLoggingRequest(secRouter, http.MethodPost, "/saved/set", []byte(`{"post_id":6301}`), validJWTSecrets)
		require.Equal(t, http.StatusUnauthorized, wBadHMAC.Code)
		var respBadHMAC numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wBadHMAC.Body.Bytes(), &respBadHMAC))
		assert.Equal(t, numan_error.CodeInvalidHMAC, respBadHMAC.Code)
		assertSavedNoSecretLeaks(t, logBuf.String(), wBadHMAC.Body.String(), validJWTSecrets)
		assertSavedNoSecretLeaks(t, logBuf.String(), wBadHMAC.Body.String(), secrets)
	})

	t.Run("404 missing post in Object Cache emits debug logs without secret leak", func(t *testing.T) {
		router := buildSavedLoggingRouter(callerID, true, "trace-saved-404", secrets)
		cases := []struct {
			method string
			path   string
			body   []byte
		}{
			{method: http.MethodPost, path: "/saved/set", body: []byte(`{"post_id":999991}`)},
			{method: http.MethodDelete, path: "/saved/delete", body: []byte(`{"post_id":999992}`)},
		}

		for _, tc := range cases {
			logBuf.Reset()
			w := performSavedLoggingRequest(router, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusNotFound, w.Code)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeNotFound, resp.Code)
			assert.Equal(t, "trace-saved-404", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertSavedNoSecretLeaks(t, logs, w.Body.String(), secrets)

			var sawNotFoundLog bool
			for _, entry := range parseSavedLogEntries(t, logs) {
				if entry["message"] == "http_client_error_response" {
					sawNotFoundLog = true
					assert.Equal(t, "debug", entry["level"])
					assert.Equal(t, "trace-saved-404", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeNotFound, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusNotFound), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawNotFoundLog, "expected http_client_error_response on 404 for %s %s", tc.method, tc.path)
		}
	})

	t.Run("500 internal Redis Write-Behind and Postgres L3 errors sanitize HTTP response and log error with trace_id and user_id", func(t *testing.T) {
		_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New(secrets.DBInternal)
		}, nil)
		t.Cleanup(dbCleanup)

		router := buildSavedLoggingRouter(callerID, true, "trace-saved-500", secrets)

		// 1. POST /saved/get L1/L2 miss -> L3 Postgres failure -> 500 CodeDatabaseError
		logBuf.Reset()
		wGet500 := performSavedLoggingRequest(router, http.MethodPost, "/saved/get", []byte(`{"limit":10,"offset":0}`), secrets)
		require.Equal(t, http.StatusInternalServerError, wGet500.Code, "body=%s", wGet500.Body.String())

		var respGet500 numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wGet500.Body.Bytes(), &respGet500))
		assert.Equal(t, numan_error.CodeDatabaseError, respGet500.Code)
		assert.Equal(t, "trace-saved-500", respGet500.TraceID)
		assert.NotEmpty(t, respGet500.Error)

		logsGet500 := logBuf.String()
		assertSavedNoSecretLeaks(t, logsGet500, wGet500.Body.String(), secrets)

		var sawErrLog, sawAccessErr bool
		for _, entry := range parseSavedLogEntries(t, logsGet500) {
			if entry["message"] == "http_error_response" {
				sawErrLog = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-saved-500", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeDatabaseError, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			}
			if entry["message"] == "http_request_completed" {
				sawAccessErr = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-saved-500", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawErrLog, "expected http_error_response on 500 for POST /saved/get")
		assert.True(t, sawAccessErr, "expected error http_request_completed on 500 for POST /saved/get")

		// 2. POST /saved/set and DELETE /saved/delete Write-Behind EnqueueDB failure -> 500 CodeInternalError
		fakeRedis.SetFailCmd("RPUSH", numan_error.New(secrets.DBInternal))
		t.Cleanup(func() {
			fakeRedis.SetFailCmd("RPUSH", nil)
		})

		for _, tc := range []struct {
			method string
			path   string
		}{
			{method: http.MethodPost, path: "/saved/set"},
			{method: http.MethodDelete, path: "/saved/delete"},
		} {
			logBuf.Reset()
			w := performSavedLoggingRequest(router, tc.method, tc.path, []byte(`{"post_id":6301}`), secrets)
			require.Equal(t, http.StatusInternalServerError, w.Code, "method=%s path=%s body=%s", tc.method, tc.path, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInternalError, resp.Code)
			assert.Equal(t, "trace-saved-500", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertSavedNoSecretLeaks(t, logs, w.Body.String(), secrets)

			var sawQueueErr, sawHTTPErr, sawAccess bool
			for _, entry := range parseSavedLogEntries(t, logs) {
				switch entry["message"] {
				case "saved_toggle_enqueue_failed", "interaction_event_enqueue_failed":
					sawQueueErr = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, numan_log.DepRedis, entry[numan_log.LogKeyDependency])
					assert.Equal(t, float64(validPostID), entry[numan_log.LogKeyPostID])
					assert.Equal(t, "trace-saved-500", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
				case "http_error_response":
					sawHTTPErr = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, numan_error.CodeInternalError, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				case "http_request_completed":
					sawAccess = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawQueueErr, "expected saved_toggle_enqueue_failed log for %s %s", tc.method, tc.path)
			assert.True(t, sawHTTPErr, "expected http_error_response log for %s %s", tc.method, tc.path)
			assert.True(t, sawAccess, "expected error http_request_completed log for %s %s", tc.method, tc.path)
		}
	})
}
