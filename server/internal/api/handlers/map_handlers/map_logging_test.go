package map_handlers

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

	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/map_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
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

type mapTestSecrets struct {
	JWT        string
	HMACSig    string
	HMACSecret string
	Password   string
	TOTPSecret string
	DeviceID   string
	DBInternal string
}

func defaultMapTestSecrets() mapTestSecrets {
	return mapTestSecrets{
		JWT:        "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.SENTINEL_MAP_JWT_PAYLOAD.sentinel_sig",
		HMACSig:    "deadbeefcafebabe_SENTINEL_MAP_HMAC_SIG_998877",
		HMACSecret: "SENTINEL_MAP_HMAC_SECRET_DO_NOT_LOG_123456",
		Password:   "SENTINEL_MAP_PASSWORD_HASH_BCRYPT",
		TOTPSecret: "SENTINEL_MAP_TOTP_BASE32_SECRET",
		DeviceID:   "SENTINEL_MAP_FIREBASE_DEVICE_ID_987654",
		DBInternal: "pq: password=SENTINEL_DB_PASS host=10.0.0.99",
	}
}

func captureMapTestLogger(t *testing.T) *bytes.Buffer {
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

func buildMapLoggingRouter(userIDVal any, hasUser bool, traceID, sessionID string, withTrustScore bool, secrets mapTestSecrets) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(middleware.AccessLogMiddleware())
	r.Use(func(c *gin.Context) {
		if traceID != "" {
			c.Set(numan_log.LogKeyTraceID, traceID)
			c.Request = c.Request.WithContext(numan_log.WithTraceID(c.Request.Context(), traceID))
		}
		if sessionID != "" {
			c.Set(numan_log.LogKeySessionID, sessionID)
			c.Request = c.Request.WithContext(numan_log.WithSessionID(c.Request.Context(), sessionID))
		}
		if hasUser {
			c.Set("userID", userIDVal)
			if id, ok := userIDVal.(int64); ok && id > 0 {
				c.Request = c.Request.WithContext(numan_log.WithUserID(c.Request.Context(), id))
			}
		}
		c.Set("firebaseInstallationID", secrets.DeviceID)
		c.Set("hmac_secret", secrets.HMACSecret)
		c.Set("totp_secret", secrets.TOTPSecret)
		c.Next()
	})
	if withTrustScore {
		r.Use(middleware.TrustScoreMiddleware())
	}

	r.POST("/map/poi/get", GetPOIsInBBoxHandler)
	r.POST("/map/poi/review/set", SetPOIReviewHandler)
	r.POST("/map/poi/review/get", GetPOIReviewsHandler)
	r.DELETE("/map/poi/review/delete", DeletePOIReviewHandler)

	return r
}

func performMapRequest(r *gin.Engine, method, path string, body []byte, secrets mapTestSecrets) *httptest.ResponseRecorder {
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
	req.Header.Set("X-Device-ID", secrets.DeviceID)
	req.Header.Set("X-Password-Hash", secrets.Password)
	req.Header.Set("X-TOTP-Secret", secrets.TOTPSecret)
	req.RemoteAddr = "198.51.100.42:51234"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func assertMapNoSecretLeaks(t *testing.T, logs string, respBody string, secrets mapTestSecrets) {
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
		"10.0.0.99",
		"pq: password=",
	} {
		assert.NotContains(t, respBody, internalLeak, "HTTP response must never leak internal error detail %q", internalLeak)
	}
}

func parseMapLogEntries(t *testing.T, logs string) []map[string]any {
	t.Helper()
	var entries []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(logs), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry), "invalid JSON log line: %s", line)
		entries = append(entries, entry)
	}
	return entries
}

func seedMapLoggingFixtures(t *testing.T, callerID, otherUserID, poiID, softDeletedPOIID int64) {
	t.Helper()
	ctx := context.Background()
	now := domain.NowMillis()

	require.NoError(t, object_cache_service.SetPOIInObjectCache(ctx, map_models.POIPayload{
		ID:         poiID,
		Type:       1,
		Title:      "Tour Eiffel",
		Latitude:   48.858370,
		Longitude:  2.294481,
		Address:    "Champ de Mars, Paris",
		Rating:     0,
		Visibility: variables.POIVisibilityPublic,
		CreatedAt:  now,
		UpdatedAt:  now,
	}))
	require.NoError(t, object_cache_service.SetPOIObjectOnlyInCache(ctx, map_models.POIPayload{
		ID:         softDeletedPOIID,
		Type:       1,
		Title:      "Deleted POI",
		Latitude:   48.860000,
		Longitude:  2.300000,
		Address:    "Paris",
		Visibility: -1,
		CreatedAt:  now,
		UpdatedAt:  now,
	}))

	require.NoError(t, redis.UsersLite.SetObject(ctx, callerID, lite_models.UserLiteRequest{
		ID:         callerID,
		Username:   "map_caller",
		TrustScore: 0.85,
	}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, otherUserID, lite_models.UserLiteRequest{
		ID:         otherUserID,
		Username:   "map_reviewer",
		TrustScore: 0.85,
	}))
}

func TestMapHandlers_NominalStructuredLoggingAndWriteBehind(t *testing.T) {
	fakeRedis := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))

	const (
		callerID         = int64(2101)
		otherUserID      = int64(2102)
		poiID            = int64(7101)
		softDeletedPOIID = int64(7102)
	)
	seedMapLoggingFixtures(t, callerID, otherUserID, poiID, softDeletedPOIID)
	logBuf := captureMapTestLogger(t)
	secrets := defaultMapTestSecrets()

	t.Run("POST /map/poi/get nominal 200 emits info access log and leaks no secrets", func(t *testing.T) {
		logBuf.Reset()
		r := buildMapLoggingRouter(callerID, true, "trace-map-get-200", "sess-map-get-200", false, secrets)
		body, err := json.Marshal(map_models.GetPoisInBBoxInput{
			SWLat: 48.80,
			SWLng: 2.25,
			NELat: 48.90,
			NELng: 2.35,
		})
		require.NoError(t, err)

		w := performMapRequest(r, http.MethodPost, "/map/poi/get", body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out map_models.GetPoisInBBoxOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		require.Len(t, out.POIs, 1)
		assert.Equal(t, poiID, out.POIs[0].ID)

		logs := logBuf.String()
		assertMapNoSecretLeaks(t, logs, w.Body.String(), secrets)

		var sawAccess bool
		for _, entry := range parseMapLogEntries(t, logs) {
			if entry["message"] == "http_request_completed" {
				sawAccess = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-map-get-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
				assert.Equal(t, "sess-map-get-200", entry[numan_log.LogKeySessionID])
				assert.Equal(t, http.MethodPost, entry[numan_log.LogKeyMethod])
				assert.Equal(t, "/map/poi/get", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccess, "expected http_request_completed info log")
	})

	t.Run("POST /map/poi/review/set nominal 200 emits info logs, enqueues write-behind, and leaks no secrets", func(t *testing.T) {
		logBuf.Reset()
		r := buildMapLoggingRouter(callerID, true, "trace-map-rev-set-200", "sess-map-rev-set-200", false, secrets)
		body, err := json.Marshal(map_models.CreatePOIReviewInput{
			POIID:   poiID,
			Rating:  5,
			Content: "Superbe panorama depuis le parvis",
		})
		require.NoError(t, err)

		w := performMapRequest(r, http.MethodPost, "/map/poi/review/set", body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out map_models.CreatePOIReviewOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, poiID, out.Review.POIID)
		assert.Equal(t, 1, out.POICommentCount)
		assert.InDelta(t, 5.0, out.POIRating, 0.0001)

		events := test.ReadWriteBehindEvents(t, fakeRedis)
		require.NotEmpty(t, events, "SetPOIReview must enqueue Write-Behind event")
		var sawCreateEvent bool
		for _, evt := range events {
			if evt.Type == redis.EntityPOIReview && evt.Action == redis.ActionCreate {
				sawCreateEvent = true
			}
		}
		assert.True(t, sawCreateEvent, "expected EntityPOIReview ActionCreate write-behind event")

		logs := logBuf.String()
		assertMapNoSecretLeaks(t, logs, w.Body.String(), secrets)

		var sawSaved, sawAccess bool
		for _, entry := range parseMapLogEntries(t, logs) {
			switch entry["message"] {
			case "poi_review_saved":
				sawSaved = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-map-rev-set-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
				assert.Equal(t, "poi_review", entry[numan_log.LogKeyEntityType])
				assert.Equal(t, float64(poiID), entry["poi_id"])
			case "http_request_completed":
				sawAccess = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-map-rev-set-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
				assert.Equal(t, http.MethodPost, entry[numan_log.LogKeyMethod])
				assert.Equal(t, "/map/poi/review/set", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawSaved, "expected poi_review_saved info log")
		assert.True(t, sawAccess, "expected http_request_completed info log")
	})

	t.Run("POST /map/poi/review/get nominal 200 emits info access log and leaks no secrets", func(t *testing.T) {
		logBuf.Reset()
		r := buildMapLoggingRouter(otherUserID, true, "trace-map-rev-get-200", "sess-map-rev-get-200", false, secrets)
		body, err := json.Marshal(map_models.GetPOIReviewsInput{
			POIID:  poiID,
			Limit:  20,
			Offset: 0,
		})
		require.NoError(t, err)

		w := performMapRequest(r, http.MethodPost, "/map/poi/review/get", body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out map_models.GetPOIReviewsOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		require.Len(t, out.Reviews, 1)
		assert.Equal(t, callerID, out.Reviews[0].UserID)

		logs := logBuf.String()
		assertMapNoSecretLeaks(t, logs, w.Body.String(), secrets)

		var sawAccess bool
		for _, entry := range parseMapLogEntries(t, logs) {
			if entry["message"] == "http_request_completed" {
				sawAccess = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-map-rev-get-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(otherUserID), entry[numan_log.LogKeyUserID])
				assert.Equal(t, http.MethodPost, entry[numan_log.LogKeyMethod])
				assert.Equal(t, "/map/poi/review/get", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccess, "expected http_request_completed info log")
	})

	t.Run("DELETE /map/poi/review/delete nominal 200 emits info logs, enqueues write-behind, and leaks no secrets", func(t *testing.T) {
		logBuf.Reset()
		r := buildMapLoggingRouter(callerID, true, "trace-map-rev-del-200", "sess-map-rev-del-200", false, secrets)
		body, err := json.Marshal(map_models.DeletePOIReviewInput{
			POIID: poiID,
		})
		require.NoError(t, err)

		w := performMapRequest(r, http.MethodDelete, "/map/poi/review/delete", body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out map_models.DeletePOIReviewOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.True(t, out.Deleted)
		assert.Equal(t, 0, out.POICommentCount)

		events := test.ReadWriteBehindEvents(t, fakeRedis)
		var sawDeleteEvent bool
		for _, evt := range events {
			if evt.Type == redis.EntityPOIReview && evt.Action == redis.ActionDelete {
				sawDeleteEvent = true
			}
		}
		assert.True(t, sawDeleteEvent, "expected EntityPOIReview ActionDelete write-behind event")

		logs := logBuf.String()
		assertMapNoSecretLeaks(t, logs, w.Body.String(), secrets)

		var sawDeleted, sawAccess bool
		for _, entry := range parseMapLogEntries(t, logs) {
			switch entry["message"] {
			case "poi_review_soft_deleted":
				sawDeleted = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-map-rev-del-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
				assert.Equal(t, "poi_review", entry[numan_log.LogKeyEntityType])
				assert.Equal(t, numan_log.ActionSoftDelete, entry[numan_log.LogKeyAction])
				assert.Equal(t, float64(poiID), entry["poi_id"])
			case "http_request_completed":
				sawAccess = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-map-rev-del-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
				assert.Equal(t, http.MethodDelete, entry[numan_log.LogKeyMethod])
				assert.Equal(t, "/map/poi/review/delete", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawDeleted, "expected poi_review_soft_deleted info log")
		assert.True(t, sawAccess, "expected http_request_completed info log")
	})
}

func TestMapHandlers_ErrorEnvelopesAndStructuredLogging(t *testing.T) {
	fakeRedis := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))

	const (
		callerID         = int64(2201)
		otherUserID      = int64(2202)
		bannedUserID     = int64(2203)
		steganoUserID    = int64(2204)
		poiID            = int64(7201)
		softDeletedPOIID = int64(7202)
		missingPOIID     = int64(7999)
	)
	seedMapLoggingFixtures(t, callerID, otherUserID, poiID, softDeletedPOIID)
	logBuf := captureMapTestLogger(t)
	secrets := defaultMapTestSecrets()

	routes := []struct {
		method string
		path   string
		body   []byte
	}{
		{method: http.MethodPost, path: "/map/poi/get", body: []byte(`{"sw_lat":48.80,"sw_lng":2.25,"ne_lat":48.90,"ne_lng":2.35}`)},
		{method: http.MethodPost, path: "/map/poi/review/set", body: []byte(`{"poi_id":7201,"rating":5,"content":"Super"}`)},
		{method: http.MethodPost, path: "/map/poi/review/get", body: []byte(`{"poi_id":7201,"limit":20,"offset":0}`)},
		{method: http.MethodDelete, path: "/map/poi/review/delete", body: []byte(`{"poi_id":7201}`)},
	}

	t.Run("401 missing or corrupt userID emits warn logs with trace_id and zero secret leaks", func(t *testing.T) {
		for _, rt := range routes {
			// Missing userID -> 401 USER_NOT_IDENTIFIED
			logBuf.Reset()
			rMissing := buildMapLoggingRouter(nil, false, "trace-map-401-missing", "sess-map-401", false, secrets)
			wMissing := performMapRequest(rMissing, rt.method, rt.path, rt.body, secrets)
			require.Equal(t, http.StatusUnauthorized, wMissing.Code, "route=%s %s", rt.method, rt.path)

			var respMissing numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wMissing.Body.Bytes(), &respMissing))
			assert.Equal(t, numan_error.CodeUserIsNotIdentified, respMissing.Code)
			assert.Equal(t, "trace-map-401-missing", respMissing.TraceID)
			assert.NotEmpty(t, respMissing.Error)

			logsMissing := logBuf.String()
			assertMapNoSecretLeaks(t, logsMissing, wMissing.Body.String(), secrets)
			var sawSecWarn bool
			for _, entry := range parseMapLogEntries(t, logsMissing) {
				if entry["message"] == "http_security_error_response" {
					sawSecWarn = true
					assert.Equal(t, "warn", entry["level"])
					assert.Equal(t, "trace-map-401-missing", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, numan_error.CodeUserIsNotIdentified, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusUnauthorized), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawSecWarn, "expected http_security_error_response warn log for %s %s", rt.method, rt.path)

			// Corrupt userID type -> 401 UNAUTHORIZED
			logBuf.Reset()
			rCorrupt := buildMapLoggingRouter(struct{}{}, true, "trace-map-401-corrupt", "sess-map-401", false, secrets)
			wCorrupt := performMapRequest(rCorrupt, rt.method, rt.path, rt.body, secrets)
			require.Equal(t, http.StatusUnauthorized, wCorrupt.Code, "route=%s %s", rt.method, rt.path)

			var respCorrupt numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wCorrupt.Body.Bytes(), &respCorrupt))
			assert.Equal(t, numan_error.CodeUnauthorized, respCorrupt.Code)
			assert.Equal(t, "trace-map-401-corrupt", respCorrupt.TraceID)
			assertMapNoSecretLeaks(t, logBuf.String(), wCorrupt.Body.String(), secrets)
			assert.Contains(t, logBuf.String(), `"error_code":"UNAUTHORIZED"`)
		}

		// Non-positive callerID (0) on review mutations -> 401 UNAUTHORIZED from service guard
		for _, mut := range routes[1:] {
			if mut.path == "/map/poi/review/get" {
				continue
			}
			logBuf.Reset()
			rZero := buildMapLoggingRouter(int64(0), true, "trace-map-401-zero", "sess-map-401", false, secrets)
			wZero := performMapRequest(rZero, mut.method, mut.path, mut.body, secrets)
			require.Equal(t, http.StatusUnauthorized, wZero.Code, "route=%s %s", mut.method, mut.path)
			var respZero numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wZero.Body.Bytes(), &respZero))
			assert.Equal(t, numan_error.CodeUnauthorized, respZero.Code)
			assertMapNoSecretLeaks(t, logBuf.String(), wZero.Body.String(), secrets)
		}
	})

	t.Run("400 invalid userID string and payload validation errors emit sanitized response and debug logs", func(t *testing.T) {
		// Invalid string userID -> 400 INVALID_PAYLOAD
		for _, rt := range routes {
			logBuf.Reset()
			rBadUID := buildMapLoggingRouter("not-a-number", true, "trace-map-400-uid", "sess-map-400", false, secrets)
			wBadUID := performMapRequest(rBadUID, rt.method, rt.path, rt.body, secrets)
			require.Equal(t, http.StatusBadRequest, wBadUID.Code, "route=%s %s", rt.method, rt.path)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wBadUID.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-map-400-uid", resp.TraceID)
			assertMapNoSecretLeaks(t, logBuf.String(), wBadUID.Body.String(), secrets)
		}

		// Payload validation errors across all 4 routes
		router := buildMapLoggingRouter(callerID, true, "trace-map-400-val", "sess-map-400", false, secrets)
		tooLongContent := strings.Repeat("a", variables.MaxPOIReviewContentLength+1)
		longReviewBody, err := json.Marshal(map_models.CreatePOIReviewInput{
			POIID:   poiID,
			Rating:  5,
			Content: tooLongContent,
		})
		require.NoError(t, err)

		cases := []struct {
			method string
			path   string
			body   []byte
		}{
			{method: http.MethodPost, path: "/map/poi/get", body: []byte(`{malformed`)},
			{method: http.MethodPost, path: "/map/poi/get", body: []byte(`{"sw_lat":49.0,"sw_lng":2.25,"ne_lat":48.0,"ne_lng":2.35}`)},
			{method: http.MethodPost, path: "/map/poi/get", body: []byte(`{"sw_lat":48.0,"sw_lng":3.0,"ne_lat":48.9,"ne_lng":2.0}`)},
			{method: http.MethodPost, path: "/map/poi/get", body: []byte(`{"sw_lat":95.0,"sw_lng":2.25,"ne_lat":96.0,"ne_lng":2.35}`)},
			{method: http.MethodPost, path: "/map/poi/review/set", body: []byte(`{malformed`)},
			{method: http.MethodPost, path: "/map/poi/review/set", body: []byte(`{"poi_id":0,"rating":5}`)},
			{method: http.MethodPost, path: "/map/poi/review/set", body: []byte(`{"poi_id":7201,"rating":6}`)},
			{method: http.MethodPost, path: "/map/poi/review/set", body: longReviewBody},
			{method: http.MethodPost, path: "/map/poi/review/get", body: []byte(`{malformed`)},
			{method: http.MethodPost, path: "/map/poi/review/get", body: []byte(`{"poi_id":0,"limit":10}`)},
			{method: http.MethodPost, path: "/map/poi/review/get", body: []byte(`{"poi_id":7201,"limit":-1,"offset":0}`)},
			{method: http.MethodPost, path: "/map/poi/review/get", body: []byte(`{"poi_id":7201,"limit":10,"offset":-1}`)},
			{method: http.MethodDelete, path: "/map/poi/review/delete", body: []byte(`{malformed`)},
			{method: http.MethodDelete, path: "/map/poi/review/delete", body: []byte(`{"poi_id":0}`)},
		}

		for _, tc := range cases {
			logBuf.Reset()
			w := performMapRequest(router, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "route=%s %s body=%s resp=%s", tc.method, tc.path, string(tc.body), w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-map-400-val", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertMapNoSecretLeaks(t, logs, w.Body.String(), secrets)

			var sawClientErr, sawAccess bool
			for _, entry := range parseMapLogEntries(t, logs) {
				if entry["message"] == "http_client_error_response" {
					sawClientErr = true
					assert.Equal(t, "debug", entry["level"])
					assert.Equal(t, "trace-map-400-val", entry[numan_log.LogKeyTraceID])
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
			assert.True(t, sawClientErr, "expected http_client_error_response debug log for %s %s", tc.method, tc.path)
			assert.True(t, sawAccess, "expected http_request_completed debug log for %s %s", tc.method, tc.path)
		}
	})

	t.Run("403 Forbidden via security guard (hard-ban / stegano-ban) emits warn logs across all 4 routes without leaks", func(t *testing.T) {
		ctx := context.Background()
		require.NoError(t, redis.UsersLite.SetObject(ctx, bannedUserID, lite_models.UserLiteRequest{
			ID:         bannedUserID,
			Username:   "banned_map_user",
			TrustScore: 0.0,
		}))
		require.NoError(t, redis.UsersLite.SetObject(ctx, steganoUserID, lite_models.UserLiteRequest{
			ID:         steganoUserID,
			Username:   "stegano_map_user",
			TrustScore: 0.9,
		}))
		require.NoError(t, redis.SteganoBanlist.SAdd(ctx, "global", "2204"))

		bannedRouter := buildMapLoggingRouter(bannedUserID, true, "trace-map-403-ban", "sess-map-403", true, secrets)
		for _, rt := range routes {
			logBuf.Reset()
			w := performMapRequest(bannedRouter, rt.method, rt.path, rt.body, secrets)
			require.Equal(t, http.StatusForbidden, w.Code, "route=%s %s", rt.method, rt.path)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeUserBanned, resp.Code)
			assert.Equal(t, "trace-map-403-ban", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertMapNoSecretLeaks(t, logs, w.Body.String(), secrets)

			var sawSecWarn, sawAccessWarn bool
			for _, entry := range parseMapLogEntries(t, logs) {
				switch entry["message"] {
				case "http_security_error_response":
					sawSecWarn = true
					assert.Equal(t, "warn", entry["level"])
					assert.Equal(t, "trace-map-403-ban", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(bannedUserID), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeUserBanned, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusForbidden), entry[numan_log.LogKeyHTTPStatus])
				case "http_request_completed":
					sawAccessWarn = true
					assert.Equal(t, "warn", entry["level"])
					assert.Equal(t, float64(http.StatusForbidden), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawSecWarn, "expected http_security_error_response warn log on 403 for %s %s", rt.method, rt.path)
			assert.True(t, sawAccessWarn, "expected http_request_completed warn log on 403 for %s %s", rt.method, rt.path)
		}

		steganoRouter := buildMapLoggingRouter(steganoUserID, true, "trace-map-403-stegano", "sess-map-403", true, secrets)
		logBuf.Reset()
		wSteg := performMapRequest(steganoRouter, routes[1].method, routes[1].path, routes[1].body, secrets)
		require.Equal(t, http.StatusForbidden, wSteg.Code)
		var respSteg numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wSteg.Body.Bytes(), &respSteg))
		assert.Equal(t, numan_error.CodeSteganoBanned, respSteg.Code)
		assert.Equal(t, "trace-map-403-stegano", respSteg.TraceID)
		assertMapNoSecretLeaks(t, logBuf.String(), wSteg.Body.String(), secrets)
	})

	t.Run("404 Not Found on missing or soft-deleted POI and missing user review emits debug logs without leaks", func(t *testing.T) {
		_, cleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "func_get_poi_review_by_user") {
				return nil, sql.ErrNoRows
			}
			return test.NewMockRows([]string{
				"id", "type", "title", "description", "latitude", "longitude", "address",
				"phone", "website", "rating", "comment_count", "media_ids", "google_maps_link", "apple_maps_link", "visibility", "created_at", "updated_at",
			}, nil), nil
		}, nil)
		defer cleanup()

		router := buildMapLoggingRouter(callerID, true, "trace-map-404", "sess-map-404", false, secrets)
		notFoundCases := []struct {
			method string
			path   string
			body   []byte
		}{
			{method: http.MethodPost, path: "/map/poi/review/set", body: []byte(`{"poi_id":7999,"rating":4,"content":"missing"}`)},
			{method: http.MethodPost, path: "/map/poi/review/set", body: []byte(`{"poi_id":7202,"rating":4,"content":"soft-deleted"}`)},
			{method: http.MethodPost, path: "/map/poi/review/get", body: []byte(`{"poi_id":7999,"limit":10}`)},
			{method: http.MethodPost, path: "/map/poi/review/get", body: []byte(`{"poi_id":7202,"limit":10}`)},
			{method: http.MethodDelete, path: "/map/poi/review/delete", body: []byte(`{"poi_id":7999}`)},
			{method: http.MethodDelete, path: "/map/poi/review/delete", body: []byte(`{"poi_id":7201}`)},
		}

		for _, tc := range notFoundCases {
			// Re-seed soft-deleted POI in case previous call evicted it from L1
			_ = object_cache_service.SetPOIObjectOnlyInCache(context.Background(), map_models.POIPayload{
				ID:         softDeletedPOIID,
				Type:       1,
				Title:      "Deleted POI",
				Latitude:   48.86,
				Longitude:  2.30,
				Address:    "Paris",
				Visibility: -1,
			})

			logBuf.Reset()
			w := performMapRequest(router, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusNotFound, w.Code, "route=%s %s body=%s resp=%s", tc.method, tc.path, string(tc.body), w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeNotFound, resp.Code)
			assert.Equal(t, "trace-map-404", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertMapNoSecretLeaks(t, logs, w.Body.String(), secrets)

			var sawNotFound bool
			for _, entry := range parseMapLogEntries(t, logs) {
				if entry["message"] == "http_client_error_response" {
					sawNotFound = true
					assert.Equal(t, "debug", entry["level"])
					assert.Equal(t, "trace-map-404", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeNotFound, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusNotFound), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawNotFound, "expected http_client_error_response debug log for %s %s", tc.method, tc.path)
		}
		_ = missingPOIID
	})

	t.Run("500 Database Error across all 4 routes sanitizes HTTP response and emits error logs without secret leaks", func(t *testing.T) {
		_, cleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New(secrets.DBInternal)
		}, nil)
		defer cleanup()

		router := buildMapLoggingRouter(callerID, true, "trace-map-500-db", "sess-map-500", false, secrets)
		dbErrorCases := []struct {
			method    string
			path      string
			body      []byte
			failGeoL1 bool
		}{
			{method: http.MethodPost, path: "/map/poi/get", body: []byte(`{"sw_lat":48.80,"sw_lng":2.25,"ne_lat":48.90,"ne_lng":2.35}`), failGeoL1: true},
			{method: http.MethodPost, path: "/map/poi/review/set", body: []byte(`{"poi_id":888801,"rating":5,"content":"db fail"}`)},
			{method: http.MethodPost, path: "/map/poi/review/get", body: []byte(`{"poi_id":7201,"limit":10,"offset":0}`)},
			{method: http.MethodDelete, path: "/map/poi/review/delete", body: []byte(`{"poi_id":7201}`)},
		}

		for _, tc := range dbErrorCases {
			if tc.failGeoL1 {
				fakeRedis.SetFailCmd("GEOSEARCH", numan_error.New("simulated geo error"))
			}
			logBuf.Reset()
			w := performMapRequest(router, tc.method, tc.path, tc.body, secrets)
			if tc.failGeoL1 {
				fakeRedis.SetFailCmd("GEOSEARCH", nil)
			}

			require.Equal(t, http.StatusInternalServerError, w.Code, "route=%s %s resp=%s", tc.method, tc.path, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeDatabaseError, resp.Code)
			assert.Equal(t, "trace-map-500-db", resp.TraceID)
			assert.NotEmpty(t, resp.Error)
			assert.NotContains(t, w.Body.String(), secrets.DBInternal)
			assert.NotContains(t, w.Body.String(), "10.0.0.99")

			logs := logBuf.String()
			for _, hdrSecret := range []string{secrets.JWT, secrets.HMACSig, secrets.HMACSecret, secrets.Password, secrets.TOTPSecret, secrets.DeviceID} {
				assert.NotContains(t, logs, hdrSecret)
				assert.NotContains(t, w.Body.String(), hdrSecret)
			}

			var sawHTTPError, sawAccessError bool
			for _, entry := range parseMapLogEntries(t, logs) {
				switch entry["message"] {
				case "http_error_response":
					sawHTTPError = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, "trace-map-500-db", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeDatabaseError, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				case "http_request_completed":
					sawAccessError = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawHTTPError, "expected http_error_response error log for %s %s", tc.method, tc.path)
			assert.True(t, sawAccessError, "expected http_request_completed error log for %s %s", tc.method, tc.path)
		}
	})

	t.Run("500 Write-Behind enqueue failure on set/delete emits error log with dep=redis and trace_id", func(t *testing.T) {
		router := buildMapLoggingRouter(callerID, true, "trace-map-500-wb", "sess-map-500-wb", false, secrets)

		// 1. SetPOIReviewHandler enqueue failure
		fakeRedis.SetFailCmd("RPUSH", numan_error.New("simulated rpush failure"))
		logBuf.Reset()
		wSet := performMapRequest(router, http.MethodPost, "/map/poi/review/set", []byte(`{"poi_id":7201,"rating":5,"content":"wb fail"}`), secrets)
		fakeRedis.SetFailCmd("RPUSH", nil)
		require.Equal(t, http.StatusInternalServerError, wSet.Code, "body=%s", wSet.Body.String())

		var respSet numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wSet.Body.Bytes(), &respSet))
		assert.Equal(t, numan_error.CodeInternalError, respSet.Code)
		assert.Equal(t, "trace-map-500-wb", respSet.TraceID)
		assertMapNoSecretLeaks(t, logBuf.String(), wSet.Body.String(), secrets)

		var sawSetEnqueueErr, sawSetHTTP500 bool
		for _, entry := range parseMapLogEntries(t, logBuf.String()) {
			switch entry["message"] {
			case "poi_review_upsert_enqueue_failed":
				sawSetEnqueueErr = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-map-500-wb", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_log.DepRedis, entry[numan_log.LogKeyDependency])
			case "http_error_response":
				sawSetHTTP500 = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, numan_error.CodeInternalError, entry[numan_log.LogKeyErrorCode])
			}
		}
		assert.True(t, sawSetEnqueueErr, "expected poi_review_upsert_enqueue_failed error log")
		assert.True(t, sawSetHTTP500, "expected http_error_response error log")

		// 2. DeletePOIReviewHandler enqueue failure (review was saved to L1 before RPUSH failed above)
		fakeRedis.SetFailCmd("RPUSH", numan_error.New("simulated rpush failure"))
		logBuf.Reset()
		wDel := performMapRequest(router, http.MethodDelete, "/map/poi/review/delete", []byte(`{"poi_id":7201}`), secrets)
		fakeRedis.SetFailCmd("RPUSH", nil)
		require.Equal(t, http.StatusInternalServerError, wDel.Code, "body=%s", wDel.Body.String())

		var respDel numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wDel.Body.Bytes(), &respDel))
		assert.Equal(t, numan_error.CodeInternalError, respDel.Code)
		assert.Equal(t, "trace-map-500-wb", respDel.TraceID)
		assertMapNoSecretLeaks(t, logBuf.String(), wDel.Body.String(), secrets)

		var sawDelEnqueueErr, sawDelHTTP500 bool
		for _, entry := range parseMapLogEntries(t, logBuf.String()) {
			switch entry["message"] {
			case "poi_review_delete_enqueue_failed":
				sawDelEnqueueErr = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-map-500-wb", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_log.DepRedis, entry[numan_log.LogKeyDependency])
			case "http_error_response":
				sawDelHTTP500 = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, numan_error.CodeInternalError, entry[numan_log.LogKeyErrorCode])
			}
		}
		assert.True(t, sawDelEnqueueErr, "expected poi_review_delete_enqueue_failed error log")
		assert.True(t, sawDelHTTP500, "expected http_error_response error log")
	})

	t.Run("500 Redis unavailable emits error log with trace_id and user_id without leaking secrets", func(t *testing.T) {
		restoreRedis := test.DisableTestRedis(t)
		defer restoreRedis()

		router := buildMapLoggingRouter(callerID, true, "trace-map-500-redis", "sess-map-500-redis", false, secrets)
		for _, rt := range routes[1:] {
			logBuf.Reset()
			w := performMapRequest(router, rt.method, rt.path, rt.body, secrets)
			require.Equal(t, http.StatusInternalServerError, w.Code, "route=%s %s body=%s", rt.method, rt.path, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeCacheError, resp.Code)
			assert.Equal(t, "trace-map-500-redis", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertMapNoSecretLeaks(t, logs, w.Body.String(), secrets)

			var sawErrorLog bool
			for _, entry := range parseMapLogEntries(t, logs) {
				if entry["message"] == "http_error_response" {
					sawErrorLog = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, "trace-map-500-redis", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(callerID), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeCacheError, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawErrorLog, "expected http_error_response error log for %s %s", rt.method, rt.path)
		}
	})
}
