package report_handlers_test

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

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/report_handlers"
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
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type reportTestSecrets struct {
	JWT        string
	HMACSig    string
	HMACSecret string
	Password   string
	TOTPSecret string
	DeviceID   string
	DBInternal string
}

func defaultReportTestSecrets() reportTestSecrets {
	return reportTestSecrets{
		JWT:        "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.SENTINEL_REPORT_JWT_PAYLOAD.sentinel_sig",
		HMACSig:    "deadbeefcafebabe_SENTINEL_REPORT_HMAC_SIG_998877",
		HMACSecret: "SENTINEL_REPORT_HMAC_SECRET_DO_NOT_LOG_123456",
		Password:   "SENTINEL_REPORT_PASSWORD_HASH_BCRYPT",
		TOTPSecret: "SENTINEL_REPORT_TOTP_BASE32_SECRET",
		DeviceID:   "SENTINEL_REPORT_FIREBASE_DEVICE_ID_987654",
		DBInternal: "pq: password=SENTINEL_DB_PASS host=10.0.0.99",
	}
}

type safeReportLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeReportLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeReportLogBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func (b *safeReportLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureReportTestLogger(t *testing.T) *safeReportLogBuffer {
	t.Helper()
	buf := &safeReportLogBuffer{}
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

func buildReportLoggingRouter(userIDVal any, hasUser bool, traceID, sessionID string, withTrustScore bool, secrets reportTestSecrets) *gin.Engine {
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

	if withTrustScore {
		r.POST("/report", middleware.TrustScoreMiddleware(), report_handlers.CreateReportHandler)
	} else {
		r.POST("/report", report_handlers.CreateReportHandler)
	}
	return r
}

func performReportRequest(r *gin.Engine, path string, body []byte, secrets reportTestSecrets) *httptest.ResponseRecorder {
	var reader *bytes.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(http.MethodPost, path, reader)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+secrets.JWT)
	req.Header.Set("X-Signature", secrets.HMACSig)
	req.Header.Set("X-Secret", secrets.HMACSecret)
	req.Header.Set("X-Timestamp", "1700000000")
	req.Header.Set("X-Device-ID", secrets.DeviceID)
	req.Header.Set("X-Password-Hash", secrets.Password)
	req.Header.Set("X-TOTP-Secret", secrets.TOTPSecret)
	req.RemoteAddr = "198.51.100.25:41234"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func assertReportNoSecretLeaks(t *testing.T, logs string, respBody string, secrets reportTestSecrets) {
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
		"redis core client not initialized",
		"clé 'userID' introuvable",
		"struct {}",
	} {
		assert.NotContains(t, respBody, internalLeak, "HTTP response must never leak internal detail %q", internalLeak)
	}
}

func parseReportLogEntries(t *testing.T, raw string) []map[string]any {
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

func TestReportHandlers_NominalStructuredLoggingAndWriteBehind(t *testing.T) {
	mr := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	logBuf := captureReportTestLogger(t)
	secrets := defaultReportTestSecrets()
	ctx := context.Background()

	require.NoError(t, repoRedis.UsersLite.SetObject(ctx, int64(4201), lite_models.UserLiteRequest{
		ID:         4201,
		Username:   "standard_reporter",
		TrustScore: 0.65,
	}))
	require.NoError(t, repoRedis.UsersLite.SetObject(ctx, int64(4202), lite_models.UserLiteRequest{
		ID:         4202,
		Username:   "vip_reporter",
		TrustScore: 0.92,
	}))
	require.NoError(t, repoRedis.UsersLite.SetObject(ctx, int64(4203), lite_models.UserLiteRequest{
		ID:         4203,
		Username:   "low_trust_author",
		TrustScore: 0.20,
	}))
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID:         5001,
		UserID:     4203,
		Content:    "Post to report",
		Visibility: variables.PostVisibilityAll,
	}))

	t.Run("200 OK nominal report with TrustScoreMiddleware emits info access log and enqueues write-behind", func(t *testing.T) {
		logBuf.Reset()
		r := buildReportLoggingRouter(int64(4201), true, "trace-rep-200", "sess-rep-200", true, secrets)
		w := performReportRequest(r, "/report", []byte(`{"target_type":0,"target_ids":[5001],"category":1,"reason":"spam"}`), secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.Contains(t, w.Body.String(), "Votre signalement a été pris en compte")

		events := test.ReadWriteBehindEvents(t, mr)
		var sawReportEvent bool
		for _, evt := range events {
			if evt.Type == repoRedis.EntityReport && evt.Action == repoRedis.ActionCreate && evt.Targets == repoRedis.TargetPostgres {
				sawReportEvent = true
			}
		}
		assert.True(t, sawReportEvent, "expected Write-Behind EntityReport ADD event in request_cache:q:*")

		logs := logBuf.String()
		assertReportNoSecretLeaks(t, logs, w.Body.String(), secrets)
		entries := parseReportLogEntries(t, logs)
		var sawAccessLog bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawAccessLog = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-rep-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(4201), entry[numan_log.LogKeyUserID])
				assert.Equal(t, "sess-rep-200", entry[numan_log.LogKeySessionID])
				assert.Equal(t, http.MethodPost, entry[numan_log.LogKeyMethod])
				assert.Equal(t, "/report", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccessLog, "expected http_request_completed info log")
	})

	t.Run("200 OK high-impact VIP report triggers preventive shadowban info log without secret leaks", func(t *testing.T) {
		logBuf.Reset()
		r := buildReportLoggingRouter(int64(4202), true, "trace-rep-shadowban-200", "sess-rep-vip", true, secrets)
		w := performReportRequest(r, "/report", []byte(`{"target_type":0,"target_ids":[5001],"category":8,"reason":"illegal content"}`), secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		updatedPost, errPost := object_cache_service.GetPostFromObjectCache(ctx, 5001)
		require.NoError(t, errPost)
		assert.Equal(t, variables.PostVisibilityQuarantine, updatedPost.Visibility)

		logs := logBuf.String()
		assertReportNoSecretLeaks(t, logs, w.Body.String(), secrets)
		entries := parseReportLogEntries(t, logs)
		var sawShadowbanLog, sawAccessLog bool
		for _, entry := range entries {
			switch entry["message"] {
			case "preventive_shadowban_applied":
				sawShadowbanLog = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-rep-shadowban-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(4202), entry[numan_log.LogKeyUserID])
				assert.Equal(t, float64(5001), entry[numan_log.LogKeyPostID])
				assert.Equal(t, numan_log.ActionUpdate, entry[numan_log.LogKeyAction])
			case "http_request_completed":
				sawAccessLog = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawShadowbanLog, "expected preventive_shadowban_applied info log")
		assert.True(t, sawAccessLog, "expected http_request_completed info log")
	})

	t.Run("200 OK duplicate report by same reporter is idempotent (no 409 conflict)", func(t *testing.T) {
		logBuf.Reset()
		r := buildReportLoggingRouter(int64(4201), true, "trace-rep-idem-200", "sess-rep-idem", true, secrets)
		w := performReportRequest(r, "/report", []byte(`{"target_type":0,"target_ids":[5001],"category":1,"reason":"duplicate check"}`), secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assertReportNoSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
	})
}

func TestReportHandlers_ErrorPathsAndStructuredLogging_NoSecretLeaks(t *testing.T) {
	mr := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	logBuf := captureReportTestLogger(t)
	secrets := defaultReportTestSecrets()

	t.Run("400 Bad Request validation errors emit debug logs with trace_id and user_id and no Redis mutations", func(t *testing.T) {
		mrFlush := test.SetupTestRedis(t)
		_ = mrFlush
		router := buildReportLoggingRouter(int64(4201), true, "trace-rep-400", "sess-rep-400", false, secrets)
		tooLongReason := strings.Repeat("a", 1001)
		tooLongBody, errMarshal := json.Marshal(map[string]any{
			"target_type": 0,
			"target_ids":  []int64{101},
			"category":    1,
			"reason":      tooLongReason,
		})
		require.NoError(t, errMarshal)

		cases := []struct {
			name string
			body []byte
		}{
			{name: "malformed_json", body: []byte(`{malformed`)},
			{name: "empty_json", body: []byte(`{}`)},
			{name: "negative_target_id", body: []byte(`{"target_type":0,"target_ids":[-1],"category":1,"reason":"spam"}`)},
			{name: "invalid_category", body: []byte(`{"target_type":0,"target_ids":[101],"category":999}`)},
			{name: "invalid_target_type", body: []byte(`{"target_type":4,"target_ids":[101],"category":1}`)},
			{name: "reason_too_long", body: tooLongBody},
		}

		for _, tc := range cases {
			logBuf.Reset()
			w := performReportRequest(router, "/report", tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "case=%s body=%s", tc.name, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-rep-400", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertReportNoSecretLeaks(t, logs, w.Body.String(), secrets)

			entries := parseReportLogEntries(t, logs)
			var sawClientErr, sawAccess bool
			for _, entry := range entries {
				switch entry["message"] {
				case "http_client_error_response":
					sawClientErr = true
					assert.Equal(t, "debug", entry["level"])
					assert.Equal(t, "trace-rep-400", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(4201), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeInvalidPayload, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusBadRequest), entry[numan_log.LogKeyHTTPStatus])
				case "http_request_completed":
					sawAccess = true
					assert.Equal(t, "debug", entry["level"])
					assert.Equal(t, float64(http.StatusBadRequest), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawClientErr, "expected http_client_error_response for %s", tc.name)
			assert.True(t, sawAccess, "expected http_request_completed for %s", tc.name)
		}

		assert.Empty(t, test.ReadWriteBehindEvents(t, mrFlush), "400 requests must not enqueue write-behind events")

		// Invalid string userID in context -> 400 INVALID_PAYLOAD
		logBuf.Reset()
		rBadStr := buildReportLoggingRouter("not-a-number", true, "trace-rep-400-baduid", "sess-rep-baduid", false, secrets)
		wBadStr := performReportRequest(rBadStr, "/report", []byte(`{"target_type":0,"target_ids":[101],"category":1}`), secrets)
		require.Equal(t, http.StatusBadRequest, wBadStr.Code)
		var respBadStr numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wBadStr.Body.Bytes(), &respBadStr))
		assert.Equal(t, numan_error.CodeInvalidPayload, respBadStr.Code)
		assert.Equal(t, "trace-rep-400-baduid", respBadStr.TraceID)
		assertReportNoSecretLeaks(t, logBuf.String(), wBadStr.Body.String(), secrets)
	})

	t.Run("401 Unauthorized context and JWT/HMAC middleware errors emit warn logs without leaking secrets", func(t *testing.T) {
		// 1. Missing userID -> 401 USER_NOT_IDENTIFIED
		logBuf.Reset()
		rMissing := buildReportLoggingRouter(nil, false, "trace-rep-401-missing", "sess-rep-401", false, secrets)
		wMissing := performReportRequest(rMissing, "/report", []byte(`{"target_type":0,"target_ids":[101],"category":1}`), secrets)
		require.Equal(t, http.StatusUnauthorized, wMissing.Code)
		var respMissing numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wMissing.Body.Bytes(), &respMissing))
		assert.Equal(t, numan_error.CodeUserIsNotIdentified, respMissing.Code)
		assert.Equal(t, "trace-rep-401-missing", respMissing.TraceID)
		assertReportNoSecretLeaks(t, logBuf.String(), wMissing.Body.String(), secrets)
		assert.Contains(t, logBuf.String(), `"message":"http_security_error_response"`)
		assert.Contains(t, logBuf.String(), `"level":"warn"`)
		assert.Contains(t, logBuf.String(), `"error_code":"USER_NOT_IDENTIFIED"`)

		// 2. Corrupt userID -> 401 UNAUTHORIZED
		logBuf.Reset()
		rCorrupt := buildReportLoggingRouter(struct{}{}, true, "trace-rep-401-corrupt", "sess-rep-401", false, secrets)
		wCorrupt := performReportRequest(rCorrupt, "/report", []byte(`{"target_type":0,"target_ids":[101],"category":1}`), secrets)
		require.Equal(t, http.StatusUnauthorized, wCorrupt.Code)
		var respCorrupt numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wCorrupt.Body.Bytes(), &respCorrupt))
		assert.Equal(t, numan_error.CodeUnauthorized, respCorrupt.Code)
		assert.Equal(t, "trace-rep-401-corrupt", respCorrupt.TraceID)
		assertReportNoSecretLeaks(t, logBuf.String(), wCorrupt.Body.String(), secrets)

		// 3. Non-positive callerID (0) -> 401 UNAUTHORIZED in SubmitReport
		logBuf.Reset()
		rZero := buildReportLoggingRouter(int64(0), true, "trace-rep-401-zero", "sess-rep-401", false, secrets)
		wZero := performReportRequest(rZero, "/report", []byte(`{"target_type":0,"target_ids":[101],"category":1}`), secrets)
		require.Equal(t, http.StatusUnauthorized, wZero.Code)
		var respZero numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wZero.Body.Bytes(), &respZero))
		assert.Equal(t, numan_error.CodeUnauthorized, respZero.Code)
		assert.Equal(t, "trace-rep-401-zero", respZero.TraceID)
		assertReportNoSecretLeaks(t, logBuf.String(), wZero.Body.String(), secrets)

		// 4. Full secured middleware chain (JWTMiddleware + HMACMiddleware) rejecting invalid JWT & invalid HMAC without leaking sentinel secrets
		t.Setenv("JWT_SECRET", "unit_test_jwt_signing_key_do_not_leak")
		_ = test.SetupTestRedis(t)
		require.NoError(t, cache_service.SetSessionInCache(context.Background(), auth_models.SessionsPayload{
			ID:                     7701,
			UserID:                 4201,
			FirebaseInstallationID: secrets.DeviceID,
			CurrentSecret:          secrets.HMACSecret,
			CreatedAt:              domain.NowMillis(),
			ExpiresAt:              domain.NowMillis() + 600000,
		}))
		validJWT, errJWT := pkg.GenerateToken(4201, secrets.DeviceID, 300)
		require.NoError(t, errJWT)

		secRouter := gin.New()
		secRouter.Use(middleware.AccessLogMiddleware())
		secRouter.Use(func(c *gin.Context) {
			c.Set(numan_log.LogKeyTraceID, "trace-rep-401-mw")
			c.Request = c.Request.WithContext(numan_log.WithTraceID(c.Request.Context(), "trace-rep-401-mw"))
			c.Next()
		})
		secRouter.POST("/report", middleware.JWTMiddleware(), middleware.HMACMiddleware(), middleware.TrustScoreMiddleware(), report_handlers.CreateReportHandler)

		// 4a. Invalid JWT (uses sentinel JWT string)
		logBuf.Reset()
		wBadJWT := performReportRequest(secRouter, "/report", []byte(`{"target_type":0,"target_ids":[101],"category":1}`), secrets)
		require.Equal(t, http.StatusUnauthorized, wBadJWT.Code)
		var respBadJWT numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wBadJWT.Body.Bytes(), &respBadJWT))
		assert.Equal(t, numan_error.CodeInvalidToken, respBadJWT.Code)
		assert.Equal(t, "trace-rep-401-mw", respBadJWT.TraceID)
		assertReportNoSecretLeaks(t, logBuf.String(), wBadJWT.Body.String(), secrets)

		// 4b. Valid JWT + invalid HMAC signature (uses sentinel HMACSig + HMACSecret in Redis session)
		logBuf.Reset()
		reqBadHMAC := httptest.NewRequest(http.MethodPost, "/report", bytes.NewBufferString(`{"target_type":0,"target_ids":[101],"category":1}`))
		reqBadHMAC.Header.Set("Content-Type", "application/json")
		reqBadHMAC.Header.Set("Authorization", "Bearer "+validJWT)
		reqBadHMAC.Header.Set("X-Signature", secrets.HMACSig)
		reqBadHMAC.Header.Set("X-Timestamp", strconv.FormatInt(domain.TimeToSeconds(domain.NowTime()), 10))
		wBadHMAC := httptest.NewRecorder()
		secRouter.ServeHTTP(wBadHMAC, reqBadHMAC)
		require.Equal(t, http.StatusUnauthorized, wBadHMAC.Code, "body=%s", wBadHMAC.Body.String())
		var respBadHMAC numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wBadHMAC.Body.Bytes(), &respBadHMAC))
		assert.Equal(t, numan_error.CodeInvalidHMAC, respBadHMAC.Code)
		assert.Equal(t, "trace-rep-401-mw", respBadHMAC.TraceID)
		assertReportNoSecretLeaks(t, logBuf.String(), wBadHMAC.Body.String(), secrets)
		assert.NotContains(t, logBuf.String(), validJWT)
	})

	t.Run("403 Forbidden via TrustScoreMiddleware (HardBan and SteganoBan) emits warn logs with trace_id and user_id", func(t *testing.T) {
		mr403 := test.SetupTestRedis(t)
		ctx := context.Background()

		// 1. SteganoBanlist hit -> 403 STEGANO_IDENTITY_BANNED
		require.NoError(t, repoRedis.SteganoBanlist.SAdd(ctx, "global", "4301"))
		logBuf.Reset()
		rStegano := buildReportLoggingRouter(int64(4301), true, "trace-rep-403-stegano", "sess-rep-403", true, secrets)
		wStegano := performReportRequest(rStegano, "/report", []byte(`{"target_type":0,"target_ids":[101],"category":1}`), secrets)
		require.Equal(t, http.StatusForbidden, wStegano.Code)
		var respStegano numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wStegano.Body.Bytes(), &respStegano))
		assert.Equal(t, numan_error.CodeSteganoBanned, respStegano.Code)
		assert.Equal(t, "trace-rep-403-stegano", respStegano.TraceID)
		assertReportNoSecretLeaks(t, logBuf.String(), wStegano.Body.String(), secrets)

		// 2. Hard-banned TrustScore == 0 -> 403 USER_BANNED
		require.NoError(t, repoRedis.UsersLite.SetObject(ctx, int64(4302), lite_models.UserLiteRequest{
			ID:         4302,
			Username:   "hard_banned_user",
			TrustScore: 0.0,
		}))
		logBuf.Reset()
		rHardBan := buildReportLoggingRouter(int64(4302), true, "trace-rep-403-hardban", "sess-rep-403", true, secrets)
		wHardBan := performReportRequest(rHardBan, "/report", []byte(`{"target_type":0,"target_ids":[101],"category":1}`), secrets)
		require.Equal(t, http.StatusForbidden, wHardBan.Code)
		var respHardBan numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wHardBan.Body.Bytes(), &respHardBan))
		assert.Equal(t, numan_error.CodeUserBanned, respHardBan.Code)
		assert.Equal(t, "trace-rep-403-hardban", respHardBan.TraceID)

		logs := logBuf.String()
		assertReportNoSecretLeaks(t, logs, wHardBan.Body.String(), secrets)
		entries := parseReportLogEntries(t, logs)
		var sawSecWarn, sawAccessWarn bool
		for _, entry := range entries {
			switch entry["message"] {
			case "http_security_error_response":
				sawSecWarn = true
				assert.Equal(t, "warn", entry["level"])
				assert.Equal(t, "trace-rep-403-hardban", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(4302), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeUserBanned, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusForbidden), entry[numan_log.LogKeyHTTPStatus])
			case "http_request_completed":
				sawAccessWarn = true
				assert.Equal(t, "warn", entry["level"])
				assert.Equal(t, float64(http.StatusForbidden), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawSecWarn, "expected http_security_error_response warn log")
		assert.True(t, sawAccessWarn, "expected http_request_completed warn log")
		assert.Empty(t, test.ReadWriteBehindEvents(t, mr403))
	})

	t.Run("404 Not Found on TrustScoreMiddleware missing user L1/L2/L3 emits debug log without secret leaks", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		_, cleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)
		defer cleanup()

		logBuf.Reset()
		r := buildReportLoggingRouter(int64(999404), true, "trace-rep-404", "sess-rep-404", true, secrets)
		w := performReportRequest(r, "/report", []byte(`{"target_type":0,"target_ids":[101],"category":1}`), secrets)
		require.Equal(t, http.StatusNotFound, w.Code, "body=%s", w.Body.String())

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeNotFound, resp.Code)
		assert.Equal(t, "trace-rep-404", resp.TraceID)
		assert.NotEmpty(t, resp.Error)

		logs := logBuf.String()
		assertReportNoSecretLeaks(t, logs, w.Body.String(), secrets)
		entries := parseReportLogEntries(t, logs)
		var sawClientErr bool
		for _, entry := range entries {
			if entry["message"] == "http_client_error_response" {
				sawClientErr = true
				assert.Equal(t, "debug", entry["level"])
				assert.Equal(t, "trace-rep-404", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(999404), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeNotFound, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusNotFound), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawClientErr, "expected http_client_error_response debug log for 404")
	})

	t.Run("409 Conflict RespondWithError structured logging contract preserves trace_id and masks internal cause", func(t *testing.T) {
		logBuf.Reset()
		gin.SetMode(gin.TestMode)
		r := gin.New()
		r.Use(middleware.AccessLogMiddleware())
		r.POST("/report-conflict-contract", func(c *gin.Context) {
			ctx := numan_log.WithTraceID(c.Request.Context(), "trace-rep-409")
			ctx = numan_log.WithUserID(ctx, 4201)
			c.Set(numan_log.LogKeyTraceID, "trace-rep-409")
			c.Set("userID", int64(4201))
			c.Request = c.Request.WithContext(ctx)
			numan_error.RespondWithError(c, numan_error.NewConflict(numan_error.CodeConflict, "Conflit de ressource.", numan_error.New(secrets.DBInternal)))
		})

		w := performReportRequest(r, "/report-conflict-contract", []byte(`{}`), secrets)
		require.Equal(t, http.StatusConflict, w.Code)

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeConflict, resp.Code)
		assert.Equal(t, "trace-rep-409", resp.TraceID)
		assert.NotContains(t, w.Body.String(), secrets.DBInternal)

		logs := logBuf.String()
		for _, secret := range []string{secrets.JWT, secrets.HMACSig, secrets.HMACSecret, secrets.Password, secrets.TOTPSecret, secrets.DeviceID} {
			assert.NotContains(t, logs, secret)
		}
		entries := parseReportLogEntries(t, logs)
		var sawClientErr bool
		for _, entry := range entries {
			if entry["message"] == "http_client_error_response" {
				sawClientErr = true
				assert.Equal(t, "debug", entry["level"])
				assert.Equal(t, "trace-rep-409", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(4201), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeConflict, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusConflict), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawClientErr, "expected http_client_error_response debug log for 409")
	})

	t.Run("500 Internal Server Error on RPUSH failure, Redis unavailable, and TrustScore DB failure emits error log without secret leaks", func(t *testing.T) {
		// 1. Redis RPUSH failure -> EnqueueDB returns 500 INTERNAL_SERVER_ERROR
		mrFail := test.SetupTestRedis(t)
		mrFail.SetFailCmd("RPUSH", numan_error.New(secrets.DBInternal))

		logBuf.Reset()
		rFail := buildReportLoggingRouter(int64(4201), true, "trace-rep-500-rpush", "sess-rep-500", false, secrets)
		wFail := performReportRequest(rFail, "/report", []byte(`{"target_type":0,"target_ids":[101],"category":1,"reason":"spam"}`), secrets)
		require.Equal(t, http.StatusInternalServerError, wFail.Code, "body=%s", wFail.Body.String())

		var respFail numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wFail.Body.Bytes(), &respFail))
		assert.Equal(t, numan_error.CodeInternalError, respFail.Code)
		assert.Equal(t, "trace-rep-500-rpush", respFail.TraceID)
		assert.NotContains(t, wFail.Body.String(), secrets.DBInternal)
		assert.NotContains(t, wFail.Body.String(), "10.0.0.99")

		logsFail := logBuf.String()
		for _, hdrSecret := range []string{secrets.JWT, secrets.HMACSig, secrets.HMACSecret, secrets.Password, secrets.TOTPSecret, secrets.DeviceID} {
			assert.NotContains(t, logsFail, hdrSecret)
			assert.NotContains(t, wFail.Body.String(), hdrSecret)
		}
		entriesFail := parseReportLogEntries(t, logsFail)
		var sawHTTPError, sawAccessError bool
		for _, entry := range entriesFail {
			switch entry["message"] {
			case "http_error_response":
				sawHTTPError = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-rep-500-rpush", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(4201), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeInternalError, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			case "http_request_completed":
				sawAccessError = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawHTTPError, "expected http_error_response log")
		assert.True(t, sawAccessError, "expected http_request_completed error log")

		// 2. Redis completely unavailable -> cache warn logs + 500 INTERNAL_SERVER_ERROR
		restoreRedis := test.DisableTestRedis(t)
		defer restoreRedis()

		logBuf.Reset()
		rDown := buildReportLoggingRouter(int64(4201), true, "trace-rep-500-redisdown", "sess-rep-500", false, secrets)
		wDown := performReportRequest(rDown, "/report", []byte(`{"target_type":0,"target_ids":[101],"category":1,"reason":"spam"}`), secrets)
		require.Equal(t, http.StatusInternalServerError, wDown.Code)

		var respDown numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wDown.Body.Bytes(), &respDown))
		assert.Equal(t, numan_error.CodeInternalError, respDown.Code)
		assert.Equal(t, "trace-rep-500-redisdown", respDown.TraceID)

		logsDown := logBuf.String()
		assertReportNoSecretLeaks(t, logsDown, wDown.Body.String(), secrets)
		entriesDown := parseReportLogEntries(t, logsDown)
		var sawTicketSaveWarn, sawQueueIndexWarn, sawDown500 bool
		for _, entry := range entriesDown {
			switch entry["message"] {
			case "moderation_ticket_cache_save_failed":
				sawTicketSaveWarn = true
				assert.Equal(t, "warn", entry["level"])
				assert.Equal(t, numan_log.DepRedis, entry[numan_log.LogKeyDependency])
				assert.Equal(t, "trace-rep-500-redisdown", entry[numan_log.LogKeyTraceID])
			case "moderation_queue_index_failed":
				sawQueueIndexWarn = true
				assert.Equal(t, "warn", entry["level"])
				assert.Equal(t, numan_log.DepRedis, entry[numan_log.LogKeyDependency])
				assert.Equal(t, "trace-rep-500-redisdown", entry[numan_log.LogKeyTraceID])
			case "http_error_response":
				sawDown500 = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-rep-500-redisdown", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(4201), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeInternalError, entry[numan_log.LogKeyErrorCode])
			}
		}
		assert.True(t, sawTicketSaveWarn, "expected moderation_ticket_cache_save_failed warn log")
		assert.True(t, sawQueueIndexWarn, "expected moderation_queue_index_failed warn log")
		assert.True(t, sawDown500, "expected http_error_response error log")
	})

	t.Run("500 Database Error via TrustScoreMiddleware L3 failure sanitizes response and logs error", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		_, cleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New(secrets.DBInternal)
		}, nil)
		defer cleanup()

		logBuf.Reset()
		r := buildReportLoggingRouter(int64(888500), true, "trace-rep-500-pg", "sess-rep-500-pg", true, secrets)
		w := performReportRequest(r, "/report", []byte(`{"target_type":0,"target_ids":[101],"category":1}`), secrets)
		require.Equal(t, http.StatusInternalServerError, w.Code)

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeDatabaseError, resp.Code)
		assert.Equal(t, "trace-rep-500-pg", resp.TraceID)
		assert.NotContains(t, w.Body.String(), secrets.DBInternal)

		logs := logBuf.String()
		for _, hdrSecret := range []string{secrets.JWT, secrets.HMACSig, secrets.HMACSecret, secrets.Password, secrets.TOTPSecret, secrets.DeviceID} {
			assert.NotContains(t, logs, hdrSecret)
			assert.NotContains(t, w.Body.String(), hdrSecret)
		}
		entries := parseReportLogEntries(t, logs)
		var sawErrorLog bool
		for _, entry := range entries {
			if entry["message"] == "http_error_response" {
				sawErrorLog = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-rep-500-pg", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(888500), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeDatabaseError, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawErrorLog, "expected http_error_response error log")
	})

	_ = mr
}
