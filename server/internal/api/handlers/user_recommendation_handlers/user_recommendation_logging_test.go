package user_recommendation_handlers_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/user_recommendation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_recommendation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/user_recommendation_service"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type userRecoTestSecrets struct {
	JWT        string
	JWTSecret  string
	HMACSig    string
	HMACSecret string
	Password   string
	TOTP       string
	DeviceID   string
	DBInternal string
}

func defaultUserRecoTestSecrets() userRecoTestSecrets {
	return userRecoTestSecrets{
		JWT:        "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.SENTINEL_USER_RECO_JWT.sig",
		JWTSecret:  "SENTINEL_USER_RECO_JWT_SIGNING_SECRET",
		HMACSig:    "deadbeefcafebabe_SENTINEL_USER_RECO_HMAC_SIG",
		HMACSecret: "SENTINEL_USER_RECO_HMAC_SECRET_DO_NOT_LOG",
		Password:   "SENTINEL_USER_RECO_PASSWORD_HASH_BCRYPT",
		TOTP:       "SENTINEL_USER_RECO_TOTP_BASE32_SECRET",
		DeviceID:   "SENTINEL_USER_RECO_FIREBASE_DEVICE_ID",
		DBInternal: "postgres://numan:SENTINEL_DB_SECRET@10.0.0.99:5432/numan",
	}
}

type safeUserRecoLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *safeUserRecoLogBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *safeUserRecoLogBuffer) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf.Reset()
}

func (s *safeUserRecoLogBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func captureUserRecoLogger(t *testing.T) *safeUserRecoLogBuffer {
	t.Helper()
	buf := &safeUserRecoLogBuffer{}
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

func buildUserRecoLoggingRouter(userIDVal any, hasUser bool, traceID, sessionID string, secrets userRecoTestSecrets) *gin.Engine {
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
	r.POST("/users/recommendations", user_recommendation_handlers.GetUserRecommendationsHandler)
	r.POST("/users/recommendations/force", user_recommendation_handlers.ForceUserRecommendationsHandler)
	r.POST("/users/recommendations/skips", user_recommendation_handlers.SkipUserRecommendationHandler)
	return r
}

func performUserRecoRequest(r *gin.Engine, path string, body []byte, secrets userRecoTestSecrets) *httptest.ResponseRecorder {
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

func assertNoUserRecoSecretLeaks(t *testing.T, logs, respBody string, secrets userRecoTestSecrets) {
	t.Helper()
	for _, secret := range []string{
		secrets.JWT,
		secrets.JWTSecret,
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
		"struct {}",
		"invalid character",
		"clé 'userID' introuvable",
		"redis.UsersLang",
		"redis.CuckooUserRecoSkips",
		"recommendation redis collection",
		"sql:",
		"mongo:",
	} {
		assert.NotContains(t, respBody, internalLeak, "HTTP response must never leak internal detail %q", internalLeak)
	}
}

func parseUserRecoJSONLogs(t *testing.T, raw string) []map[string]any {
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

func signUserRecoHMAC(method, path, ts string, body []byte, secret string) string {
	strToSign := security.BuildStringToSign(method, path, ts, string(body))
	h := hmac.New(sha256.New, []byte(secret))
	_, _ = h.Write([]byte(strToSign))
	return hex.EncodeToString(h.Sum(nil))
}

func TestUserRecommendationHandlers_NominalPaths_LoggingAndWriteBehind(t *testing.T) {
	srv := test.SetupTestRedis(t)
	defer test.ResetCollections()()
	mongo.UserRecoSkips = nil

	ctx := context.Background()
	logBuf := captureUserRecoLogger(t)
	secrets := defaultUserRecoTestSecrets()

	t.Run("POST /users/recommendations cache hit 200 emits info access log without write-behind or secret leaks", func(t *testing.T) {
		const callerID = int64(3100)
		seedHandlerTestUser(t, ctx, callerID, "caller_3100")
		seedHandlerTestUser(t, ctx, 3101, "reco_3101")
		seedHandlerTestUser(t, ctx, 3102, "reco_3102")
		require.NoError(t, user_recommendation_service.GenerateUserRecommendations(ctx, callerID))

		logBuf.Reset()
		r := buildUserRecoLoggingRouter(callerID, true, "trace-ureco-hit-200", "sess-ureco-hit", secrets)
		w := performUserRecoRequest(r, "/users/recommendations", []byte(`{"sort":"global","limit":20}`), secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out user_recommendation_models.GetUserRecommendationsOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		require.Len(t, out.Users, 2)
		assert.Equal(t, int64(3101), out.Users[0].User.ID)
		assert.Equal(t, int64(3102), out.Users[1].User.ID)

		events := test.ReadWriteBehindEvents(t, srv)
		assert.Empty(t, events, "cache hit must not enqueue Write-Behind job")

		logs := logBuf.String()
		assertNoUserRecoSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseUserRecoJSONLogs(t, logs)
		var sawAccess bool
		for _, e := range entries {
			if e["message"] == "http_request_completed" {
				sawAccess = true
				assert.Equal(t, "info", e["level"])
				assert.Equal(t, "trace-ureco-hit-200", e[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), e[numan_log.LogKeyUserID])
				assert.Equal(t, "sess-ureco-hit", e[numan_log.LogKeySessionID])
				assert.Equal(t, http.MethodPost, e[numan_log.LogKeyMethod])
				assert.Equal(t, "/users/recommendations", e[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), e[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccess, "expected http_request_completed structured log")
	})

	t.Run("POST /users/recommendations cache miss enqueues Write-Behind generate job", func(t *testing.T) {
		const missCallerID = int64(3200)
		logBuf.Reset()

		r := buildUserRecoLoggingRouter(missCallerID, true, "trace-ureco-miss-200", "sess-ureco-miss", secrets)
		w := performUserRecoRequest(r, "/users/recommendations", []byte(`{"sort":"aff","limit":10}`), secrets)
		require.Equal(t, http.StatusOK, w.Code)

		var out user_recommendation_models.GetUserRecommendationsOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Empty(t, out.Users)

		events := test.ReadWriteBehindEvents(t, srv)
		var sawCacheMissJob bool
		for _, evt := range events {
			if evt.ID == missCallerID &&
				evt.Type == redis.EntityUserRecommendation &&
				evt.Action == redis.ActionGenerateUserRecommendations &&
				evt.Targets == redis.TargetWorker {
				rawPayload, errMarshal := json.Marshal(evt.Payload)
				require.NoError(t, errMarshal)
				var payload user_recommendation_models.GenerateUserRecommendationsJobPayload
				require.NoError(t, json.Unmarshal(rawPayload, &payload))
				if !payload.Force && payload.TriggeredBy == "cache_miss" && payload.UserID == missCallerID {
					sawCacheMissJob = true
				}
			}
		}
		assert.True(t, sawCacheMissJob, "expected Write-Behind cache_miss generate job in request_cache:q:*")
		assertNoUserRecoSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
	})

	t.Run("POST /users/recommendations/force 200 acquires compute lock, enqueues Write-Behind force job, and logs cleanly", func(t *testing.T) {
		const forceCallerID = int64(3300)
		seedHandlerTestUser(t, ctx, forceCallerID, "caller_3300")
		seedHandlerTestUser(t, ctx, 3301, "reco_3301")
		require.NoError(t, user_recommendation_service.GenerateUserRecommendations(ctx, forceCallerID))

		logBuf.Reset()
		r := buildUserRecoLoggingRouter(forceCallerID, true, "trace-ureco-force-200", "sess-ureco-force", secrets)
		w := performUserRecoRequest(r, "/users/recommendations/force", []byte(`{"sort":"geo","limit":5}`), secrets)
		require.Equal(t, http.StatusOK, w.Code)

		hasLock, errLock := cache_service.HasUserRecoComputeLock(ctx, forceCallerID)
		require.NoError(t, errLock)
		assert.True(t, hasLock, "expected compute lock to be acquired on /force")

		events := test.ReadWriteBehindEvents(t, srv)
		var sawForceJob bool
		for _, evt := range events {
			if evt.ID == forceCallerID &&
				evt.Type == redis.EntityUserRecommendation &&
				evt.Action == redis.ActionGenerateUserRecommendations &&
				evt.Targets == redis.TargetWorker {
				rawPayload, errMarshal := json.Marshal(evt.Payload)
				require.NoError(t, errMarshal)
				var payload user_recommendation_models.GenerateUserRecommendationsJobPayload
				require.NoError(t, json.Unmarshal(rawPayload, &payload))
				if payload.Force && payload.TriggeredBy == "http_force" && payload.UserID == forceCallerID {
					sawForceJob = true
				}
			}
		}
		assert.True(t, sawForceJob, "expected Write-Behind http_force generate job in request_cache:q:*")

		logs := logBuf.String()
		assertNoUserRecoSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseUserRecoJSONLogs(t, logs)
		var sawAccess bool
		for _, e := range entries {
			if e["message"] == "http_request_completed" {
				sawAccess = true
				assert.Equal(t, "info", e["level"])
				assert.Equal(t, "trace-ureco-force-200", e[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(forceCallerID), e[numan_log.LogKeyUserID])
				assert.Equal(t, "sess-ureco-force", e[numan_log.LogKeySessionID])
				assert.Equal(t, "/users/recommendations/force", e[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), e[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccess, "expected http_request_completed log on /force")
	})

	t.Run("POST /users/recommendations/skips 200 updates Cuckoo L1, removes from ZSETs, enqueues Mongo Write-Behind, and logs cleanly", func(t *testing.T) {
		const skipCallerID = int64(3400)
		const skippedID = int64(3401)
		seedHandlerTestUser(t, ctx, skipCallerID, "caller_3400")
		seedHandlerTestUser(t, ctx, skippedID, "skipped_3401")
		seedHandlerTestUser(t, ctx, 3402, "kept_3402")
		require.NoError(t, user_recommendation_service.GenerateUserRecommendations(ctx, skipCallerID))

		logBuf.Reset()
		r := buildUserRecoLoggingRouter(skipCallerID, true, "trace-ureco-skip-200", "sess-ureco-skip", secrets)
		w := performUserRecoRequest(r, "/users/recommendations/skips", []byte(`{"skipped_user_id":3401}`), secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out user_recommendation_models.SkipUserRecommendationOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, "ok", out.Status)
		assert.Equal(t, skippedID, out.SkippedUserID)

		// Verify immediate L1 ZSET removal + Cuckoo filter inclusion
		idsAfter, hitAfter, errIDs := cache_service.GetUserRecommendationIDs(ctx, skipCallerID, "global", 20)
		require.NoError(t, errIDs)
		assert.True(t, hitAfter)
		assert.NotContains(t, idsAfter, skippedID)

		filtered, errCuckoo := cache_service.FilterOutSkippedCandidates(ctx, skipCallerID, []int64{skippedID, 3402})
		require.NoError(t, errCuckoo)
		assert.NotContains(t, filtered, skippedID)
		assert.Contains(t, filtered, int64(3402))

		// Verify Write-Behind Mongo event enqueued in request_cache:q:*
		events := test.ReadWriteBehindEvents(t, srv)
		var sawSkipEvent bool
		for _, evt := range events {
			if evt.ID == skipCallerID &&
				evt.Type == redis.EntityUserRecoSkip &&
				evt.Action == redis.ActionCreate &&
				evt.Targets == redis.TargetMongo {
				rawPayload, errMarshal := json.Marshal(evt.Payload)
				require.NoError(t, errMarshal)
				var skipPayload user_recommendation_models.UserRecoSkipPayload
				require.NoError(t, json.Unmarshal(rawPayload, &skipPayload))
				if skipPayload.UserID == skipCallerID && skipPayload.SkippedUserID == skippedID {
					sawSkipEvent = true
				}
			}
		}
		assert.True(t, sawSkipEvent, "expected Write-Behind EntityUserRecoSkip event in request_cache:q:*")

		logs := logBuf.String()
		assertNoUserRecoSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseUserRecoJSONLogs(t, logs)
		var sawAccess bool
		for _, e := range entries {
			if e["message"] == "http_request_completed" {
				sawAccess = true
				assert.Equal(t, "info", e["level"])
				assert.Equal(t, "trace-ureco-skip-200", e[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(skipCallerID), e[numan_log.LogKeyUserID])
				assert.Equal(t, "sess-ureco-skip", e[numan_log.LogKeySessionID])
				assert.Equal(t, "/users/recommendations/skips", e[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), e[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccess, "expected http_request_completed log on /skips")
	})
}

func TestUserRecommendationHandlers_ErrorPaths_StructuredLoggingAndZeroSecretLeaks(t *testing.T) {
	srv := test.SetupTestRedis(t)
	defer test.ResetCollections()()
	mongo.UserRecoSkips = nil

	logBuf := captureUserRecoLogger(t)
	secrets := defaultUserRecoTestSecrets()

	t.Run("401 auth context and JWT/HMAC middleware errors emit warn logs without leaking secrets", func(t *testing.T) {
		routes := []struct {
			path string
			body []byte
		}{
			{path: "/users/recommendations", body: []byte(`{}`)},
			{path: "/users/recommendations/force", body: []byte(`{}`)},
			{path: "/users/recommendations/skips", body: []byte(`{"skipped_user_id":901}`)},
		}

		for _, rt := range routes {
			// 1. Missing userID -> 401 USER_NOT_IDENTIFIED
			logBuf.Reset()
			rMissing := buildUserRecoLoggingRouter(nil, false, "trace-ureco-401-missing", "sess-unauth", secrets)
			wMissing := performUserRecoRequest(rMissing, rt.path, rt.body, secrets)
			require.Equal(t, http.StatusUnauthorized, wMissing.Code)
			var respMissing numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wMissing.Body.Bytes(), &respMissing))
			assert.Equal(t, numan_error.CodeUserIsNotIdentified, respMissing.Code)
			assert.Equal(t, "trace-ureco-401-missing", respMissing.TraceID)
			assertNoUserRecoSecretLeaks(t, logBuf.String(), wMissing.Body.String(), secrets)

			var sawSecWarn, sawAccessWarn bool
			for _, e := range parseUserRecoJSONLogs(t, logBuf.String()) {
				if e["message"] == "http_security_error_response" {
					sawSecWarn = true
					assert.Equal(t, "warn", e["level"])
					assert.Equal(t, "trace-ureco-401-missing", e[numan_log.LogKeyTraceID])
					assert.Equal(t, numan_error.CodeUserIsNotIdentified, e[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusUnauthorized), e[numan_log.LogKeyHTTPStatus])
				}
				if e["message"] == "http_request_completed" {
					sawAccessWarn = true
					assert.Equal(t, "warn", e["level"])
					assert.Equal(t, float64(http.StatusUnauthorized), e[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawSecWarn, "expected http_security_error_response warn log on %s", rt.path)
			assert.True(t, sawAccessWarn, "expected http_request_completed warn log on %s", rt.path)

			// 2. Non-positive userID (0) -> 401 UNAUTHORIZED from service
			logBuf.Reset()
			rZero := buildUserRecoLoggingRouter(int64(0), true, "trace-ureco-401-zero", "sess-zero", secrets)
			wZero := performUserRecoRequest(rZero, rt.path, rt.body, secrets)
			require.Equal(t, http.StatusUnauthorized, wZero.Code)
			var respZero numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wZero.Body.Bytes(), &respZero))
			assert.Equal(t, numan_error.CodeUnauthorized, respZero.Code)
			assert.Equal(t, "trace-ureco-401-zero", respZero.TraceID)
			assertNoUserRecoSecretLeaks(t, logBuf.String(), wZero.Body.String(), secrets)

			// 3. Corrupt userID type -> 401 UNAUTHORIZED
			logBuf.Reset()
			rCorrupt := buildUserRecoLoggingRouter(struct{}{}, true, "trace-ureco-401-corrupt", "sess-corrupt", secrets)
			wCorrupt := performUserRecoRequest(rCorrupt, rt.path, rt.body, secrets)
			require.Equal(t, http.StatusUnauthorized, wCorrupt.Code)
			var respCorrupt numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wCorrupt.Body.Bytes(), &respCorrupt))
			assert.Equal(t, numan_error.CodeUnauthorized, respCorrupt.Code)
			assertNoUserRecoSecretLeaks(t, logBuf.String(), wCorrupt.Body.String(), secrets)
		}

		// 4. Real JWTMiddleware + HMACMiddleware rejection with sentinel secrets -> 401 without secret leaks
		t.Setenv("JWT_SECRET", secrets.JWTSecret)
		ctx := context.Background()
		const authUserID = int64(3500)
		require.NoError(t, cache_service.SetSessionInCache(ctx, auth_models.SessionsPayload{
			ID:                     777,
			UserID:                 authUserID,
			FirebaseInstallationID: secrets.DeviceID,
			CurrentSecret:          secrets.HMACSecret,
		}))

		token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"sub": authUserID,
			"dev": secrets.DeviceID,
			"exp": float64(domain.NowTime().Add(time.Hour).Unix()),
		})
		signedJWT, errJWT := token.SignedString([]byte(secrets.JWTSecret))
		require.NoError(t, errJWT)

		rSec := gin.New()
		rSec.Use(middleware.AccessLogMiddleware())
		rSec.Use(func(c *gin.Context) {
			c.Set(numan_log.LogKeyTraceID, "trace-ureco-mw-401")
			c.Request = c.Request.WithContext(numan_log.WithTraceID(c.Request.Context(), "trace-ureco-mw-401"))
			c.Next()
		})
		rSec.Use(middleware.JWTMiddleware())
		rSec.Use(middleware.HMACMiddleware())
		rSec.POST("/users/recommendations", user_recommendation_handlers.GetUserRecommendationsHandler)

		// Bad HMAC signature -> 401 INVALID_HMAC
		logBuf.Reset()
		ts := fmt.Sprintf("%d", domain.TimeToSeconds(domain.NowTime()))
		reqBadHMAC := httptest.NewRequest(http.MethodPost, "/users/recommendations", bytes.NewBufferString(`{}`))
		reqBadHMAC.Header.Set("Content-Type", "application/json")
		reqBadHMAC.Header.Set("Authorization", "Bearer "+signedJWT)
		reqBadHMAC.Header.Set("X-Timestamp", ts)
		reqBadHMAC.Header.Set("X-Signature", secrets.HMACSig)
		wBadHMAC := httptest.NewRecorder()
		rSec.ServeHTTP(wBadHMAC, reqBadHMAC)
		require.Equal(t, http.StatusUnauthorized, wBadHMAC.Code)

		var respHMAC numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wBadHMAC.Body.Bytes(), &respHMAC))
		assert.Equal(t, numan_error.CodeInvalidHMAC, respHMAC.Code)
		assert.Equal(t, "trace-ureco-mw-401", respHMAC.TraceID)

		logsHMAC := logBuf.String()
		assert.NotContains(t, logsHMAC, signedJWT)
		assert.NotContains(t, wBadHMAC.Body.String(), signedJWT)
		assertNoUserRecoSecretLeaks(t, logsHMAC, wBadHMAC.Body.String(), secrets)

		// Valid JWT + valid HMAC through full middleware chain -> 200 OK, zero secret leaks
		logBuf.Reset()
		validBody := []byte(`{"sort":"global","limit":5}`)
		validSig := signUserRecoHMAC(http.MethodPost, "/users/recommendations", ts, validBody, secrets.HMACSecret)
		reqOK := httptest.NewRequest(http.MethodPost, "/users/recommendations", bytes.NewReader(validBody))
		reqOK.Header.Set("Content-Type", "application/json")
		reqOK.Header.Set("Authorization", "Bearer "+signedJWT)
		reqOK.Header.Set("X-Timestamp", ts)
		reqOK.Header.Set("X-Signature", validSig)
		wOK := httptest.NewRecorder()
		rSec.ServeHTTP(wOK, reqOK)
		require.Equal(t, http.StatusOK, wOK.Code)
		assert.NotContains(t, logBuf.String(), signedJWT)
		assert.NotContains(t, logBuf.String(), validSig)
		assertNoUserRecoSecretLeaks(t, logBuf.String(), wOK.Body.String(), secrets)
	})

	t.Run("400 validation and self-skip errors emit debug logs with trace_id and user_id without leaks", func(t *testing.T) {
		const callerID = int64(3600)
		router := buildUserRecoLoggingRouter(callerID, true, "trace-ureco-400", "sess-ureco-400", secrets)

		cases := []struct {
			path string
			body []byte
		}{
			{path: "/users/recommendations", body: []byte(`{malformed`)},
			{path: "/users/recommendations", body: []byte(`{"sort":"invalid","limit":10}`)},
			{path: "/users/recommendations", body: []byte(`{"sort":"global","limit":-1}`)},
			{path: "/users/recommendations", body: []byte(`{"sort":"global","limit":51}`)},
			{path: "/users/recommendations/force", body: []byte(`{"sort":"unknown"}`)},
			{path: "/users/recommendations/force", body: []byte(`{"limit":99}`)},
			{path: "/users/recommendations/skips", body: []byte(`{malformed`)},
			{path: "/users/recommendations/skips", body: []byte(`{"skipped_user_id":0}`)},
			{path: "/users/recommendations/skips", body: []byte(`{"skipped_user_id":-7}`)},
			{path: "/users/recommendations/skips", body: []byte(`{"skipped_user_id":3600}`)},
		}

		for _, tc := range cases {
			logBuf.Reset()
			w := performUserRecoRequest(router, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "path=%s body=%s", tc.path, string(tc.body))

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-ureco-400", resp.TraceID)
			assert.NotEmpty(t, resp.Error)
			assertNoUserRecoSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)

			var sawDebug bool
			for _, e := range parseUserRecoJSONLogs(t, logBuf.String()) {
				if e["message"] == "http_client_error_response" {
					sawDebug = true
					assert.Equal(t, "debug", e["level"])
					assert.Equal(t, "trace-ureco-400", e[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(callerID), e[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeInvalidPayload, e[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusBadRequest), e[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawDebug, "expected http_client_error_response debug log on %s", tc.path)
		}

		// Invalid string userID -> 400 INVALID_PAYLOAD
		logBuf.Reset()
		rBadStr := buildUserRecoLoggingRouter("not-a-number", true, "trace-ureco-400-uid", "sess-badstr", secrets)
		wBadStr := performUserRecoRequest(rBadStr, "/users/recommendations", []byte(`{}`), secrets)
		require.Equal(t, http.StatusBadRequest, wBadStr.Code)
		assertNoUserRecoSecretLeaks(t, logBuf.String(), wBadStr.Body.String(), secrets)
	})

	t.Run("500 Redis unavailable emits error log with trace_id and user_id without leaking secrets or internal details", func(t *testing.T) {
		restoreRedis := test.DisableTestRedis(t)
		defer restoreRedis()

		const callerID = int64(3700)
		router := buildUserRecoLoggingRouter(callerID, true, "trace-ureco-500-nil", "sess-ureco-500", secrets)

		for _, tc := range []struct {
			path string
			body []byte
		}{
			{path: "/users/recommendations", body: []byte(`{"sort":"global","limit":10}`)},
			{path: "/users/recommendations/force", body: []byte(`{"sort":"geo","limit":10}`)},
			{path: "/users/recommendations/skips", body: []byte(`{"skipped_user_id":3701}`)},
		} {
			logBuf.Reset()
			w := performUserRecoRequest(router, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusInternalServerError, w.Code, "path=%s body=%s", tc.path, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeCacheError, resp.Code)
			assert.Equal(t, "trace-ureco-500-nil", resp.TraceID)
			assert.NotEmpty(t, resp.Error)
			assertNoUserRecoSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)

			var sawErrLog, sawAccessErr bool
			for _, e := range parseUserRecoJSONLogs(t, logBuf.String()) {
				if e["message"] == "http_error_response" {
					sawErrLog = true
					assert.Equal(t, "error", e["level"])
					assert.Equal(t, "trace-ureco-500-nil", e[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(callerID), e[numan_log.LogKeyUserID])
					assert.Equal(t, "sess-ureco-500", e[numan_log.LogKeySessionID])
					assert.Equal(t, numan_error.CodeCacheError, e[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusInternalServerError), e[numan_log.LogKeyHTTPStatus])
				}
				if e["message"] == "http_request_completed" {
					sawAccessErr = true
					assert.Equal(t, "error", e["level"])
					assert.Equal(t, float64(http.StatusInternalServerError), e[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawErrLog, "expected http_error_response error log on %s", tc.path)
			assert.True(t, sawAccessErr, "expected http_request_completed error log on %s", tc.path)
		}
	})

	t.Run("500 Redis command error masks internal DSN and Write-Behind enqueue failure logs structured warn/error", func(t *testing.T) {
		const callerID = int64(3800)
		router := buildUserRecoLoggingRouter(callerID, true, "trace-ureco-cmd-fail", "sess-ureco-fail", secrets)

		// 1. EXISTS command fails with sentinel DSN string -> 500 CodeCacheError without leaking DSN to HTTP response
		srv.SetFailCmd("EXISTS", numan_error.New(secrets.DBInternal))
		logBuf.Reset()
		wExistsFail := performUserRecoRequest(router, "/users/recommendations", []byte(`{"sort":"global","limit":10}`), secrets)
		srv.SetFailCmd("EXISTS", nil)

		require.Equal(t, http.StatusInternalServerError, wExistsFail.Code)
		var respFail numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wExistsFail.Body.Bytes(), &respFail))
		assert.Equal(t, numan_error.CodeCacheError, respFail.Code)
		assert.Equal(t, "trace-ureco-cmd-fail", respFail.TraceID)
		assert.NotContains(t, wExistsFail.Body.String(), secrets.DBInternal)
		assert.NotContains(t, logBuf.String(), secrets.JWT)
		assert.NotContains(t, logBuf.String(), secrets.HMACSecret)

		// 2. RPUSH failure on /skips (Cuckoo succeeds, Write-Behind enqueue fails) -> logs user_reco_skip_enqueue_failed error
		srv.SetFailCmd("RPUSH", numan_error.New("simulated redis rpush queue failure"))
		logBuf.Reset()
		wSkipQueueFail := performUserRecoRequest(router, "/users/recommendations/skips", []byte(`{"skipped_user_id":3801}`), secrets)
		srv.SetFailCmd("RPUSH", nil)

		require.Equal(t, http.StatusOK, wSkipQueueFail.Code)
		logsSkipFail := logBuf.String()
		assertNoUserRecoSecretLeaks(t, logsSkipFail, wSkipQueueFail.Body.String(), secrets)

		var sawSkipEnqueueErr bool
		for _, e := range parseUserRecoJSONLogs(t, logsSkipFail) {
			if e["message"] == "user_reco_skip_enqueue_failed" {
				sawSkipEnqueueErr = true
				assert.Equal(t, "error", e["level"])
				assert.Equal(t, numan_log.DepRedis, e[numan_log.LogKeyDependency])
				assert.Equal(t, "trace-ureco-cmd-fail", e[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), e[numan_log.LogKeyUserID])
				assert.Equal(t, float64(3801), e[numan_log.LogKeyTargetUserID])
				assert.Equal(t, numan_log.ActionSync, e[numan_log.LogKeyAction])
			}
		}
		assert.True(t, sawSkipEnqueueErr, "expected user_reco_skip_enqueue_failed error log when RPUSH fails")

		// 3. RPUSH failure on /force (lock acquired, Write-Behind enqueue fails) -> logs user_reco_force_enqueue_failed warn
		srv.SetFailCmd("RPUSH", numan_error.New("simulated redis rpush force failure"))
		logBuf.Reset()
		wForceQueueFail := performUserRecoRequest(router, "/users/recommendations/force", []byte(`{"sort":"global","limit":5}`), secrets)
		srv.SetFailCmd("RPUSH", nil)

		require.Equal(t, http.StatusOK, wForceQueueFail.Code)
		logsForceFail := logBuf.String()
		assertNoUserRecoSecretLeaks(t, logsForceFail, wForceQueueFail.Body.String(), secrets)

		var sawForceEnqueueWarn bool
		for _, e := range parseUserRecoJSONLogs(t, logsForceFail) {
			if e["message"] == "user_reco_force_enqueue_failed" {
				sawForceEnqueueWarn = true
				assert.Equal(t, "warn", e["level"])
				assert.Equal(t, numan_log.DepRedis, e[numan_log.LogKeyDependency])
				assert.Equal(t, "trace-ureco-cmd-fail", e[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), e[numan_log.LogKeyUserID])
			}
		}
		assert.True(t, sawForceEnqueueWarn, "expected user_reco_force_enqueue_failed warn log when RPUSH fails")
	})
}
