package community_recommendation_handlers_test

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/community_recommendation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/community_recommendation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type communityRecoTestSecrets struct {
	JWT        string
	HMACSig    string
	HMACSecret string
	Password   string
	TOTP       string
	DeviceID   string
	DBInternal string
}

func defaultCommunityRecoTestSecrets() communityRecoTestSecrets {
	return communityRecoTestSecrets{
		JWT:        "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.SENTINEL_COMM_RECO_JWT.sig",
		HMACSig:    "deadbeefcafebabe_SENTINEL_COMM_RECO_HMAC_SIG",
		HMACSecret: "SENTINEL_COMM_RECO_HMAC_SECRET_DO_NOT_LOG",
		Password:   "SENTINEL_COMM_RECO_PASSWORD_HASH_BCRYPT",
		TOTP:       "SENTINEL_COMM_RECO_TOTP_BASE32_SECRET",
		DeviceID:   "SENTINEL_COMM_RECO_FIREBASE_DEVICE_ID",
		DBInternal: "pq: password=SENTINEL_DB_SECRET host=10.0.0.99 dbname=numan",
	}
}

func captureCommunityRecoLogger(t *testing.T) *bytes.Buffer {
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

func seedCommunityRecoLoggingFixtures(t *testing.T) {
	t.Helper()
	ctx := context.Background()

	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(1), lite_models.UserLiteRequest{
		ID:       1,
		Username: "admin_comm_reco",
		Grade:    variables.UserGradeAdmin,
	}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(2), lite_models.UserLiteRequest{
		ID:       2,
		Username: "regular_comm_reco",
		Grade:    variables.UserGradeUser,
	}))

	for _, conv := range []conversation_models.ConversationPayload{
		{
			ID:          3101,
			Type:        variables.ConversationTypeCommunityPub,
			Title:       "Go France Logging",
			Description: "Communauté Go FR",
			State:       variables.ConversationStateActive,
			Lang:        "fr",
			IsPartner:   true,
		},
		{
			ID:          4101,
			Type:        variables.ConversationTypeCommunityPub,
			Title:       "Numan Official Logging",
			Description: "Communauté officielle",
			State:       variables.ConversationStateActive,
			Lang:        "fr",
		},
		{
			ID:          4102,
			Type:        variables.ConversationTypeCommunityPub,
			Title:       "Numan Displaced Logging",
			Description: "Ancienne communauté épinglée",
			State:       variables.ConversationStateActive,
			Lang:        "fr",
			PinSlot:     1,
		},
	} {
		require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conv))
		require.NoError(t, redis.ConvMeta.SetObject(ctx, conv.ID, service.ToConvLiteRequest(conv)))
	}

	require.NoError(t, cache_service.ReplaceRankedCommunitiesByLang(ctx, "fr", []cache_service.RankedCommunityEntry{
		{ConversationID: 3101, Score: 42.5},
	}))
}

func buildCommunityRecoLoggingRouter(userIDVal any, hasUser bool, traceID string, secrets communityRecoTestSecrets) *gin.Engine {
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

	r.POST("/communities/recommendations", community_recommendation_handlers.GetCommunityRecommendationsHandler)

	admin := r.Group("/admin")
	admin.Use(middleware.AdminGuard())
	admin.POST("/communities/pin", community_recommendation_handlers.PinCommunityHandler)
	admin.POST("/communities/unpin", community_recommendation_handlers.UnpinCommunityHandler)
	admin.POST("/communities/partner", community_recommendation_handlers.SetPartnerHandler)

	return r
}

func performCommunityRecoRequest(r *gin.Engine, path, remoteAddr string, body []byte, secrets communityRecoTestSecrets) *httptest.ResponseRecorder {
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
	req.Header.Set("X-Device-ID", secrets.DeviceID)
	req.Header.Set("X-Password-Hash", secrets.Password)
	req.Header.Set("X-TOTP-Secret", secrets.TOTP)
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func assertCommunityRecoNoSecretLeaks(t *testing.T, logs, respBody string, secrets communityRecoTestSecrets) {
	t.Helper()
	for _, secret := range []string{
		secrets.JWT,
		secrets.HMACSig,
		secrets.HMACSecret,
		secrets.Password,
		secrets.TOTP,
		secrets.DeviceID,
	} {
		assert.NotContains(t, logs, secret, "structured logs must never contain secret %q", secret)
		assert.NotContains(t, respBody, secret, "HTTP response must never contain secret %q", secret)
	}
	assert.NotContains(t, respBody, secrets.DBInternal, "HTTP response must never leak DB DSN or password")
	for _, internalLeak := range []string{"strconv.ParseInt", "struct {}", "invalid character", "redis client is nil", "clé 'userID' introuvable"} {
		assert.NotContains(t, respBody, internalLeak, "HTTP response must never leak internal detail %q", internalLeak)
	}
}

func parseLogLines(t *testing.T, logsRaw string) []map[string]any {
	t.Helper()
	trimmed := strings.TrimSpace(logsRaw)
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
		require.NoError(t, json.Unmarshal([]byte(line), &entry), "log line must be valid JSON: %s", line)
		entries = append(entries, entry)
	}
	return entries
}

func TestCommunityRecommendationHandlers_NominalRoutes_StructuredLoggingAndZeroSecretLeaks(t *testing.T) {
	t.Setenv("WIREGUARD_SUBNET", "10.8.0.0/24")

	srv := test.SetupTestRedis(t)
	seedCommunityRecoLoggingFixtures(t)
	logBuf := captureCommunityRecoLogger(t)
	secrets := defaultCommunityRecoTestSecrets()

	t.Run("POST /communities/recommendations emits info access log with trace_id and user_id", func(t *testing.T) {
		logBuf.Reset()
		r := buildCommunityRecoLoggingRouter(int64(2), true, "trace-comm-reco-list", secrets)

		w := performCommunityRecoRequest(r, "/communities/recommendations", "198.51.100.12:44321", []byte(`{"lang":"fr","limit":10,"offset":0}`), secrets)
		require.Equal(t, http.StatusOK, w.Code)
		assert.NotContains(t, w.Body.String(), "is_joined")

		var out community_recommendation_models.GetCommunityRecommendationsOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, "fr", out.Lang)
		assert.Equal(t, 1, out.Total)
		require.Len(t, out.Communities, 1)
		assert.Equal(t, int64(3101), out.Communities[0].ID)

		logs := logBuf.String()
		assertCommunityRecoNoSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseLogLines(t, logs)
		var sawAccess bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawAccess = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-comm-reco-list", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(2), entry[numan_log.LogKeyUserID])
				assert.Equal(t, "POST", entry[numan_log.LogKeyMethod])
				assert.Equal(t, "/communities/recommendations", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccess, "expected http_request_completed structured log")
	})

	t.Run("admin routes 200 emit audit info logs, Write-Behind events, and zero secret leaks", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			switch {
			case strings.Contains(query, "func_set_community_pin"):
				return test.NewMockRows(
					[]string{"status_code", "conv_lang", "old_pin_slot", "displaced_conv_id"},
					[][]driver.Value{{"OK", "fr", nil, int64(4102)}},
				), nil
			case strings.Contains(query, "func_unset_community_pin"):
				return test.NewMockRows(
					[]string{"status_code", "conv_lang", "old_pin_slot"},
					[][]driver.Value{{"OK", "fr", int64(1)}},
				), nil
			case strings.Contains(query, "func_set_community_partner"):
				return test.NewMockRows(
					[]string{"status_code", "conv_lang", "is_partner"},
					[][]driver.Value{{"OK", "fr", args[1].Value}},
				), nil
			default:
				return test.NewMockRows([]string{"id"}, nil), nil
			}
		}, nil)

		r := buildCommunityRecoLoggingRouter(int64(1), true, "trace-comm-reco-admin", secrets)

		// 1. POST /admin/communities/pin (with displacement + Write-Behind enqueue)
		logBuf.Reset()
		wPin := performCommunityRecoRequest(r, "/admin/communities/pin", "10.8.0.5:44321", []byte(`{"conversation_id":4101,"slot":1,"force_replace":true}`), secrets)
		require.Equal(t, http.StatusOK, wPin.Code)
		var pinOut community_recommendation_models.PinCommunityOutput
		require.NoError(t, json.Unmarshal(wPin.Body.Bytes(), &pinOut))
		assert.Equal(t, int64(4101), pinOut.ConversationID)
		assert.Equal(t, 1, pinOut.PinSlot)
		assert.Equal(t, int64(4102), pinOut.DisplacedConversationID)

		events := test.ReadWriteBehindEvents(t, srv)
		require.NotEmpty(t, events, "expected Mongo Write-Behind enqueue events on pin mutation")

		logsPin := logBuf.String()
		assertCommunityRecoNoSecretLeaks(t, logsPin, wPin.Body.String(), secrets)
		var sawPinAudit, sawPinHTTP bool
		for _, entry := range parseLogLines(t, logsPin) {
			if entry["message"] == "community_pinned_by_admin" {
				sawPinAudit = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-comm-reco-admin", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(1), entry["admin_id"])
				assert.Equal(t, float64(4101), entry[numan_log.LogKeyConversationID])
				assert.Equal(t, "fr", entry[numan_log.LogKeyLang])
				assert.Equal(t, float64(4102), entry["displaced_conversation_id"])
			}
			if entry["message"] == "http_request_completed" {
				sawPinHTTP = true
				assert.Equal(t, "/admin/communities/pin", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawPinAudit, "expected community_pinned_by_admin audit log")
		assert.True(t, sawPinHTTP, "expected http_request_completed log for pin")

		// 2. POST /admin/communities/unpin
		logBuf.Reset()
		wUnpin := performCommunityRecoRequest(r, "/admin/communities/unpin", "10.8.0.5:44321", []byte(`{"conversation_id":4101}`), secrets)
		require.Equal(t, http.StatusOK, wUnpin.Code)
		logsUnpin := logBuf.String()
		assertCommunityRecoNoSecretLeaks(t, logsUnpin, wUnpin.Body.String(), secrets)
		var sawUnpinAudit bool
		for _, entry := range parseLogLines(t, logsUnpin) {
			if entry["message"] == "community_unpinned_by_admin" {
				sawUnpinAudit = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-comm-reco-admin", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(1), entry["admin_id"])
				assert.Equal(t, float64(4101), entry[numan_log.LogKeyConversationID])
				assert.Equal(t, true, entry["unpinned"])
			}
		}
		assert.True(t, sawUnpinAudit, "expected community_unpinned_by_admin audit log")

		// 3. POST /admin/communities/partner
		logBuf.Reset()
		wPartner := performCommunityRecoRequest(r, "/admin/communities/partner", "10.8.0.5:44321", []byte(`{"conversation_id":4101,"is_partner":true}`), secrets)
		require.Equal(t, http.StatusOK, wPartner.Code)
		logsPartner := logBuf.String()
		assertCommunityRecoNoSecretLeaks(t, logsPartner, wPartner.Body.String(), secrets)
		var sawPartnerAudit bool
		for _, entry := range parseLogLines(t, logsPartner) {
			if entry["message"] == "community_partner_status_updated" {
				sawPartnerAudit = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-comm-reco-admin", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(1), entry["admin_id"])
				assert.Equal(t, float64(4101), entry[numan_log.LogKeyConversationID])
				assert.Equal(t, true, entry["is_partner"])
			}
		}
		assert.True(t, sawPartnerAudit, "expected community_partner_status_updated audit log")
	})
}

func TestCommunityRecommendationHandlers_ErrorPaths_StructuredLoggingAndZeroSecretLeaks(t *testing.T) {
	t.Setenv("WIREGUARD_SUBNET", "10.8.0.0/24")

	_ = test.SetupTestRedis(t)
	seedCommunityRecoLoggingFixtures(t)
	logBuf := captureCommunityRecoLogger(t)
	secrets := defaultCommunityRecoTestSecrets()

	adminRoutes := []struct {
		path string
		body []byte
	}{
		{path: "/admin/communities/pin", body: []byte(`{"conversation_id":4101,"slot":1}`)},
		{path: "/admin/communities/unpin", body: []byte(`{"conversation_id":4101}`)},
		{path: "/admin/communities/partner", body: []byte(`{"conversation_id":4101,"is_partner":true}`)},
	}

	t.Run("AdminGuard WireGuard stealth 404 and non-admin 403 emit structured logs without secret leaks", func(t *testing.T) {
		adminRouter := buildCommunityRecoLoggingRouter(int64(1), true, "trace-comm-reco-wg404", secrets)
		nonAdminRouter := buildCommunityRecoLoggingRouter(int64(2), true, "trace-comm-reco-403", secrets)

		for _, rt := range adminRoutes {
			// Non-WireGuard IP -> 404 stealth
			logBuf.Reset()
			w404 := performCommunityRecoRequest(adminRouter, rt.path, "203.0.113.55:44321", rt.body, secrets)
			require.Equal(t, http.StatusNotFound, w404.Code)
			var resp404 numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w404.Body.Bytes(), &resp404))
			assert.Equal(t, numan_error.CodeNotFound, resp404.Code)
			assert.Equal(t, "trace-comm-reco-wg404", resp404.TraceID)
			assertCommunityRecoNoSecretLeaks(t, logBuf.String(), w404.Body.String(), secrets)

			// WireGuard IP + non-admin -> 403 warn log
			logBuf.Reset()
			w403 := performCommunityRecoRequest(nonAdminRouter, rt.path, "10.8.0.5:44321", rt.body, secrets)
			require.Equal(t, http.StatusForbidden, w403.Code)
			var resp403 numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w403.Body.Bytes(), &resp403))
			assert.Equal(t, numan_error.CodeForbidden, resp403.Code)
			assert.Equal(t, "trace-comm-reco-403", resp403.TraceID)

			logs403 := logBuf.String()
			assertCommunityRecoNoSecretLeaks(t, logs403, w403.Body.String(), secrets)
			var sawSecWarn bool
			for _, entry := range parseLogLines(t, logs403) {
				if entry["message"] == "http_security_error_response" {
					sawSecWarn = true
					assert.Equal(t, "warn", entry["level"])
					assert.Equal(t, "trace-comm-reco-403", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(2), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeForbidden, entry[numan_log.LogKeyErrorCode])
				}
			}
			assert.True(t, sawSecWarn, "expected http_security_error_response warn log on %s", rt.path)
		}
	})

	t.Run("401 unauthenticated and <=0 userID emit warn log without secret leaks", func(t *testing.T) {
		allRoutes := append([]struct {
			path string
			body []byte
		}{
			{path: "/communities/recommendations", body: []byte(`{}`)},
		}, adminRoutes...)

		for _, tc := range []struct {
			name      string
			userIDVal any
			hasUser   bool
			wantCode  string
		}{
			{name: "missing_user", userIDVal: nil, hasUser: false, wantCode: numan_error.CodeUserIsNotIdentified},
			{name: "zero_user", userIDVal: int64(0), hasUser: true, wantCode: numan_error.CodeUserIsNotIdentified},
			{name: "corrupt_user", userIDVal: struct{}{}, hasUser: true, wantCode: numan_error.CodeUnauthorized},
		} {
			for _, rt := range allRoutes {
				logBuf.Reset()
				// Bypass AdminGuard by hitting handler routes directly without AdminGuard for /admin auth check,
				// or check on secured + handler-level unauth router.
				r := gin.New()
				r.Use(middleware.AccessLogMiddleware())
				r.Use(func(c *gin.Context) {
					c.Set(numan_log.LogKeyTraceID, "trace-comm-reco-401")
					c.Request = c.Request.WithContext(numan_log.WithTraceID(c.Request.Context(), "trace-comm-reco-401"))
					if tc.hasUser {
						c.Set("userID", tc.userIDVal)
					}
					c.Next()
				})
				r.POST("/communities/recommendations", community_recommendation_handlers.GetCommunityRecommendationsHandler)
				r.POST("/admin/communities/pin", community_recommendation_handlers.PinCommunityHandler)
				r.POST("/admin/communities/unpin", community_recommendation_handlers.UnpinCommunityHandler)
				r.POST("/admin/communities/partner", community_recommendation_handlers.SetPartnerHandler)

				w := performCommunityRecoRequest(r, rt.path, "10.8.0.5:44321", rt.body, secrets)
				require.Equal(t, http.StatusUnauthorized, w.Code, "case=%s path=%s", tc.name, rt.path)
				var resp numan_error.PublicErrorResponse
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
				assert.Equal(t, tc.wantCode, resp.Code)
				assert.Equal(t, "trace-comm-reco-401", resp.TraceID)

				logs := logBuf.String()
				assertCommunityRecoNoSecretLeaks(t, logs, w.Body.String(), secrets)
				assert.Contains(t, logs, `"level":"warn"`)
				assert.Contains(t, logs, `"trace_id":"trace-comm-reco-401"`)
				assert.Contains(t, logs, `"message":"http_security_error_response"`)
			}
		}
	})

	t.Run("400 validation and 404/409 business errors emit structured logs without leaks", func(t *testing.T) {
		r := buildCommunityRecoLoggingRouter(int64(1), true, "trace-comm-reco-client", secrets)

		validationCases := []struct {
			path string
			body []byte
		}{
			{path: "/communities/recommendations", body: []byte(`{"limit":51}`)},
			{path: "/communities/recommendations", body: []byte(`{"offset":501}`)},
			{path: "/communities/recommendations", body: []byte(`{"lang":"fr-FR"}`)},
			{path: "/admin/communities/pin", body: []byte(`{"conversation_id":4101,"slot":101}`)},
			{path: "/admin/communities/pin", body: []byte(`{"conversation_id":-1,"slot":1}`)},
			{path: "/admin/communities/unpin", body: []byte(`{"conversation_id":-1}`)},
			{path: "/admin/communities/partner", body: []byte(`{"conversation_id":-1,"is_partner":true}`)},
		}
		for _, tc := range validationCases {
			logBuf.Reset()
			w := performCommunityRecoRequest(r, tc.path, "10.8.0.5:44321", tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "path=%s body=%s", tc.path, string(tc.body))
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-comm-reco-client", resp.TraceID)
			assertCommunityRecoNoSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
			assert.Contains(t, logBuf.String(), `"message":"http_client_error_response"`)
		}

		// Business 404 & 409 from PostgreSQL L3 function status codes
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			switch {
			case strings.Contains(query, "func_set_community_pin"):
				return test.NewMockRows(
					[]string{"status_code", "conv_lang", "old_pin_slot", "displaced_conv_id"},
					[][]driver.Value{{"CONFLICT", "fr", nil, int64(4102)}},
				), nil
			case strings.Contains(query, "func_unset_community_pin"):
				return test.NewMockRows(
					[]string{"status_code", "conv_lang", "old_pin_slot"},
					[][]driver.Value{{"NOT_FOUND", "", nil}},
				), nil
			case strings.Contains(query, "func_set_community_partner"):
				return test.NewMockRows(
					[]string{"status_code", "conv_lang", "is_partner"},
					[][]driver.Value{{"NOT_ACTIVE_PUBLIC_COMMUNITY", "", false}},
				), nil
			default:
				return test.NewMockRows([]string{"id"}, nil), nil
			}
		}, nil)

		logBuf.Reset()
		wConflict := performCommunityRecoRequest(r, "/admin/communities/pin", "10.8.0.5:44321", []byte(`{"conversation_id":4101,"slot":1}`), secrets)
		require.Equal(t, http.StatusConflict, wConflict.Code)
		assertCommunityRecoNoSecretLeaks(t, logBuf.String(), wConflict.Body.String(), secrets)

		logBuf.Reset()
		wNotFound := performCommunityRecoRequest(r, "/admin/communities/unpin", "10.8.0.5:44321", []byte(`{"conversation_id":999999}`), secrets)
		require.Equal(t, http.StatusNotFound, wNotFound.Code)
		assertCommunityRecoNoSecretLeaks(t, logBuf.String(), wNotFound.Body.String(), secrets)

		logBuf.Reset()
		wBadTarget := performCommunityRecoRequest(r, "/admin/communities/partner", "10.8.0.5:44321", []byte(`{"conversation_id":4101,"is_partner":true}`), secrets)
		require.Equal(t, http.StatusBadRequest, wBadTarget.Code)
		assertCommunityRecoNoSecretLeaks(t, logBuf.String(), wBadTarget.Body.String(), secrets)
	})

	t.Run("500 DB and Redis errors emit error logs with trace_id and user_id without leaking secrets or DSN", func(t *testing.T) {
		// 1. PostgreSQL failure on all 3 admin routes -> 500 CodeDatabaseError
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New(secrets.DBInternal)
		}, nil)
		r := buildCommunityRecoLoggingRouter(int64(1), true, "trace-comm-reco-500-db", secrets)

		for _, rt := range adminRoutes {
			logBuf.Reset()
			w := performCommunityRecoRequest(r, rt.path, "10.8.0.5:44321", rt.body, secrets)
			require.Equal(t, http.StatusInternalServerError, w.Code, "path=%s", rt.path)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeDatabaseError, resp.Code)
			assert.Equal(t, "trace-comm-reco-500-db", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertCommunityRecoNoSecretLeaks(t, logs, w.Body.String(), secrets)

			var sawErrLog bool
			for _, entry := range parseLogLines(t, logs) {
				if entry["message"] == "http_error_response" {
					sawErrLog = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, "trace-comm-reco-500-db", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(1), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeDatabaseError, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawErrLog, "expected http_error_response error log on %s", rt.path)
		}

		// 2. Redis failure on GET/POST /communities/recommendations -> 500 CodeCacheError
		restoreRedis := test.DisableTestRedis(t)
		defer restoreRedis()

		logBuf.Reset()
		rSec := buildCommunityRecoLoggingRouter(int64(2), true, "trace-comm-reco-500-redis", secrets)
		wRedis := performCommunityRecoRequest(rSec, "/communities/recommendations", "198.51.100.12:44321", []byte(`{"lang":"fr"}`), secrets)
		require.Equal(t, http.StatusInternalServerError, wRedis.Code)

		var respRedis numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wRedis.Body.Bytes(), &respRedis))
		assert.Equal(t, numan_error.CodeCacheError, respRedis.Code)
		assert.Equal(t, "trace-comm-reco-500-redis", respRedis.TraceID)

		logsRedis := logBuf.String()
		assertCommunityRecoNoSecretLeaks(t, logsRedis, wRedis.Body.String(), secrets)

		var sawRedisErrLog bool
		for _, entry := range parseLogLines(t, logsRedis) {
			if entry["message"] == "http_error_response" {
				sawRedisErrLog = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-comm-reco-500-redis", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(2), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeCacheError, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawRedisErrLog, "expected http_error_response error log on Redis failure")
	})
}
