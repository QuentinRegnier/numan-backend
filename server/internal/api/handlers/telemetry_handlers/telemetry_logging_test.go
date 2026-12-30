package telemetry_handlers_test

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

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/telemetry_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/telemetry_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/telemetry_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type telemetryTestSecrets struct {
	JWT           string
	JWTSigningKey string
	HMACSig       string
	HMACSecret    string
	Password      string
	TOTPSecret    string
	DeviceID      string
	DBInternal    string
}

func defaultTelemetryTestSecrets() telemetryTestSecrets {
	return telemetryTestSecrets{
		JWT:           "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.SENTINEL_TELEMETRY_JWT_PAYLOAD.sentinel_sig",
		JWTSigningKey: "SENTINEL_TELEMETRY_JWT_SIGNING_KEY_DO_NOT_LOG",
		HMACSig:       "deadbeefcafebabe_SENTINEL_TELEMETRY_HMAC_SIG_998877",
		HMACSecret:    "SENTINEL_TELEMETRY_HMAC_SECRET_DO_NOT_LOG_123456",
		Password:      "SENTINEL_TELEMETRY_PASSWORD_HASH_BCRYPT",
		TOTPSecret:    "SENTINEL_TELEMETRY_TOTP_BASE32_SECRET",
		DeviceID:      "SENTINEL_TELEMETRY_FIREBASE_DEVICE_ID_987654",
		DBInternal:    "pq: password=SENTINEL_TEL_DB_PASS host=10.0.0.99",
	}
}

type safeTelemetryLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeTelemetryLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeTelemetryLogBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func (b *safeTelemetryLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureTelemetryTestLogger(t *testing.T) *safeTelemetryLogBuffer {
	t.Helper()
	buf := &safeTelemetryLogBuffer{}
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

func buildTelemetryLoggingRouter(userIDVal any, hasUser bool, traceID, sessionID string, secrets telemetryTestSecrets) *gin.Engine {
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
	r.PATCH("/sync/telemetry", telemetry_handlers.SyncTelemetryHandler)
	return r
}

func performTelemetryRequest(r *gin.Engine, method, path string, body []byte, secrets telemetryTestSecrets) *httptest.ResponseRecorder {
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
	req.Header.Set("X-Timestamp", "1700000000")
	req.Header.Set("X-Device-ID", secrets.DeviceID)
	req.Header.Set("X-Password-Hash", secrets.Password)
	req.Header.Set("X-TOTP-Secret", secrets.TOTPSecret)
	req.RemoteAddr = "198.51.100.33:42345"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func assertTelemetryNoSecretLeaks(t *testing.T, logs string, respBody string, secrets telemetryTestSecrets, extraSecrets ...string) {
	t.Helper()
	allSecrets := append([]string{
		secrets.JWT,
		secrets.JWTSigningKey,
		secrets.HMACSig,
		secrets.HMACSecret,
		secrets.Password,
		secrets.TOTPSecret,
		secrets.DeviceID,
	}, extraSecrets...)
	for _, secret := range allSecrets {
		if secret == "" {
			continue
		}
		assert.NotContains(t, logs, secret, "structured logs must never leak secret %q", secret)
		assert.NotContains(t, respBody, secret, "HTTP response must never leak secret %q", secret)
	}
	assert.NotContains(t, respBody, secrets.DBInternal, "HTTP response must never leak internal DB error")
	for _, internalLeak := range []string{
		"SENTINEL_TEL_DB_PASS",
		"10.0.0.99",
		"pq:",
		"sql:",
		"mongo:",
		"strconv.ParseInt",
		"invalid character",
		"redis client is nil",
		"redis core client not initialized",
		"clé 'userID' introuvable",
		"struct {}",
	} {
		assert.NotContains(t, respBody, internalLeak, "HTTP response must never leak internal detail %q", internalLeak)
	}
}

func parseTelemetryLogEntries(t *testing.T, raw string) []map[string]any {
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

func makeValidTelemetryBody(t *testing.T, confidence float64, clientUpdatedAt int64, events []telemetry_models.TelemetryEvent) []byte {
	t.Helper()
	vec := make([]float32, variables.VectorDimTotal)
	vec[0] = 0.65
	vec[1] = 0.35

	var payload telemetry_models.SyncTelemetryPayload
	payload.SchemaVersion = 1
	payload.Vector.Dims = variables.VectorDimTotal
	payload.Vector.EmbeddingVersion = 2
	payload.Vector.Values = vec
	payload.Vector.NormPreUnit = 1.0
	payload.Meta.TotalInteractions = 12
	payload.Meta.ConfidenceScore = confidence
	payload.Meta.ClientPlatform = "ios"
	payload.Meta.ClientUpdatedAt = clientUpdatedAt
	payload.TopTags = []string{"golang", "distributed"}
	payload.Telemetry = events

	b, err := json.Marshal(payload)
	require.NoError(t, err)
	return b
}

func TestSyncTelemetryHandler_NominalPaths_StructuredLoggingAndWriteBehind(t *testing.T) {
	mr := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	logBuf := captureTelemetryTestLogger(t)
	secrets := defaultTelemetryTestSecrets()
	ctx := context.Background()

	t.Run("202 Accepted client-newer sync updates L1 cache, increments cognitive view, enqueues Write-Behind, and logs info", func(t *testing.T) {
		const (
			callerID = int64(5101)
			postID   = int64(8101)
			ghostID  = int64(8102)
		)
		nowMs := domain.NowMillis()

		require.NoError(t, repoRedis.UsersLite.SetObject(ctx, callerID, lite_models.UserLiteRequest{
			ID:         callerID,
			Username:   "tel_user_202",
			TrustScore: 0.75,
		}))
		require.NoError(t, object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{
			ID:                callerID,
			UserID:            callerID,
			DisplayAndContent: user_settings_models.DisplayAndContentSettings{Language: variables.LangFR},
			CreatedAt:         nowMs,
			UpdatedAt:         nowMs,
		}))
		require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
			ID:         postID,
			UserID:     999,
			Content:    "Cognitive read post",
			Visibility: variables.PostVisibilityAll,
			Lang:       variables.LangFR,
			ViewCount:  10,
			CreatedAt:  nowMs,
			UpdatedAt:  nowMs,
		}))
		require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
			ID:         ghostID,
			UserID:     999,
			Content:    "Ghost scroll post",
			Visibility: variables.PostVisibilityAll,
			Lang:       variables.LangEN,
			ViewCount:  5,
			CreatedAt:  nowMs,
			UpdatedAt:  nowMs,
		}))

		body := makeValidTelemetryBody(t, 0.75, nowMs, []telemetry_models.TelemetryEvent{
			{PostID: ghostID, DwellTimeMs: 120},
			{PostID: postID, DwellTimeMs: 2400, IsClicked: true},
		})

		logBuf.Reset()
		r := buildTelemetryLoggingRouter(callerID, true, "trace-tel-202", "sess-tel-202", secrets)
		w := performTelemetryRequest(r, http.MethodPatch, "/sync/telemetry", body, secrets)
		require.Equal(t, http.StatusAccepted, w.Code, "body=%s", w.Body.String())

		var out telemetry_models.SyncTelemetryOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, "accepted", out.Status)
		assert.False(t, out.NeedUpdate)
		assert.InDelta(t, 0.75, out.ServerTrustScore, 0.0001)
		assert.Equal(t, 2, out.TrustTier)

		// L1 telemetry profile updated synchronously
		profile, errProfile := cache_service.GetTelemetryProfile(ctx, callerID)
		require.NoError(t, errProfile)
		assert.Len(t, profile.Vector, variables.VectorDimTotal)
		assert.Equal(t, []string{"golang", "distributed"}, profile.TopTags)

		// NL-5: HTTP path offloaded view batch onto persistent WorkerQueueTelemetryViews -> execute worker consumer
		rawJob, errPop := repoRedis.WorkerQueue.BLPop(ctx, variables.WorkerQueueTelemetryViews, time.Second)
		require.NoError(t, errPop, "expected TelemetryViewJobPayload in WorkerQueueTelemetryViews")
		var viewJob telemetry_models.TelemetryViewJobPayload
		require.NoError(t, json.Unmarshal([]byte(rawJob), &viewJob))
		require.NoError(t, telemetry_service.ProcessTelemetryViewJob(ctx, viewJob))

		// Cognitive read incremented ViewCount, ghost scroll did not
		updatedPost, errPost := object_cache_service.GetPostFromObjectCache(ctx, postID)
		require.NoError(t, errPost)
		assert.Equal(t, 11, updatedPost.ViewCount)

		ghostPost, errGhost := object_cache_service.GetPostFromObjectCache(ctx, ghostID)
		require.NoError(t, errGhost)
		assert.Equal(t, 5, ghostPost.ViewCount)

		// Write-Behind events enqueued for UserSettings + Telemetry (ghost scroll filtered out)
		events := test.ReadWriteBehindEvents(t, mr)
		var sawSettingsUpd, sawTelemetryAdd bool
		for _, evt := range events {
			if evt.Type == repoRedis.EntityUserSettings && evt.Action == repoRedis.ActionUpdate && evt.ID == callerID {
				sawSettingsUpd = true
			}
			if evt.Type == repoRedis.EntityTelemetry && evt.Action == repoRedis.ActionCreate && evt.ID == postID {
				sawTelemetryAdd = true
			}
		}
		assert.True(t, sawSettingsUpd, "expected Write-Behind EntityUserSettings UPD event")
		assert.True(t, sawTelemetryAdd, "expected Write-Behind EntityTelemetry ADD event")

		logs := logBuf.String()
		assertTelemetryNoSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseTelemetryLogEntries(t, logs)
		var sawAccessLog bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawAccessLog = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-tel-202", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
				assert.Equal(t, "sess-tel-202", entry[numan_log.LogKeySessionID])
				assert.Equal(t, http.MethodPatch, entry[numan_log.LogKeyMethod])
				assert.Equal(t, "/sync/telemetry", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusAccepted), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccessLog, "expected http_request_completed info log")
	})

	t.Run("200 OK server-newer conflict returns server vector/tags and logs info without leaks", func(t *testing.T) {
		const callerID = int64(5102)
		serverTs := domain.NowMillis() + 60000
		serverVec := make([]float32, variables.VectorDimTotal)
		serverVec[0] = 0.9

		require.NoError(t, repoRedis.UsersLite.SetObject(ctx, callerID, lite_models.UserLiteRequest{
			ID:         callerID,
			Username:   "tel_user_200_newer",
			TrustScore: 0.85,
		}))
		require.NoError(t, cache_service.SetTelemetryProfile(ctx, callerID, lite_models.TelemetryProfileLite{
			Vector:          serverVec,
			TopTags:         []string{"authoritative_tag"},
			ConfidenceScore: 0.85,
			TimestampMs:     serverTs,
			LangWeights:     map[int]float64{variables.LangFR: 1.0},
		}))

		body := makeValidTelemetryBody(t, 0.85, serverTs-10000, nil)
		logBuf.Reset()
		r := buildTelemetryLoggingRouter(callerID, true, "trace-tel-200-server", "sess-tel-200-server", secrets)
		w := performTelemetryRequest(r, http.MethodPatch, "/sync/telemetry", body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out telemetry_models.SyncTelemetryOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, "server_newer", out.Status)
		assert.True(t, out.NeedUpdate)
		assert.Equal(t, serverTs, out.ServerUpdated)
		assert.Len(t, out.ServerVector, variables.VectorDimTotal)
		assert.Equal(t, []string{"authoritative_tag"}, out.ServerTags)
		assert.InDelta(t, 0.85, out.ServerTrustScore, 0.0001)
		assert.Equal(t, 3, out.TrustTier)

		logs := logBuf.String()
		assertTelemetryNoSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseTelemetryLogEntries(t, logs)
		var sawAccessLog bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawAccessLog = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-tel-200-server", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
				assert.Equal(t, "sess-tel-200-server", entry[numan_log.LogKeySessionID])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccessLog, "expected http_request_completed info log")
	})

	t.Run("200 OK trust-score mismatch triggers NeedUpdate=true without secret leaks", func(t *testing.T) {
		const callerID = int64(5103)
		nowMs := domain.NowMillis()

		require.NoError(t, repoRedis.UsersLite.SetObject(ctx, callerID, lite_models.UserLiteRequest{
			ID:         callerID,
			Username:   "tel_user_200_trust",
			TrustScore: 0.85,
		}))

		// Client has stale confidence_score=0.20 while server is 0.85
		body := makeValidTelemetryBody(t, 0.20, nowMs, nil)
		logBuf.Reset()
		r := buildTelemetryLoggingRouter(callerID, true, "trace-tel-200-trust", "sess-tel-200-trust", secrets)
		w := performTelemetryRequest(r, http.MethodPatch, "/sync/telemetry", body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out telemetry_models.SyncTelemetryOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.True(t, out.NeedUpdate)
		assert.Equal(t, "accepted", out.Status)
		assert.InDelta(t, 0.85, out.ServerTrustScore, 0.0001)
		assert.Equal(t, 3, out.TrustTier)

		assertTelemetryNoSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
	})

	t.Run("202 Accepted through full JWTMiddleware and HMACMiddleware leaks zero JWT or Ratchet secrets", func(t *testing.T) {
		const callerID = int64(5104)
		nowMs := domain.NowMillis()
		t.Setenv("JWT_SECRET", secrets.JWTSigningKey)

		require.NoError(t, repoRedis.UsersLite.SetObject(ctx, callerID, lite_models.UserLiteRequest{
			ID:         callerID,
			Username:   "tel_user_mw",
			TrustScore: variables.TrustScoreInitial,
		}))
		require.NoError(t, cache_service.SetSessionInCache(ctx, auth_models.SessionsPayload{
			ID:                     8801,
			UserID:                 callerID,
			FirebaseInstallationID: secrets.DeviceID,
			CurrentSecret:          secrets.HMACSecret,
			CreatedAt:              nowMs,
			ExpiresAt:              nowMs + 600000,
		}))

		validJWT, errJWT := pkg.GenerateToken(callerID, secrets.DeviceID, 300)
		require.NoError(t, errJWT)

		body := makeValidTelemetryBody(t, variables.TrustScoreInitial, nowMs, nil)
		ts := strconv.FormatInt(domain.TimeToSeconds(domain.NowTime()), 10)
		stringToSign := security.BuildStringToSign(http.MethodPatch, "/sync/telemetry", ts, string(body))
		validSig := security.GenerateHMAC(stringToSign, secrets.HMACSecret)

		mwRouter := gin.New()
		mwRouter.Use(middleware.AccessLogMiddleware())
		mwRouter.Use(func(c *gin.Context) {
			c.Set(numan_log.LogKeyTraceID, "trace-tel-mw-202")
			c.Request = c.Request.WithContext(numan_log.WithTraceID(c.Request.Context(), "trace-tel-mw-202"))
			c.Next()
		})
		mwRouter.PATCH("/sync/telemetry", middleware.JWTMiddleware(), middleware.HMACMiddleware(), telemetry_handlers.SyncTelemetryHandler)

		logBuf.Reset()
		req := httptest.NewRequest(http.MethodPatch, "/sync/telemetry", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+validJWT)
		req.Header.Set("X-Timestamp", ts)
		req.Header.Set("X-Signature", validSig)
		req.RemoteAddr = "198.51.100.34:44444"
		w := httptest.NewRecorder()
		mwRouter.ServeHTTP(w, req)

		require.Equal(t, http.StatusAccepted, w.Code, "body=%s", w.Body.String())
		assert.NotEmpty(t, w.Header().Get("X-Signature"))
		assert.NotEmpty(t, w.Header().Get("X-Timestamp"))

		logs := logBuf.String()
		assertTelemetryNoSecretLeaks(t, logs, w.Body.String(), secrets, validJWT, validSig)

		entries := parseTelemetryLogEntries(t, logs)
		var sawAccessLog bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawAccessLog = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-tel-mw-202", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
				assert.Equal(t, "8801", entry[numan_log.LogKeySessionID])
				assert.Equal(t, float64(http.StatusAccepted), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccessLog, "expected http_request_completed info log")
	})
}

func TestSyncTelemetryHandler_ErrorPaths_StructuredLoggingAndZeroSecretLeaks(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	logBuf := captureTelemetryTestLogger(t)
	secrets := defaultTelemetryTestSecrets()

	t.Run("400 Bad Request validation and context errors emit debug logs with zero Redis writes", func(t *testing.T) {
		mrFlush := test.SetupTestRedis(t)
		const callerID = int64(5201)
		router := buildTelemetryLoggingRouter(callerID, true, "trace-tel-400", "sess-tel-400", secrets)

		cases := []struct {
			name string
			body []byte
		}{
			{name: "malformed_json", body: []byte(`{malformed-json`)},
			{name: "empty_body", body: []byte(``)},
			{name: "bad_vector_dims", body: []byte(`{"schema_version":1,"vector":{"dims":2,"values":[0.1,0.2]},"meta":{"confidence_score":0.5,"client_updated_at":1000}}`)},
			{name: "negative_dwell_time", body: []byte(`{"schema_version":1,"meta":{"confidence_score":0.5,"client_updated_at":1000},"telemetry":[{"post_id":1,"dwell_time_ms":-10}]}`)},
			{name: "invalid_post_id", body: []byte(`{"schema_version":1,"meta":{"confidence_score":0.5,"client_updated_at":1000},"telemetry":[{"post_id":0,"dwell_time_ms":500}]}`)},
			{name: "out_of_range_confidence", body: []byte(`{"schema_version":1,"meta":{"confidence_score":1.5,"client_updated_at":1000}}`)},
			{name: "negative_client_updated_at", body: []byte(`{"schema_version":1,"meta":{"confidence_score":0.5,"client_updated_at":-1}}`)},
		}

		for _, tc := range cases {
			logBuf.Reset()
			w := performTelemetryRequest(router, http.MethodPatch, "/sync/telemetry", tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "case=%s body=%s", tc.name, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-tel-400", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertTelemetryNoSecretLeaks(t, logs, w.Body.String(), secrets)

			entries := parseTelemetryLogEntries(t, logs)
			var sawClientErr, sawAccess bool
			for _, entry := range entries {
				switch entry["message"] {
				case "http_client_error_response":
					sawClientErr = true
					assert.Equal(t, "debug", entry["level"])
					assert.Equal(t, "trace-tel-400", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
					assert.Equal(t, "sess-tel-400", entry[numan_log.LogKeySessionID])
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
		rBadStr := buildTelemetryLoggingRouter("not-a-number", true, "trace-tel-400-uid", "sess-tel-400-uid", secrets)
		wBadStr := performTelemetryRequest(rBadStr, http.MethodPatch, "/sync/telemetry", []byte(`{}`), secrets)
		require.Equal(t, http.StatusBadRequest, wBadStr.Code)
		var respBadStr numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wBadStr.Body.Bytes(), &respBadStr))
		assert.Equal(t, numan_error.CodeInvalidPayload, respBadStr.Code)
		assert.Equal(t, "trace-tel-400-uid", respBadStr.TraceID)
		assertTelemetryNoSecretLeaks(t, logBuf.String(), wBadStr.Body.String(), secrets)
	})

	t.Run("401 Unauthorized context and JWT/HMAC middleware errors emit warn logs without leaking secrets", func(t *testing.T) {
		cases := []struct {
			name         string
			userID       any
			hasUser      bool
			traceID      string
			expectedCode string
		}{
			{
				name:         "missing_userID",
				userID:       nil,
				hasUser:      false,
				traceID:      "trace-tel-401-missing",
				expectedCode: numan_error.CodeUserIsNotIdentified,
			},
			{
				name:         "corrupt_userID_type",
				userID:       struct{}{},
				hasUser:      true,
				traceID:      "trace-tel-401-corrupt",
				expectedCode: numan_error.CodeUnauthorized,
			},
			{
				name:         "non_positive_userID",
				userID:       int64(0),
				hasUser:      true,
				traceID:      "trace-tel-401-zero",
				expectedCode: numan_error.CodeUserIsNotIdentified,
			},
		}

		for _, tc := range cases {
			logBuf.Reset()
			r := buildTelemetryLoggingRouter(tc.userID, tc.hasUser, tc.traceID, "sess-tel-401", secrets)
			w := performTelemetryRequest(r, http.MethodPatch, "/sync/telemetry", []byte(`{}`), secrets)
			require.Equal(t, http.StatusUnauthorized, w.Code, "case=%s body=%s", tc.name, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, tc.expectedCode, resp.Code)
			assert.Equal(t, tc.traceID, resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertTelemetryNoSecretLeaks(t, logs, w.Body.String(), secrets)

			entries := parseTelemetryLogEntries(t, logs)
			var sawSecWarn, sawAccessWarn bool
			for _, entry := range entries {
				switch entry["message"] {
				case "http_security_error_response":
					sawSecWarn = true
					assert.Equal(t, "warn", entry["level"])
					assert.Equal(t, tc.traceID, entry[numan_log.LogKeyTraceID])
					assert.Equal(t, tc.expectedCode, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusUnauthorized), entry[numan_log.LogKeyHTTPStatus])
				case "http_request_completed":
					sawAccessWarn = true
					assert.Equal(t, "warn", entry["level"])
					assert.Equal(t, float64(http.StatusUnauthorized), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawSecWarn, "expected http_security_error_response warn log for %s", tc.name)
			assert.True(t, sawAccessWarn, "expected http_request_completed warn log for %s", tc.name)
		}

		// Full secured middleware chain (JWTMiddleware + HMACMiddleware) rejecting invalid JWT & invalid HMAC
		t.Setenv("JWT_SECRET", secrets.JWTSigningKey)
		_ = test.SetupTestRedis(t)
		nowMs := domain.NowMillis()
		require.NoError(t, cache_service.SetSessionInCache(context.Background(), auth_models.SessionsPayload{
			ID:                     8802,
			UserID:                 5202,
			FirebaseInstallationID: secrets.DeviceID,
			CurrentSecret:          secrets.HMACSecret,
			CreatedAt:              nowMs,
			ExpiresAt:              nowMs + 600000,
		}))
		validJWT, errJWT := pkg.GenerateToken(5202, secrets.DeviceID, 300)
		require.NoError(t, errJWT)

		secRouter := gin.New()
		secRouter.Use(middleware.AccessLogMiddleware())
		secRouter.Use(func(c *gin.Context) {
			c.Set(numan_log.LogKeyTraceID, "trace-tel-401-mw")
			c.Request = c.Request.WithContext(numan_log.WithTraceID(c.Request.Context(), "trace-tel-401-mw"))
			c.Next()
		})
		secRouter.PATCH("/sync/telemetry", middleware.JWTMiddleware(), middleware.HMACMiddleware(), telemetry_handlers.SyncTelemetryHandler)

		// Invalid JWT
		logBuf.Reset()
		wBadJWT := performTelemetryRequest(secRouter, http.MethodPatch, "/sync/telemetry", []byte(`{}`), secrets)
		require.Equal(t, http.StatusUnauthorized, wBadJWT.Code)
		var respBadJWT numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wBadJWT.Body.Bytes(), &respBadJWT))
		assert.Equal(t, numan_error.CodeInvalidToken, respBadJWT.Code)
		assert.Equal(t, "trace-tel-401-mw", respBadJWT.TraceID)
		assertTelemetryNoSecretLeaks(t, logBuf.String(), wBadJWT.Body.String(), secrets, validJWT)

		// Valid JWT + invalid HMAC signature
		logBuf.Reset()
		reqBadHMAC := httptest.NewRequest(http.MethodPatch, "/sync/telemetry", bytes.NewBufferString(`{}`))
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
		assert.Equal(t, "trace-tel-401-mw", respBadHMAC.TraceID)
		assertTelemetryNoSecretLeaks(t, logBuf.String(), wBadHMAC.Body.String(), secrets, validJWT)
	})

	t.Run("403 and 404 structured logging contracts and unmatched route emit expected levels without leaks", func(t *testing.T) {
		// 1. Unmatched route / wrong method -> 404 logged via AccessLogMiddleware with bounded route="unmatched"
		logBuf.Reset()
		r := buildTelemetryLoggingRouter(int64(5203), true, "trace-tel-404-unmatched", "sess-tel-404", secrets)
		wUnmatched := performTelemetryRequest(r, http.MethodGet, "/sync/telemetry", nil, secrets)
		require.Equal(t, http.StatusNotFound, wUnmatched.Code)
		assertTelemetryNoSecretLeaks(t, logBuf.String(), wUnmatched.Body.String(), secrets)

		entriesUnmatched := parseTelemetryLogEntries(t, logBuf.String())
		var sawUnmatchedAccess bool
		for _, entry := range entriesUnmatched {
			if entry["message"] == "http_request_completed" {
				sawUnmatchedAccess = true
				assert.Equal(t, "debug", entry["level"])
				assert.Equal(t, "unmatched", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusNotFound), entry[numan_log.LogKeyHTTPStatus])
				assert.Equal(t, "trace-tel-404-unmatched", entry[numan_log.LogKeyTraceID])
			}
		}
		assert.True(t, sawUnmatchedAccess, "expected http_request_completed log for unmatched 404")

		// 2. Verify RespondWithError structured logging contract for 403 and 404 masking internal DB cause
		gin.SetMode(gin.TestMode)
		contractRouter := gin.New()
		contractRouter.Use(middleware.AccessLogMiddleware())
		contractRouter.PATCH("/sync/telemetry/contract-403", func(c *gin.Context) {
			ctx := numan_log.WithTraceID(c.Request.Context(), "trace-tel-403-contract")
			ctx = numan_log.WithUserID(ctx, 5203)
			ctx = numan_log.WithSessionID(ctx, "sess-tel-403")
			c.Set(numan_log.LogKeyTraceID, "trace-tel-403-contract")
			c.Set("userID", int64(5203))
			c.Set(numan_log.LogKeySessionID, "sess-tel-403")
			c.Request = c.Request.WithContext(ctx)
			numan_error.RespondWithError(c, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé.", numan_error.New(secrets.DBInternal)))
		})
		contractRouter.PATCH("/sync/telemetry/contract-404", func(c *gin.Context) {
			ctx := numan_log.WithTraceID(c.Request.Context(), "trace-tel-404-contract")
			ctx = numan_log.WithUserID(ctx, 5203)
			ctx = numan_log.WithSessionID(ctx, "sess-tel-404")
			c.Set(numan_log.LogKeyTraceID, "trace-tel-404-contract")
			c.Set("userID", int64(5203))
			c.Set(numan_log.LogKeySessionID, "sess-tel-404")
			c.Request = c.Request.WithContext(ctx)
			numan_error.RespondWithError(c, numan_error.NewNotFound(numan_error.CodeNotFound, "Ressource introuvable.", numan_error.New(secrets.DBInternal)))
		})

		// 403 contract
		logBuf.Reset()
		w403 := performTelemetryRequest(contractRouter, http.MethodPatch, "/sync/telemetry/contract-403", []byte(`{}`), secrets)
		require.Equal(t, http.StatusForbidden, w403.Code)
		var resp403 numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w403.Body.Bytes(), &resp403))
		assert.Equal(t, numan_error.CodeForbidden, resp403.Code)
		assert.Equal(t, "trace-tel-403-contract", resp403.TraceID)
		assertTelemetryNoSecretLeaks(t, logBuf.String(), w403.Body.String(), secrets)

		entries403 := parseTelemetryLogEntries(t, logBuf.String())
		var sawSec403, sawAccess403 bool
		for _, entry := range entries403 {
			switch entry["message"] {
			case "http_security_error_response":
				sawSec403 = true
				assert.Equal(t, "warn", entry["level"])
				assert.Equal(t, "trace-tel-403-contract", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(5203), entry[numan_log.LogKeyUserID])
				assert.Equal(t, "sess-tel-403", entry[numan_log.LogKeySessionID])
				assert.Equal(t, numan_error.CodeForbidden, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusForbidden), entry[numan_log.LogKeyHTTPStatus])
			case "http_request_completed":
				sawAccess403 = true
				assert.Equal(t, "warn", entry["level"])
				assert.Equal(t, float64(http.StatusForbidden), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawSec403, "expected http_security_error_response warn log on 403")
		assert.True(t, sawAccess403, "expected http_request_completed warn log on 403")

		// 404 contract
		logBuf.Reset()
		w404 := performTelemetryRequest(contractRouter, http.MethodPatch, "/sync/telemetry/contract-404", []byte(`{}`), secrets)
		require.Equal(t, http.StatusNotFound, w404.Code)
		var resp404 numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w404.Body.Bytes(), &resp404))
		assert.Equal(t, numan_error.CodeNotFound, resp404.Code)
		assert.Equal(t, "trace-tel-404-contract", resp404.TraceID)
		assertTelemetryNoSecretLeaks(t, logBuf.String(), w404.Body.String(), secrets)

		entries404 := parseTelemetryLogEntries(t, logBuf.String())
		var sawClient404, sawAccess404 bool
		for _, entry := range entries404 {
			switch entry["message"] {
			case "http_client_error_response":
				sawClient404 = true
				assert.Equal(t, "debug", entry["level"])
				assert.Equal(t, "trace-tel-404-contract", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(5203), entry[numan_log.LogKeyUserID])
				assert.Equal(t, "sess-tel-404", entry[numan_log.LogKeySessionID])
				assert.Equal(t, numan_error.CodeNotFound, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusNotFound), entry[numan_log.LogKeyHTTPStatus])
			case "http_request_completed":
				sawAccess404 = true
				assert.Equal(t, "debug", entry["level"])
				assert.Equal(t, float64(http.StatusNotFound), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawClient404, "expected http_client_error_response debug log on 404")
		assert.True(t, sawAccess404, "expected http_request_completed debug log on 404")
	})

	t.Run("500 Internal Server Error on RPUSH failure and Redis unavailable logs errors with trace_id and user_id without leaks", func(t *testing.T) {
		// 1. Redis RPUSH failure -> EnqueueDB fails for telemetry event -> 500 INTERNAL_SERVER_ERROR
		mrFail := test.SetupTestRedis(t)
		mrFail.SetFailCmd("RPUSH", numan_error.New(secrets.DBInternal))

		const callerID = int64(5204)
		body := makeValidTelemetryBody(t, variables.TrustScoreInitial, domain.NowMillis(), []telemetry_models.TelemetryEvent{
			{PostID: 9901, DwellTimeMs: 2500, IsClicked: true},
		})

		logBuf.Reset()
		rFail := buildTelemetryLoggingRouter(callerID, true, "trace-tel-500-rpush", "sess-tel-500-rpush", secrets)
		wFail := performTelemetryRequest(rFail, http.MethodPatch, "/sync/telemetry", body, secrets)
		require.Equal(t, http.StatusInternalServerError, wFail.Code, "body=%s", wFail.Body.String())

		var respFail numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wFail.Body.Bytes(), &respFail))
		assert.Equal(t, numan_error.CodeInternalError, respFail.Code)
		assert.Equal(t, "trace-tel-500-rpush", respFail.TraceID)
		assert.NotEmpty(t, respFail.Error)

		logsFail := logBuf.String()
		// Response must never contain DBInternal or header secrets; logs must never contain header secrets.
		for _, hdrSecret := range []string{secrets.JWT, secrets.JWTSigningKey, secrets.HMACSig, secrets.HMACSecret, secrets.Password, secrets.TOTPSecret, secrets.DeviceID} {
			assert.NotContains(t, logsFail, hdrSecret)
			assert.NotContains(t, wFail.Body.String(), hdrSecret)
		}
		assert.NotContains(t, wFail.Body.String(), secrets.DBInternal)
		assert.NotContains(t, wFail.Body.String(), "10.0.0.99")

		entriesFail := parseTelemetryLogEntries(t, logsFail)
		var sawEnqueueErr, sawHTTPError, sawAccessError bool
		for _, entry := range entriesFail {
			switch entry["message"] {
			case "telemetry_event_enqueue_failed":
				sawEnqueueErr = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, numan_log.DepRedis, entry[numan_log.LogKeyDependency])
				assert.Equal(t, float64(9901), entry[numan_log.LogKeyPostID])
				assert.Equal(t, numan_log.ActionCreate, entry[numan_log.LogKeyAction])
				assert.Equal(t, "trace-tel-500-rpush", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
			case "http_error_response":
				sawHTTPError = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-tel-500-rpush", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
				assert.Equal(t, "sess-tel-500-rpush", entry[numan_log.LogKeySessionID])
				assert.Equal(t, numan_error.CodeInternalError, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			case "http_request_completed":
				sawAccessError = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawEnqueueErr, "expected telemetry_event_enqueue_failed error log")
		assert.True(t, sawHTTPError, "expected http_error_response error log")
		assert.True(t, sawAccessError, "expected http_request_completed error log")

		// 2. Redis completely unavailable -> warn dependency logs + 500 INTERNAL_SERVER_ERROR
		restoreRedis := test.DisableTestRedis(t)
		defer restoreRedis()

		logBuf.Reset()
		rDown := buildTelemetryLoggingRouter(callerID, true, "trace-tel-500-redisdown", "sess-tel-500-down", secrets)
		wDown := performTelemetryRequest(rDown, http.MethodPatch, "/sync/telemetry", body, secrets)
		require.Equal(t, http.StatusInternalServerError, wDown.Code, "body=%s", wDown.Body.String())

		var respDown numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wDown.Body.Bytes(), &respDown))
		assert.Equal(t, numan_error.CodeInternalError, respDown.Code)
		assert.Equal(t, "trace-tel-500-redisdown", respDown.TraceID)

		logsDown := logBuf.String()
		assertTelemetryNoSecretLeaks(t, logsDown, wDown.Body.String(), secrets)

		entriesDown := parseTelemetryLogEntries(t, logsDown)
		var sawWarmupWarn, sawSettingsWarn, sawDownEnqueueErr, sawDownHTTPError bool
		for _, entry := range entriesDown {
			switch entry["message"] {
			case "telemetry_feed_warmup_schedule_failed":
				sawWarmupWarn = true
				assert.Equal(t, "warn", entry["level"])
				assert.Equal(t, numan_log.DepRedis, entry[numan_log.LogKeyDependency])
				assert.Equal(t, "trace-tel-500-redisdown", entry[numan_log.LogKeyTraceID])
			case "telemetry_settings_load_failed":
				sawSettingsWarn = true
				assert.Equal(t, "warn", entry["level"])
				assert.Equal(t, "trace-tel-500-redisdown", entry[numan_log.LogKeyTraceID])
			case "telemetry_event_enqueue_failed":
				sawDownEnqueueErr = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, numan_log.DepRedis, entry[numan_log.LogKeyDependency])
			case "http_error_response":
				sawDownHTTPError = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-tel-500-redisdown", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
				assert.Equal(t, "sess-tel-500-down", entry[numan_log.LogKeySessionID])
				assert.Equal(t, numan_error.CodeInternalError, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawWarmupWarn, "expected telemetry_feed_warmup_schedule_failed warn log")
		assert.True(t, sawSettingsWarn, "expected telemetry_settings_load_failed warn log")
		assert.True(t, sawDownEnqueueErr, "expected telemetry_event_enqueue_failed error log")
		assert.True(t, sawDownHTTPError, "expected http_error_response error log")
	})
}
