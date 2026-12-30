package map_handlers

import (
	"bytes"
	"context"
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

type adminMapTestSecrets struct {
	JWT        string
	HMACSig    string
	HMACSecret string
	Password   string
	TOTPSecret string
	DeviceID   string
	DBInternal string
}

func defaultAdminMapTestSecrets() adminMapTestSecrets {
	return adminMapTestSecrets{
		JWT:        "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.SENTINEL_ADMIN_MAP_JWT.sentinel_sig",
		HMACSig:    "deadbeefcafebabe_SENTINEL_ADMIN_MAP_HMAC_SIG_998877",
		HMACSecret: "SENTINEL_ADMIN_MAP_HMAC_SECRET_DO_NOT_LOG_123456",
		Password:   "SENTINEL_ADMIN_MAP_PASSWORD_HASH_BCRYPT",
		TOTPSecret: "SENTINEL_ADMIN_MAP_TOTP_BASE32_SECRET",
		DeviceID:   "SENTINEL_ADMIN_MAP_FIREBASE_DEVICE_ID_987654",
		DBInternal: "pq: password=SENTINEL_DB_PASS host=10.0.0.99",
	}
}

func captureAdminMapTestLogger(t *testing.T) *bytes.Buffer {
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

func buildAdminMapLoggingRouter(userIDVal any, hasUser bool, traceID, sessionID string, withAdminGuard bool, directGrade *int, secrets adminMapTestSecrets) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(middleware.AccessLogMiddleware())
	r.Use(middleware.ClientMetaMiddleware())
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
		if directGrade != nil {
			c.Set("user_grade", *directGrade)
		}
		c.Set("firebaseInstallationID", secrets.DeviceID)
		c.Set("hmac_secret", secrets.HMACSecret)
		c.Set("totp_secret", secrets.TOTPSecret)
		c.Next()
	})

	admin := r.Group("/admin")
	if withAdminGuard {
		admin.Use(middleware.AdminGuard())
	}
	admin.POST("/map/poi/import", ImportPOIsHandler)
	admin.POST("/map/poi/set", SetPOIHandler)
	admin.PUT("/map/poi/update", UpdatePOIHandler)
	admin.DELETE("/map/poi/delete", DeletePOIHandler)

	return r
}

func performAdminMapRequest(r *gin.Engine, method, path, remoteAddr string, body []byte, secrets adminMapTestSecrets) *httptest.ResponseRecorder {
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
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func assertAdminMapNoSecretLeaks(t *testing.T, logs string, respBody string, secrets adminMapTestSecrets) {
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

func parseAdminMapLogEntries(t *testing.T, logs string) []map[string]any {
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

func seedAdminMapUsers(t *testing.T, adminID, regularID int64) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, redis.UsersLite.SetObject(ctx, adminID, lite_models.UserLiteRequest{
		ID:       adminID,
		Username: "admin_map_user",
		Grade:    variables.UserGradeAdmin,
	}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, regularID, lite_models.UserLiteRequest{
		ID:       regularID,
		Username: "regular_map_user",
		Grade:    variables.UserGradeUser,
	}))
}

func TestAdminMapHandlers_NominalStructuredLoggingAndWriteBehind(t *testing.T) {
	t.Setenv("WIREGUARD_SUBNET", "10.8.0.0/24")
	fakeRedis := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))

	const (
		adminID   = int64(4101)
		regularID = int64(4102)
		wgAddr    = "10.8.0.5:44321"
	)
	seedAdminMapUsers(t, adminID, regularID)
	logBuf := captureAdminMapTestLogger(t)
	secrets := defaultAdminMapTestSecrets()

	t.Run("POST /admin/map/poi/import nominal 200 updates L1+GEO, enqueues write-behind, and logs without leaks", func(t *testing.T) {
		logBuf.Reset()
		r := buildAdminMapLoggingRouter(adminID, true, "trace-adm-map-import-200", "sess-adm-map-import", true, nil, secrets)
		body, err := json.Marshal(map_models.ImportPOIsInput{
			POIs: []map_models.CreatePOIItemInput{
				{
					ID:          9101,
					Type:        1,
					Title:       "Musée d'Orsay",
					Description: "Esplanade Valéry Giscard d'Estaing",
					Latitude:    48.8600,
					Longitude:   2.3266,
					Address:     "Paris 7e",
					Rating:      4.9,
				},
			},
		})
		require.NoError(t, err)

		w := performAdminMapRequest(r, http.MethodPost, "/admin/map/poi/import", wgAddr, body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out map_models.ImportPOIsOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, 1, out.ImportedCount)
		assert.Equal(t, []int64{9101}, out.POIIDs)

		// Verify L1 Object Cache + GEO Index
		cached, errCache := object_cache_service.GetPOIFromObjectCache(context.Background(), 9101)
		require.NoError(t, errCache)
		assert.Equal(t, "Musée d'Orsay", cached.Title)
		geoIDs, errGeo := object_cache_service.SearchPOIIDsInBBox(context.Background(), 48.80, 2.25, 48.90, 2.40)
		require.NoError(t, errGeo)
		assert.Contains(t, geoIDs, int64(9101))

		// Verify Write-Behind event enqueued
		events := test.ReadWriteBehindEvents(t, fakeRedis)
		var sawImportWB bool
		for _, evt := range events {
			if evt.Type == redis.EntityPOI && evt.Action == redis.ActionCreate && evt.ID == 9101 && evt.Targets == redis.TargetPostgres {
				sawImportWB = true
			}
		}
		assert.True(t, sawImportWB, "expected EntityPOI ActionCreate TargetPostgres write-behind event")

		logs := logBuf.String()
		assertAdminMapNoSecretLeaks(t, logs, w.Body.String(), secrets)

		var sawImportedLog, sawAccessLog bool
		for _, entry := range parseAdminMapLogEntries(t, logs) {
			switch entry["message"] {
			case "pois_bulk_imported":
				sawImportedLog = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-adm-map-import-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(adminID), entry[numan_log.LogKeyUserID])
				assert.Equal(t, float64(adminID), entry["admin_id"])
				assert.Equal(t, numan_log.ActionCreate, entry[numan_log.LogKeyAction])
				assert.Equal(t, float64(1), entry[numan_log.LogKeyCount])
			case "http_request_completed":
				sawAccessLog = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-adm-map-import-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(adminID), entry[numan_log.LogKeyUserID])
				assert.Equal(t, "sess-adm-map-import", entry[numan_log.LogKeySessionID])
				assert.Equal(t, http.MethodPost, entry[numan_log.LogKeyMethod])
				assert.Equal(t, "/admin/map/poi/import", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawImportedLog, "expected pois_bulk_imported info log")
		assert.True(t, sawAccessLog, "expected http_request_completed info log")
	})

	t.Run("POST /admin/map/poi/set nominal 200 updates L1+GEO, enqueues POI+LCEN write-behind, and logs without leaks", func(t *testing.T) {
		logBuf.Reset()
		r := buildAdminMapLoggingRouter(adminID, true, "trace-adm-map-set-200", "sess-adm-map-set", true, nil, secrets)
		body, err := json.Marshal(map_models.SetPOIInput{
			ID:          9102,
			Type:        2,
			Title:       "Café de Flore",
			Description: "Boulevard Saint-Germain",
			Latitude:    48.8540,
			Longitude:   2.3325,
			Address:     "172 Bd Saint-Germain, Paris",
			Rating:      4.6,
		})
		require.NoError(t, err)

		w := performAdminMapRequest(r, http.MethodPost, "/admin/map/poi/set", wgAddr, body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out map_models.SetPOIOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, 1, out.CreatedCount)
		assert.Equal(t, []int64{9102}, out.POIIDs)

		cached, errCache := object_cache_service.GetPOIFromObjectCache(context.Background(), 9102)
		require.NoError(t, errCache)
		assert.Equal(t, "Café de Flore", cached.Title)

		events := test.ReadWriteBehindEvents(t, fakeRedis)
		var sawPOICreate, sawLCENCreate bool
		for _, evt := range events {
			if evt.Type == redis.EntityPOI && evt.Action == redis.ActionCreate && evt.ID == 9102 && evt.Targets == redis.TargetPostgres {
				sawPOICreate = true
			}
			if evt.Type == redis.EntityLCENLog && evt.Action == redis.ActionCreate && evt.Targets == redis.TargetPostgres {
				sawLCENCreate = true
			}
		}
		assert.True(t, sawPOICreate, "expected EntityPOI ActionCreate write-behind event")
		assert.True(t, sawLCENCreate, "expected EntityLCENLog ActionCreate write-behind event")

		logs := logBuf.String()
		assertAdminMapNoSecretLeaks(t, logs, w.Body.String(), secrets)

		var sawCreatedLog, sawAccessLog bool
		for _, entry := range parseAdminMapLogEntries(t, logs) {
			switch entry["message"] {
			case "pois_created":
				sawCreatedLog = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-adm-map-set-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(adminID), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_log.ActionCreate, entry[numan_log.LogKeyAction])
				assert.Equal(t, float64(1), entry[numan_log.LogKeyCount])
			case "http_request_completed":
				sawAccessLog = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "/admin/map/poi/set", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawCreatedLog, "expected pois_created info log")
		assert.True(t, sawAccessLog, "expected http_request_completed info log")
	})

	t.Run("PUT /admin/map/poi/update nominal 200 updates L1, enqueues write-behind, and logs without leaks", func(t *testing.T) {
		logBuf.Reset()
		r := buildAdminMapLoggingRouter(adminID, true, "trace-adm-map-upd-200", "sess-adm-map-upd", true, nil, secrets)
		newTitle := "Café de Flore — Rive Gauche"
		body, err := json.Marshal(map_models.UpdatePOIInput{
			ID:    9102,
			Title: &newTitle,
		})
		require.NoError(t, err)

		w := performAdminMapRequest(r, http.MethodPut, "/admin/map/poi/update", wgAddr, body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out map_models.UpdatePOIOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, 1, out.UpdatedCount)
		require.Len(t, out.POIs, 1)
		assert.Equal(t, newTitle, out.POIs[0].Title)

		cached, errCache := object_cache_service.GetPOIFromObjectCache(context.Background(), 9102)
		require.NoError(t, errCache)
		assert.Equal(t, newTitle, cached.Title)

		events := test.ReadWriteBehindEvents(t, fakeRedis)
		var sawUpdateWB bool
		for _, evt := range events {
			if evt.Type == redis.EntityPOI && evt.Action == redis.ActionUpdate && evt.ID == 9102 && evt.Targets == redis.TargetPostgres {
				sawUpdateWB = true
			}
		}
		assert.True(t, sawUpdateWB, "expected EntityPOI ActionUpdate TargetPostgres write-behind event")

		logs := logBuf.String()
		assertAdminMapNoSecretLeaks(t, logs, w.Body.String(), secrets)

		var sawUpdatedLog, sawAccessLog bool
		for _, entry := range parseAdminMapLogEntries(t, logs) {
			switch entry["message"] {
			case "pois_updated":
				sawUpdatedLog = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-adm-map-upd-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(adminID), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_log.ActionUpdate, entry[numan_log.LogKeyAction])
				assert.Equal(t, float64(1), entry[numan_log.LogKeyCount])
			case "http_request_completed":
				sawAccessLog = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, http.MethodPut, entry[numan_log.LogKeyMethod])
				assert.Equal(t, "/admin/map/poi/update", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawUpdatedLog, "expected pois_updated info log")
		assert.True(t, sawAccessLog, "expected http_request_completed info log")
	})

	t.Run("DELETE /admin/map/poi/delete nominal 200 purges L1, enqueues soft-delete+LCEN write-behind, and logs without leaks", func(t *testing.T) {
		logBuf.Reset()
		r := buildAdminMapLoggingRouter(adminID, true, "trace-adm-map-del-200", "sess-adm-map-del", true, nil, secrets)
		body, err := json.Marshal(map_models.DeletePOIInput{
			POIIDs: []int64{9102},
		})
		require.NoError(t, err)

		w := performAdminMapRequest(r, http.MethodDelete, "/admin/map/poi/delete", wgAddr, body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out map_models.DeletePOIOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, 1, out.DeletedCount)
		assert.Equal(t, []int64{9102}, out.POIIDs)

		_, errCache := object_cache_service.GetPOIFromObjectCache(context.Background(), 9102)
		require.Error(t, errCache, "deleted POI should be purged from L1 object cache")

		events := test.ReadWriteBehindEvents(t, fakeRedis)
		var sawDeleteWB, sawLCENDelete bool
		for _, evt := range events {
			if evt.Type == redis.EntityPOI && evt.Action == redis.ActionDelete && evt.ID == 9102 && evt.Targets == redis.TargetPostgres {
				sawDeleteWB = true
			}
			if evt.Type == redis.EntityLCENLog && evt.Action == redis.ActionCreate && evt.Targets == redis.TargetPostgres {
				sawLCENDelete = true
			}
		}
		assert.True(t, sawDeleteWB, "expected EntityPOI ActionDelete TargetPostgres write-behind event")
		assert.True(t, sawLCENDelete, "expected EntityLCENLog ActionCreate TargetPostgres write-behind event")

		logs := logBuf.String()
		assertAdminMapNoSecretLeaks(t, logs, w.Body.String(), secrets)

		var sawDeletedLog, sawAccessLog bool
		for _, entry := range parseAdminMapLogEntries(t, logs) {
			switch entry["message"] {
			case "pois_soft_deleted":
				sawDeletedLog = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-adm-map-del-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(adminID), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_log.ActionSoftDelete, entry[numan_log.LogKeyAction])
				assert.Equal(t, float64(1), entry[numan_log.LogKeyCount])
			case "http_request_completed":
				sawAccessLog = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, http.MethodDelete, entry[numan_log.LogKeyMethod])
				assert.Equal(t, "/admin/map/poi/delete", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawDeletedLog, "expected pois_soft_deleted info log")
		assert.True(t, sawAccessLog, "expected http_request_completed info log")
	})
}

func TestAdminMapHandlers_ErrorEnvelopesAndStructuredLogging(t *testing.T) {
	t.Setenv("WIREGUARD_SUBNET", "10.8.0.0/24")
	fakeRedis := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))

	const (
		adminID          = int64(4201)
		regularID        = int64(4202)
		poiID            = int64(9201)
		softDeletedPOIID = int64(9202)
		wgAddr           = "10.8.0.5:44321"
		publicAddr       = "203.0.113.55:44321"
	)
	seedAdminMapUsers(t, adminID, regularID)

	now := domain.NowMillis()
	require.NoError(t, object_cache_service.SetPOIInObjectCache(context.Background(), map_models.POIPayload{
		ID:         poiID,
		Type:       1,
		Title:      "Place des Vosges",
		Latitude:   48.8556,
		Longitude:  2.3655,
		Address:    "Paris 4e",
		Visibility: variables.POIVisibilityPublic,
		CreatedAt:  now,
		UpdatedAt:  now,
	}))
	require.NoError(t, object_cache_service.SetPOIObjectOnlyInCache(context.Background(), map_models.POIPayload{
		ID:         softDeletedPOIID,
		Type:       1,
		Title:      "Soft Deleted POI",
		Latitude:   48.8600,
		Longitude:  2.3000,
		Address:    "Paris",
		Visibility: variables.POIVisibilitySoftDeleted,
		CreatedAt:  now,
		UpdatedAt:  now,
	}))

	logBuf := captureAdminMapTestLogger(t)
	secrets := defaultAdminMapTestSecrets()

	routes := []struct {
		method string
		path   string
		body   []byte
	}{
		{method: http.MethodPost, path: "/admin/map/poi/import", body: []byte(`{"pois":[{"id":9301,"type":1,"title":"Import POI","latitude":48.85,"longitude":2.35,"address":"Paris"}]}`)},
		{method: http.MethodPost, path: "/admin/map/poi/set", body: []byte(`{"id":9302,"type":1,"title":"Set POI","latitude":48.85,"longitude":2.35,"address":"Paris"}`)},
		{method: http.MethodPut, path: "/admin/map/poi/update", body: []byte(`{"id":9201,"title":"Updated Place des Vosges"}`)},
		{method: http.MethodDelete, path: "/admin/map/poi/delete", body: []byte(`{"poi_ids":[9201]}`)},
	}

	t.Run("404 WireGuard stealth and 403 non-admin across all 4 routes emit structured logs with no secret leaks", func(t *testing.T) {
		adminRouter := buildAdminMapLoggingRouter(adminID, true, "trace-adm-map-wg404", "sess-adm-map-wg", true, nil, secrets)
		nonAdminRouter := buildAdminMapLoggingRouter(regularID, true, "trace-adm-map-403", "sess-adm-map-403", true, nil, secrets)

		for _, rt := range routes {
			// 1. Non-WireGuard IP -> 404 stealth
			logBuf.Reset()
			wNonWG := performAdminMapRequest(adminRouter, rt.method, rt.path, publicAddr, rt.body, secrets)
			require.Equal(t, http.StatusNotFound, wNonWG.Code, "route=%s %s", rt.method, rt.path)

			var respNonWG numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wNonWG.Body.Bytes(), &respNonWG))
			assert.Equal(t, numan_error.CodeNotFound, respNonWG.Code)
			assert.Equal(t, "trace-adm-map-wg404", respNonWG.TraceID)
			assertAdminMapNoSecretLeaks(t, logBuf.String(), wNonWG.Body.String(), secrets)

			// 2. WireGuard IP + regular user -> 403 FORBIDDEN_ACCESS
			logBuf.Reset()
			w403 := performAdminMapRequest(nonAdminRouter, rt.method, rt.path, wgAddr, rt.body, secrets)
			require.Equal(t, http.StatusForbidden, w403.Code, "route=%s %s", rt.method, rt.path)

			var resp403 numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w403.Body.Bytes(), &resp403))
			assert.Equal(t, numan_error.CodeForbidden, resp403.Code)
			assert.Equal(t, "trace-adm-map-403", resp403.TraceID)
			assertAdminMapNoSecretLeaks(t, logBuf.String(), w403.Body.String(), secrets)

			var sawSecWarn bool
			for _, entry := range parseAdminMapLogEntries(t, logBuf.String()) {
				if entry["message"] == "http_security_error_response" {
					sawSecWarn = true
					assert.Equal(t, "warn", entry["level"])
					assert.Equal(t, "trace-adm-map-403", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(regularID), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeForbidden, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusForbidden), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawSecWarn, "expected http_security_error_response warn log on 403 for %s %s", rt.method, rt.path)
		}

		// 3. Direct handler check (ensureAdminPrivilege) with moderator grade -> 403 FORBIDDEN_ACCESS
		modGrade := variables.UserGradeModerator
		directModRouter := buildAdminMapLoggingRouter(regularID, true, "trace-adm-map-mod403", "sess-adm-map-mod", false, &modGrade, secrets)
		for _, rt := range routes {
			logBuf.Reset()
			wMod := performAdminMapRequest(directModRouter, rt.method, rt.path, wgAddr, rt.body, secrets)
			require.Equal(t, http.StatusForbidden, wMod.Code)
			var respMod numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wMod.Body.Bytes(), &respMod))
			assert.Equal(t, numan_error.CodeForbidden, respMod.Code)
			assertAdminMapNoSecretLeaks(t, logBuf.String(), wMod.Body.String(), secrets)
		}
	})

	t.Run("401 missing, corrupt, or zero userID across all 4 routes emits warn logs and no secret leaks", func(t *testing.T) {
		for _, rt := range routes {
			// Missing userID (direct handler and AdminGuard) -> 401 USER_NOT_IDENTIFIED
			logBuf.Reset()
			rMissing := buildAdminMapLoggingRouter(nil, false, "trace-adm-map-401-miss", "sess-adm-map-401", true, nil, secrets)
			wMissing := performAdminMapRequest(rMissing, rt.method, rt.path, wgAddr, rt.body, secrets)
			require.Equal(t, http.StatusUnauthorized, wMissing.Code, "route=%s %s", rt.method, rt.path)

			var respMiss numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wMissing.Body.Bytes(), &respMiss))
			assert.Equal(t, numan_error.CodeUserIsNotIdentified, respMiss.Code)
			assert.Equal(t, "trace-adm-map-401-miss", respMiss.TraceID)
			assertAdminMapNoSecretLeaks(t, logBuf.String(), wMissing.Body.String(), secrets)

			var sawSecWarn bool
			for _, entry := range parseAdminMapLogEntries(t, logBuf.String()) {
				if entry["message"] == "http_security_error_response" {
					sawSecWarn = true
					assert.Equal(t, "warn", entry["level"])
					assert.Equal(t, numan_error.CodeUserIsNotIdentified, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusUnauthorized), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawSecWarn)

			// Direct handler missing userID (without AdminGuard) -> 401 USER_NOT_IDENTIFIED
			logBuf.Reset()
			rDirectMissing := buildAdminMapLoggingRouter(nil, false, "trace-adm-map-401-direct", "sess-adm-map-401", false, nil, secrets)
			wDirectMiss := performAdminMapRequest(rDirectMissing, rt.method, rt.path, wgAddr, rt.body, secrets)
			require.Equal(t, http.StatusUnauthorized, wDirectMiss.Code)
			assertAdminMapNoSecretLeaks(t, logBuf.String(), wDirectMiss.Body.String(), secrets)

			// Corrupt userID type -> 401 UNAUTHORIZED
			logBuf.Reset()
			rCorrupt := buildAdminMapLoggingRouter(struct{}{}, true, "trace-adm-map-401-corrupt", "sess-adm-map-401", true, nil, secrets)
			wCorrupt := performAdminMapRequest(rCorrupt, rt.method, rt.path, wgAddr, rt.body, secrets)
			require.Equal(t, http.StatusUnauthorized, wCorrupt.Code)

			var respCorrupt numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wCorrupt.Body.Bytes(), &respCorrupt))
			assert.Equal(t, numan_error.CodeUnauthorized, respCorrupt.Code)
			assert.Equal(t, "trace-adm-map-401-corrupt", respCorrupt.TraceID)
			assertAdminMapNoSecretLeaks(t, logBuf.String(), wCorrupt.Body.String(), secrets)

			// Zero userID -> 401 UNAUTHORIZED via AdminGuard
			logBuf.Reset()
			rZero := buildAdminMapLoggingRouter(int64(0), true, "trace-adm-map-401-zero", "sess-adm-map-401", true, nil, secrets)
			wZero := performAdminMapRequest(rZero, rt.method, rt.path, wgAddr, rt.body, secrets)
			require.Equal(t, http.StatusUnauthorized, wZero.Code)
			assertAdminMapNoSecretLeaks(t, logBuf.String(), wZero.Body.String(), secrets)
		}
	})

	t.Run("400 invalid userID string and payload validation errors emit sanitized PublicErrorResponse and debug logs", func(t *testing.T) {
		for _, rt := range routes {
			logBuf.Reset()
			rBadUID := buildAdminMapLoggingRouter("not-a-number", true, "trace-adm-map-400-uid", "sess-adm-map-400", false, nil, secrets)
			wBadUID := performAdminMapRequest(rBadUID, rt.method, rt.path, wgAddr, rt.body, secrets)
			require.Equal(t, http.StatusBadRequest, wBadUID.Code)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wBadUID.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-adm-map-400-uid", resp.TraceID)
			assertAdminMapNoSecretLeaks(t, logBuf.String(), wBadUID.Body.String(), secrets)
		}

		adminRouter := buildAdminMapLoggingRouter(adminID, true, "trace-adm-map-400-val", "sess-adm-map-400", true, nil, secrets)
		tooLongDesc := strings.Repeat("x", variables.MaxPOIDescriptionLength+1)
		tooLongDescSetBody, err := json.Marshal(map_models.SetPOIInput{
			ID:          9303,
			Type:        1,
			Title:       "Valid Title",
			Description: tooLongDesc,
			Latitude:    48.85,
			Longitude:   2.35,
		})
		require.NoError(t, err)

		cases := []struct {
			method string
			path   string
			body   []byte
		}{
			{method: http.MethodPost, path: "/admin/map/poi/import", body: []byte(`{malformed`)},
			{method: http.MethodPost, path: "/admin/map/poi/import", body: []byte(`{"pois":[]}`)},
			{method: http.MethodPost, path: "/admin/map/poi/import", body: []byte(`{"pois":[{"id":1,"title":"A","latitude":48.85,"longitude":2.35},{"id":1,"title":"B","latitude":48.85,"longitude":2.35}]}`)},
			{method: http.MethodPost, path: "/admin/map/poi/import", body: []byte(`{"pois":[{"id":2,"title":"BadCoords","latitude":95.0,"longitude":2.35}]}`)},
			{method: http.MethodPost, path: "/admin/map/poi/set", body: []byte(`{malformed`)},
			{method: http.MethodPost, path: "/admin/map/poi/set", body: []byte(`{"id":9304,"latitude":48.85,"longitude":2.35}`)},
			{method: http.MethodPost, path: "/admin/map/poi/set", body: tooLongDescSetBody},
			{method: http.MethodPost, path: "/admin/map/poi/set", body: []byte(`{"id":9305,"title":"BadLng","latitude":48.85,"longitude":190.0}`)},
			{method: http.MethodPut, path: "/admin/map/poi/update", body: []byte(`{malformed`)},
			{method: http.MethodPut, path: "/admin/map/poi/update", body: []byte(`{"id":0,"title":"MissingID"}`)},
			{method: http.MethodPut, path: "/admin/map/poi/update", body: []byte(`{"id":9201,"latitude":95.0}`)},
			{method: http.MethodDelete, path: "/admin/map/poi/delete", body: []byte(`{malformed`)},
			{method: http.MethodDelete, path: "/admin/map/poi/delete", body: []byte(`{"poi_ids":[]}`)},
			{method: http.MethodDelete, path: "/admin/map/poi/delete", body: []byte(`{"poi_ids":[0]}`)},
		}

		for _, tc := range cases {
			logBuf.Reset()
			w := performAdminMapRequest(adminRouter, tc.method, tc.path, wgAddr, tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "route=%s %s body=%s resp=%s", tc.method, tc.path, string(tc.body), w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-adm-map-400-val", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertAdminMapNoSecretLeaks(t, logs, w.Body.String(), secrets)

			var sawClientErr, sawAccess bool
			for _, entry := range parseAdminMapLogEntries(t, logs) {
				if entry["message"] == "http_client_error_response" {
					sawClientErr = true
					assert.Equal(t, "debug", entry["level"])
					assert.Equal(t, "trace-adm-map-400-val", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(adminID), entry[numan_log.LogKeyUserID])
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

	t.Run("404 Not Found on update of missing or soft-deleted POI sanitizes L3 errors and emits logs without leaks", func(t *testing.T) {
		_, cleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New(secrets.DBInternal)
		}, nil)
		defer cleanup()

		adminRouter := buildAdminMapLoggingRouter(adminID, true, "trace-adm-map-404", "sess-adm-map-404", true, nil, secrets)
		for _, body := range [][]byte{
			[]byte(`{"id":999999,"title":"Missing POI"}`),
			[]byte(`{"id":9202,"title":"Soft Deleted POI"}`),
		} {
			logBuf.Reset()
			w := performAdminMapRequest(adminRouter, http.MethodPut, "/admin/map/poi/update", wgAddr, body, secrets)
			require.Equal(t, http.StatusNotFound, w.Code, "body=%s resp=%s", string(body), w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeNotFound, resp.Code)
			assert.Equal(t, "trace-adm-map-404", resp.TraceID)
			assert.NotContains(t, w.Body.String(), secrets.DBInternal)
			assert.NotContains(t, w.Body.String(), "10.0.0.99")

			logs := logBuf.String()
			for _, hdrSecret := range []string{secrets.JWT, secrets.HMACSig, secrets.HMACSecret, secrets.Password, secrets.TOTPSecret, secrets.DeviceID} {
				assert.NotContains(t, logs, hdrSecret)
				assert.NotContains(t, w.Body.String(), hdrSecret)
			}
			assert.Contains(t, logs, `"http_client_error_response"`)
		}
	})

	t.Run("500 Cache unavailable across all 4 routes emits error logs with trace_id and user_id without leaks", func(t *testing.T) {
		// Use direct router (no AdminGuard Redis lookup) so handler/service Redis call triggers 500 CACHE_ERROR
		adminGrade := variables.UserGradeAdmin
		directRouter := buildAdminMapLoggingRouter(adminID, true, "trace-adm-map-500-cache", "sess-adm-map-500", false, &adminGrade, secrets)

		restoreRedis := test.DisableTestRedis(t)
		defer restoreRedis()

		for _, rt := range routes {
			logBuf.Reset()
			w := performAdminMapRequest(directRouter, rt.method, rt.path, wgAddr, rt.body, secrets)
			require.Equal(t, http.StatusInternalServerError, w.Code, "route=%s %s resp=%s", rt.method, rt.path, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeCacheError, resp.Code)
			assert.Equal(t, "trace-adm-map-500-cache", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertAdminMapNoSecretLeaks(t, logs, w.Body.String(), secrets)

			var sawHTTPErr, sawAccessErr bool
			for _, entry := range parseAdminMapLogEntries(t, logs) {
				switch entry["message"] {
				case "http_error_response":
					sawHTTPErr = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, "trace-adm-map-500-cache", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(adminID), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeCacheError, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				case "http_request_completed":
					sawAccessErr = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawHTTPErr, "expected http_error_response error log for %s %s", rt.method, rt.path)
			assert.True(t, sawAccessErr, "expected http_request_completed error log for %s %s", rt.method, rt.path)
		}
	})

	t.Run("500 Write-Behind enqueue failure across all 4 routes emits dep=redis error log and sanitized 500", func(t *testing.T) {
		// Re-seed POI 9201 in case earlier tests modified/deleted it
		require.NoError(t, object_cache_service.SetPOIInObjectCache(context.Background(), map_models.POIPayload{
			ID:         poiID,
			Type:       1,
			Title:      "Place des Vosges",
			Latitude:   48.8556,
			Longitude:  2.3655,
			Address:    "Paris 4e",
			Visibility: variables.POIVisibilityPublic,
			CreatedAt:  now,
			UpdatedAt:  now,
		}))

		adminRouter := buildAdminMapLoggingRouter(adminID, true, "trace-adm-map-500-wb", "sess-adm-map-500-wb", true, nil, secrets)

		wbCases := []struct {
			method      string
			path        string
			body        []byte
			expectedLog string
		}{
			{method: http.MethodPost, path: "/admin/map/poi/import", body: routes[0].body, expectedLog: "poi_import_enqueue_failed"},
			{method: http.MethodPost, path: "/admin/map/poi/set", body: routes[1].body, expectedLog: "poi_create_enqueue_failed"},
			{method: http.MethodPut, path: "/admin/map/poi/update", body: routes[2].body, expectedLog: "poi_update_enqueue_failed"},
			{method: http.MethodDelete, path: "/admin/map/poi/delete", body: routes[3].body, expectedLog: "poi_soft_delete_enqueue_failed"},
		}

		for _, tc := range wbCases {
			fakeRedis.SetFailCmd("RPUSH", numan_error.New("simulated rpush failure"))
			logBuf.Reset()
			w := performAdminMapRequest(adminRouter, tc.method, tc.path, wgAddr, tc.body, secrets)
			fakeRedis.SetFailCmd("RPUSH", nil)

			require.Equal(t, http.StatusInternalServerError, w.Code, "route=%s %s resp=%s", tc.method, tc.path, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInternalError, resp.Code)
			assert.Equal(t, "trace-adm-map-500-wb", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertAdminMapNoSecretLeaks(t, logs, w.Body.String(), secrets)

			var sawEnqueueErr, sawHTTP500 bool
			for _, entry := range parseAdminMapLogEntries(t, logs) {
				switch entry["message"] {
				case tc.expectedLog:
					sawEnqueueErr = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, "trace-adm-map-500-wb", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(adminID), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_log.DepRedis, entry[numan_log.LogKeyDependency])
				case "http_error_response":
					sawHTTP500 = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, numan_error.CodeInternalError, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawEnqueueErr, "expected %s error log for %s %s", tc.expectedLog, tc.method, tc.path)
			assert.True(t, sawHTTP500, "expected http_error_response error log for %s %s", tc.method, tc.path)
		}
	})
}
