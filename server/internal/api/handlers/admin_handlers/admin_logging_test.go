package admin_handlers_test

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/admin_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/scheduler_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/vision_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cluster_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/scheduler_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAdminHandlers_StructuredLoggingAndZeroSecretLeaks(t *testing.T) {
	gin.SetMode(gin.TestMode)
	require.NoError(t, pkg.InitSnowflake(1))
	t.Setenv("WIREGUARD_SUBNET", "10.8.0.0/24")
	t.Setenv("DATACENTER_ID", "fr-par")

	origDelegation := variables.ModerationAdminDelegationEnabled
	origLog := logger.Log
	origLevel := zerolog.GlobalLevel()
	var logBuf bytes.Buffer
	zerolog.SetGlobalLevel(zerolog.DebugLevel)
	logger.Log = zerolog.New(&logBuf)
	t.Cleanup(func() {
		logger.Log = origLog
		zerolog.SetGlobalLevel(origLevel)
		variables.ModerationAdminDelegationEnabled = origDelegation
		scheduler_service.SetDefault(nil)
	})

	redisSrv := test.SetupTestRedis(t)
	pools := test.SetupTestMinioPools(t)

	const (
		adminUserID        = int64(4001)
		nonAdminUserID     = int64(4002)
		sentinelJWT        = "eyJhbGciOiJIUzI1NiJ9.SENTINEL_ADMIN_JWT_SECRET.sig"
		sentinelHMAC       = "SENTINEL_ADMIN_HMAC_SIG_998877"
		sentinelXSecret    = "SENTINEL_ADMIN_RATCHET_SECRET"
		sentinelPassword   = "SENTINEL_ADMIN_PASSWORD_HASH"
		sentinelTOTP       = "SENTINEL_ADMIN_TOTP_BASE32"
		sentinelDeviceID   = "SENTINEL_ADMIN_DEVICE_ID_001"
		sentinelDBInternal = "pq: password=SENTINEL_DB_PASS host=10.0.0.99"
	)

	// Seed Admin & Non-Admin in L1 UsersLite for AdminGuard
	require.NoError(t, repoRedis.UsersLite.SetObject(context.Background(), adminUserID, lite_models.UserLiteRequest{
		ID:       adminUserID,
		Username: "admin_sec",
		Grade:    variables.UserGradeAdmin,
	}))
	require.NoError(t, repoRedis.UsersLite.SetObject(context.Background(), nonAdminUserID, lite_models.UserLiteRequest{
		ID:       nonAdminUserID,
		Username: "standard_user",
		Grade:    variables.UserGradeUser,
	}))

	// Seed Cluster node heartbeat
	stopHB := cluster_service.StartNodeHeartbeat(context.Background(), cluster_service.NodeHeartbeatConfig{
		Datacenter:        "fr-par",
		Role:              "api_node",
		NodeID:            1,
		Hostname:          "api-1",
		HeartbeatInterval: time.Second,
		NodeTTL:           10 * time.Second,
	}, nil)
	t.Cleanup(stopHB)

	// Seed Scheduler engine
	eng := scheduler_service.NewEngine("fr-par", scheduler_service.DefaultRegimeConfig(), nil)
	eng.Register(scheduler_service.JobDefinition{
		Name:      "test_admin_log_job",
		Category:  "hygiene",
		MinRegime: scheduler_models.RegimeDeepIdle,
		LockScope: scheduler_models.LockScopeLocalDC,
		Fn: func(_ context.Context, cp scheduler_models.JobCheckpoint, _ bool) (scheduler_models.JobCheckpoint, bool, error) {
			return cp, true, nil
		},
	})
	scheduler_service.SetDefault(eng)

	// Seed Visual Search sessions + hot object
	srcSHA := strings.Repeat("11", 32)
	candSHA := strings.Repeat("22", 32)
	srcPDQ := bytes.Repeat([]byte{0xAA}, 32)
	closePDQ := bytes.Repeat([]byte{0xAA}, 32)
	closePDQ[0] = 0xAB
	hotPath := "blobs/v1/11/11/" + srcSHA + ".avif"
	pools.Hot.SeedObject(variables.DefaultPrivateBucketName, hotPath, []byte("avif-binary-evidence"))

	require.NoError(t, repoRedis.SaveVisualSearchSession(context.Background(), vision_models.VisualSearchSession{
		SearchID:             88801,
		AdminUserID:          adminUserID,
		SourceMediaID:        1001,
		SourceBlobID:         500,
		SourceStoragePath:    hotPath,
		SourceSHA256:         srcSHA,
		SourcePDQHash:        srcPDQ,
		SourceORBFeaturePath: "orb/v1/11/11/" + srcSHA + ".orb",
		CurrentLimit:         100,
		Status:               1,
		CreatedAt:            domain.NowMillis(),
		UpdatedAt:            domain.NowMillis(),
		ExpiresAt:            domain.NowMillis() + 3600_000,
	}, time.Hour))

	// Seed Admin Audit ticket
	superReportID := int64(9909)
	require.NoError(t, cache_service.SaveModerationTicket(context.Background(), &moderation_models.ModerationTicketRecord{
		ReportID:       superReportID,
		TargetType:     variables.ReportTargetUser,
		TargetID:       7009,
		TargetOwnerID:  7009,
		ReportOrigin:   variables.ReportOriginSystem,
		State:          variables.ReportStateEscalated,
		EscalationType: "blame_quota_audit",
		AuditBlameRecords: []moderation_models.BlameRecord{
			{ReportID: 101, ProposerModID: 3001, ValidatorModID: 3002},
			{ReportID: 102, ProposerModID: 3001, ValidatorModID: 3002},
			{ReportID: 103, ProposerModID: 3001, ValidatorModID: 3002},
		},
	}))
	require.NoError(t, cache_service.IndexTicketInModerationQueue(context.Background(), variables.ModerationQueueAdmin, superReportID, 100.0))

	var injectDBFailure atomic.Bool
	var releaseNotFound atomic.Bool

	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if injectDBFailure.Load() {
			return nil, numan_error.New(sentinelDBInternal)
		}
		switch {
		case strings.Contains(query, "UPDATE moderation.legal_holds"):
			if releaseNotFound.Load() {
				return test.NewMockRows([]string{"vault_media_paths"}, nil), nil
			}
			return test.NewMockRows([]string{"vault_media_paths"}, [][]driver.Value{{`{}`}}), nil
		case strings.Contains(query, "content.func_get_media_blob_by_id"):
			return test.NewMockRows([]string{
				"id", "sha256", "storage_path", "size_bytes", "format", "width", "height",
				"storage_status", "ref_count", "grace_until", "purge_claimed_at", "created_at", "updated_at",
			}, [][]driver.Value{
				{int64(500), srcSHA, hotPath, int64(20), "avif", int64(800), int64(600), int64(1), int64(2), int64(0), int64(0), int64(1700000000000), int64(1700000000000)},
			}), nil
		case strings.Contains(query, "content.func_get_media_visual_index_by_blob"):
			return test.NewMockRows([]string{
				"blob_id", "sha256", "pdq_hash", "pdq_quality", "algo_version",
				"index_status", "orb_keypoints_count", "orb_feature_path",
				"retry_count", "last_error", "indexed_at", "updated_at",
			}, [][]driver.Value{
				{int64(500), srcSHA, srcPDQ, int64(95), "pdq-orb-v1", int64(1), int64(800), "orb/v1/11/11/" + srcSHA + ".orb", int64(0), "", int64(1700000000000), int64(1700000000000)},
			}), nil
		case strings.Contains(query, "content.func_list_visual_index_pdq_candidates"):
			return test.NewMockRows([]string{
				"blob_id", "sha256", "pdq_hash", "pdq_quality", "orb_feature_path", "orb_keypoints_count",
			}, [][]driver.Value{
				{int64(500), srcSHA, srcPDQ, int64(95), "orb/v1/11/11/" + srcSHA + ".orb", int64(800)},
				{int64(501), candSHA, closePDQ, int64(90), "orb/v1/22/22/" + candSHA + ".orb", int64(700)},
			}), nil
		case strings.Contains(query, "content.func_find_media_occurrences_by_blob_ids"):
			return test.NewMockRows([]string{
				"media_id", "blob_id", "owner_id", "storage_path", "visibility", "created_at", "post_ids", "conversation_ids",
			}, [][]driver.Value{
				{int64(1001), int64(500), int64(10), hotPath, int64(variables.MediaVisibilityPublic), int64(1700000001000), "{9001}", "{}"},
			}), nil
		case strings.Contains(query, "content.get_media"):
			return test.NewMockRows([]string{
				"id", "owner_id", "blob_id", "storage_path", "visibility", "created_at", "updated_at",
			}, [][]driver.Value{
				{int64(1001), int64(77), int64(500), hotPath, int64(2), int64(1700000000000), int64(1700000000000)},
			}), nil
		case strings.Contains(query, "moderation.func_bulk_update_media_visibility"):
			return test.NewMockRows([]string{"media_id", "old_visibility", "new_visibility"}, [][]driver.Value{
				{int64(1001), int64(1), int64(variables.MediaVisibilityQuarantine)},
			}), nil
		case strings.Contains(query, "compliance.lcen_activity_logs"):
			return test.NewMockRows([]string{
				"id", "user_id", "session_id", "ip_addr", "source_port", "action_type", "entity_type", "entity_id", "user_agent_hash", "occurred_at",
			}, [][]driver.Value{
				{int64(1), int64(77), int64(999), "203.0.113.10", int64(443), int64(1), int64(1), int64(1001), "ua-hash", int64(1700000000000)},
			}), nil
		case strings.Contains(query, "func_archive_closed_report"):
			return test.NewMockRows([]string{"archived"}, [][]driver.Value{{true}}), nil
		default:
			return test.NewMockRows([]string{"id"}, nil), nil
		}
	}, func(query string, args []driver.NamedValue) (driver.Result, error) {
		if injectDBFailure.Load() {
			return nil, numan_error.New(sentinelDBInternal)
		}
		return driver.RowsAffected(1), nil
	})

	mountAdminRoutes := func(g *gin.RouterGroup) {
		g.POST("/moderation/audit/resolve", admin_handlers.ResolveAdminAuditHandler)
		g.POST("/moderation/hard-ban", admin_handlers.AdminHardBanHandler)
		g.POST("/moderation/pharos-package", admin_handlers.GeneratePHAROSPackageHandler)
		g.GET("/moderation/delegation-switch", admin_handlers.GetDelegationSwitchHandler)
		g.POST("/moderation/delegation-switch", admin_handlers.SetDelegationSwitchHandler)
		g.POST("/media/visual-search", admin_handlers.StartVisualSearchHandler)
		g.POST("/media/visual-search/:search_id/expand", admin_handlers.ExpandVisualSearchHandler)
		g.POST("/media/visual-search/:search_id/moderate", admin_handlers.BulkModerateVisualMatchesHandler)
		g.POST("/media/visual-search/:search_id/preserve", admin_handlers.PreserveVisualMatchesHandler)
		g.POST("/gdpr/legal-hold", admin_handlers.CreateLegalHoldHandler)
		g.POST("/gdpr/legal-hold/release", admin_handlers.ReleaseLegalHoldHandler)
		g.GET("/cluster/topology", admin_handlers.GetClusterTopologyHandler)
		g.POST("/telemetry/overview", admin_handlers.GetTelemetryOverviewHandler)
		g.POST("/scheduler/jobs", admin_handlers.GetSchedulerJobsHandler)
		g.POST("/scheduler/jobs/trigger", admin_handlers.TriggerSchedulerJobHandler)
		g.POST("/scheduler/pause", admin_handlers.PauseSchedulerHandler)
		g.POST("/scheduler/resume", admin_handlers.ResumeSchedulerHandler)
	}

	// Router A: Full AdminGuard + TraceID + AccessLog + ClientMeta (tests 404 WireGuard stealth & 403 non-admin)
	guardedRouter := gin.New()
	guardedRouter.Use(middleware.TraceIDMiddleware())
	guardedRouter.Use(middleware.AccessLogMiddleware())
	guardedRouter.Use(middleware.ClientMetaMiddleware())
	guardedGroup := guardedRouter.Group("/admin")
	guardedGroup.Use(func(c *gin.Context) {
		switch c.GetHeader("X-Test-Actor") {
		case "admin":
			c.Set("userID", adminUserID)
			c.Request = c.Request.WithContext(numan_log.WithUserID(c.Request.Context(), adminUserID))
		case "user":
			c.Set("userID", nonAdminUserID)
			c.Request = c.Request.WithContext(numan_log.WithUserID(c.Request.Context(), nonAdminUserID))
		}
		c.Next()
	})
	guardedGroup.Use(middleware.AdminGuard())
	mountAdminRoutes(guardedGroup)

	// Router B: Direct handler router (tests 401/403/400/404/409/500 & all 17 nominal 200/202 routes)
	directRouter := gin.New()
	directRouter.Use(middleware.TraceIDMiddleware())
	directRouter.Use(middleware.AccessLogMiddleware())
	directRouter.Use(middleware.ClientMetaMiddleware())
	directGroup := directRouter.Group("/admin")
	directGroup.Use(func(c *gin.Context) {
		switch c.GetHeader("X-Test-Actor") {
		case "admin":
			c.Set("userID", adminUserID)
			c.Set("user_grade", variables.UserGradeAdmin)
			c.Request = c.Request.WithContext(numan_log.WithUserID(c.Request.Context(), adminUserID))
		case "user":
			c.Set("userID", nonAdminUserID)
			c.Set("user_grade", variables.UserGradeUser)
			c.Request = c.Request.WithContext(numan_log.WithUserID(c.Request.Context(), nonAdminUserID))
		}
		c.Next()
	})
	mountAdminRoutes(directGroup)

	var allResponseBodies strings.Builder
	doReq := func(router *gin.Engine, method, path, body, actor, remoteAddr string) *httptest.ResponseRecorder {
		var req *http.Request
		if body != "" {
			req = httptest.NewRequest(method, path, bytes.NewBufferString(body))
			req.Header.Set("Content-Type", "application/json")
		} else {
			req = httptest.NewRequest(method, path, nil)
		}
		if actor != "" {
			req.Header.Set("X-Test-Actor", actor)
		}
		if remoteAddr != "" {
			req.RemoteAddr = remoteAddr
		} else {
			req.RemoteAddr = "10.8.0.10:4444"
		}
		req.Header.Set("Authorization", "Bearer "+sentinelJWT)
		req.Header.Set("X-Signature", sentinelHMAC)
		req.Header.Set("X-Secret", sentinelXSecret)
		req.Header.Set("X-Device-ID", sentinelDeviceID)
		req.Header.Set("X-Password-Hash", sentinelPassword)
		req.Header.Set("X-TOTP-Secret", sentinelTOTP)

		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		allResponseBodies.Write(w.Body.Bytes())
		allResponseBodies.WriteByte('\n')
		return w
	}

	// 1. WireGuard Stealth 404 via AdminGuard (non-WireGuard IP must receive 404)
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/admin/cluster/topology", ""},
		{http.MethodGet, "/admin/moderation/delegation-switch", ""},
		{http.MethodPost, "/admin/moderation/hard-ban", `{"target_user_id":7010,"reason":"test"}`},
		{http.MethodPost, "/admin/moderation/pharos-package", `{}`},
		{http.MethodPost, "/admin/telemetry/overview", `{}`},
		{http.MethodPost, "/admin/scheduler/jobs", `{}`},
	} {
		w := doReq(guardedRouter, tc.method, tc.path, tc.body, "admin", "203.0.113.55:9000")
		require.Equal(t, http.StatusNotFound, w.Code, "expected 404 WireGuard stealth for %s %s", tc.method, tc.path)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeNotFound, resp.Code)
		assert.NotEmpty(t, resp.TraceID)
	}

	// 2. Non-Admin 403 via AdminGuard (inside WireGuard subnet)
	wGuard403 := doReq(guardedRouter, http.MethodGet, "/admin/cluster/topology", "", "user", "10.8.0.12:4444")
	require.Equal(t, http.StatusForbidden, wGuard403.Code)

	// 3. Handler-level 401 (missing userID) & 403 (non-admin grade)
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/admin/moderation/audit/resolve", `{"report_id":1,"decision":"validate","rationale":"ok"}`},
		{http.MethodPost, "/admin/moderation/hard-ban", `{"target_user_id":7010,"reason":"test"}`},
		{http.MethodPost, "/admin/moderation/pharos-package", `{}`},
		{http.MethodPost, "/admin/moderation/delegation-switch", `{"enabled":true}`},
		{http.MethodPost, "/admin/media/visual-search", `{"blob_id":500}`},
		{http.MethodPost, "/admin/media/visual-search/88801/expand", `{"limit":500}`},
		{http.MethodPost, "/admin/media/visual-search/88801/moderate", `{"media_ids":[1001],"action":"quarantine","reason":"ok"}`},
		{http.MethodPost, "/admin/media/visual-search/88801/preserve", `{"media_ids":[1001],"reason":"ok","case_ref":"REQ-1"}`},
		{http.MethodPost, "/admin/gdpr/legal-hold", `{}`},
		{http.MethodPost, "/admin/gdpr/legal-hold/release", `{}`},
		{http.MethodPost, "/admin/telemetry/overview", `{}`},
		{http.MethodPost, "/admin/scheduler/jobs", `{}`},
		{http.MethodPost, "/admin/scheduler/jobs/trigger", `{"job_name":"test_admin_log_job"}`},
		{http.MethodPost, "/admin/scheduler/pause", `{}`},
		{http.MethodPost, "/admin/scheduler/resume", `{}`},
	} {
		w401 := doReq(directRouter, tc.method, tc.path, tc.body, "none", "")
		require.Equal(t, http.StatusUnauthorized, w401.Code, "expected 401 for %s %s", tc.method, tc.path)
	}

	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/admin/moderation/hard-ban", `{"target_user_id":7010,"reason":"test"}`},
		{http.MethodPost, "/admin/moderation/delegation-switch", `{"enabled":true}`},
		{http.MethodPost, "/admin/moderation/audit/resolve", `{"report_id":9909,"decision":"validate","rationale":"valid rationale"}`},
		{http.MethodPost, "/admin/telemetry/overview", `{}`},
		{http.MethodPost, "/admin/scheduler/jobs", `{}`},
		{http.MethodPost, "/admin/scheduler/jobs/trigger", `{"job_name":"test_admin_log_job"}`},
		{http.MethodPost, "/admin/scheduler/pause", `{}`},
		{http.MethodPost, "/admin/scheduler/resume", `{}`},
	} {
		w403 := doReq(directRouter, tc.method, tc.path, tc.body, "user", "")
		require.Equal(t, http.StatusForbidden, w403.Code, "expected 403 for %s %s", tc.method, tc.path)
	}

	// 4. 400 Bad Request across payload-accepting / query-forbidding routes
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/admin/moderation/audit/resolve", `{bad-json`},
		{http.MethodPost, "/admin/moderation/hard-ban", `{bad-json`},
		{http.MethodPost, "/admin/moderation/pharos-package", `{bad-json`},
		{http.MethodPost, "/admin/moderation/delegation-switch", `{bad-json`},
		{http.MethodPost, "/admin/media/visual-search", `{bad-json`},
		{http.MethodPost, "/admin/media/visual-search/0/expand", `{"limit":500}`},
		{http.MethodPost, "/admin/media/visual-search/88801/expand", `{bad-json`},
		{http.MethodPost, "/admin/media/visual-search/bad/moderate", `{"media_ids":[1],"action":"quarantine","reason":"ok"}`},
		{http.MethodPost, "/admin/media/visual-search/88801/moderate", `{"media_ids":[1],"action":"hard_delete","reason":"nope"}`},
		{http.MethodPost, "/admin/media/visual-search/bad/preserve", `{"media_ids":[1],"reason":"ok","case_ref":"REQ-1"}`},
		{http.MethodPost, "/admin/media/visual-search/88801/preserve", `{bad-json`},
		{http.MethodPost, "/admin/gdpr/legal-hold", `{bad-json`},
		{http.MethodPost, "/admin/gdpr/legal-hold/release", `{"hold_id":999}`},
		{http.MethodPost, "/admin/telemetry/overview?dc=fr", `{}`},
		{http.MethodPost, "/admin/scheduler/jobs?dc=fr", `{}`},
		{http.MethodPost, "/admin/scheduler/jobs", `{bad-json`},
		{http.MethodPost, "/admin/scheduler/jobs/trigger?force=true", `{"job_name":"test_admin_log_job"}`},
		{http.MethodPost, "/admin/scheduler/jobs/trigger", `{"job_name":"INVALID!"}`},
		{http.MethodPost, "/admin/scheduler/pause?ttl_minutes=5", `{}`},
		{http.MethodPost, "/admin/scheduler/pause", `{"ttl_minutes":9999}`},
		{http.MethodPost, "/admin/scheduler/resume?force=true", ""},
	} {
		w400 := doReq(directRouter, tc.method, tc.path, tc.body, "admin", "")
		require.Equal(t, http.StatusBadRequest, w400.Code, "expected 400 for %s %s", tc.method, tc.path)
	}

	// 5. All 17 Nominal 200 (and 202) routes
	require.Equal(t, http.StatusOK, doReq(guardedRouter, http.MethodGet, "/admin/cluster/topology", "", "admin", "").Code)
	require.Equal(t, http.StatusOK, doReq(guardedRouter, http.MethodGet, "/admin/moderation/delegation-switch", "", "admin", "").Code)
	require.Equal(t, http.StatusOK, doReq(guardedRouter, http.MethodPost, "/admin/moderation/delegation-switch", `{"enabled":true}`, "admin", "").Code)
	require.Equal(t, http.StatusOK, doReq(guardedRouter, http.MethodPost, "/admin/moderation/hard-ban", `{"target_user_id":7010,"reason":"Severe abuse"}`, "admin", "").Code)
	require.Equal(t, http.StatusOK, doReq(guardedRouter, http.MethodPost, "/admin/moderation/audit/resolve", `{"report_id":9909,"decision":"validate","rationale":"Confirmed"}`, "admin", "").Code)

	pharosBody, err := json.Marshal(moderation_models.PHAROSPackageInput{
		TargetType:    compliance_models.LegalHoldTargetPost,
		TargetID:      5001,
		LegalBasisRef: "PHAROS-2026-LOG",
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, doReq(guardedRouter, http.MethodPost, "/admin/moderation/pharos-package", string(pharosBody), "admin", "").Code)

	holdBody, err := json.Marshal(moderation_models.CreateLegalHoldInput{
		TargetType: compliance_models.LegalHoldTargetPost,
		TargetID:   5001,
		Reason:     "Requisition Parquet",
		CaseRef:    "REQ-2026-LOG",
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, doReq(guardedRouter, http.MethodPost, "/admin/gdpr/legal-hold", string(holdBody), "admin", "").Code)

	releaseBody, err := json.Marshal(moderation_models.ReleaseLegalHoldInput{
		HoldID:        999,
		LegalBasisRef: "MAINLEVEE-2026-LOG",
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, doReq(guardedRouter, http.MethodPost, "/admin/gdpr/legal-hold/release", string(releaseBody), "admin", "").Code)

	require.Equal(t, http.StatusOK, doReq(guardedRouter, http.MethodPost, "/admin/telemetry/overview", `{"datacenter":"fr-par"}`, "admin", "").Code)
	require.Equal(t, http.StatusOK, doReq(guardedRouter, http.MethodPost, "/admin/scheduler/jobs", `{"datacenter":"fr-par"}`, "admin", "").Code)
	require.Equal(t, http.StatusOK, doReq(guardedRouter, http.MethodPost, "/admin/scheduler/pause", `{"ttl_minutes":10,"reason":"maintenance"}`, "admin", "").Code)
	// 409 Conflict when paused without force
	require.Equal(t, http.StatusConflict, doReq(guardedRouter, http.MethodPost, "/admin/scheduler/jobs/trigger", `{"job_name":"test_admin_log_job"}`, "admin", "").Code)
	// 200 OK when forced
	require.Equal(t, http.StatusOK, doReq(guardedRouter, http.MethodPost, "/admin/scheduler/jobs/trigger", `{"job_name":"test_admin_log_job","force":true}`, "admin", "").Code)
	require.Equal(t, http.StatusOK, doReq(guardedRouter, http.MethodPost, "/admin/scheduler/resume", "", "admin", "").Code)

	// 202 Accepted when scheduler engine is nil (remote trigger queued)
	scheduler_service.SetDefault(nil)
	require.Equal(t, http.StatusAccepted, doReq(guardedRouter, http.MethodPost, "/admin/scheduler/jobs/trigger", `{"job_name":"test_admin_log_job","force":true}`, "admin", "").Code)

	require.Equal(t, http.StatusOK, doReq(guardedRouter, http.MethodPost, "/admin/media/visual-search", `{"blob_id":500,"limit":100}`, "admin", "").Code)
	require.Equal(t, http.StatusOK, doReq(guardedRouter, http.MethodPost, "/admin/media/visual-search/88801/expand", `{"limit":500}`, "admin", "").Code)
	require.Equal(t, http.StatusOK, doReq(guardedRouter, http.MethodPost, "/admin/media/visual-search/88801/moderate", `{"media_ids":[1001],"action":"quarantine","reason":"policy check"}`, "admin", "").Code)
	require.Equal(t, http.StatusOK, doReq(guardedRouter, http.MethodPost, "/admin/media/visual-search/88801/preserve", `{"media_ids":[1001],"reason":"Requisition","case_ref":"REQ-2026-VS","include_lcen_logs":true}`, "admin", "").Code)

	// 6. Business 404 Not Found paths
	releaseNotFound.Store(true)
	require.Equal(t, http.StatusNotFound, doReq(directRouter, http.MethodPost, "/admin/gdpr/legal-hold/release", string(releaseBody), "admin", "").Code)
	releaseNotFound.Store(false)
	require.Equal(t, http.StatusNotFound, doReq(directRouter, http.MethodPost, "/admin/media/visual-search/777777/expand", `{"limit":500}`, "admin", "").Code)
	require.Equal(t, http.StatusNotFound, doReq(directRouter, http.MethodPost, "/admin/moderation/audit/resolve", `{"report_id":777777,"decision":"validate","rationale":"missing"}`, "admin", "").Code)

	// 7. 500 Internal / Database / Cache Error paths (must never leak sentinelDBInternal in HTTP response)
	injectDBFailure.Store(true)
	w500Pharos := doReq(directRouter, http.MethodPost, "/admin/moderation/pharos-package", string(pharosBody), "admin", "")
	require.Equal(t, http.StatusInternalServerError, w500Pharos.Code)
	w500Hold := doReq(directRouter, http.MethodPost, "/admin/gdpr/legal-hold", string(holdBody), "admin", "")
	require.Equal(t, http.StatusInternalServerError, w500Hold.Code)
	w500VS := doReq(directRouter, http.MethodPost, "/admin/media/visual-search", `{"blob_id":500,"limit":100}`, "admin", "")
	require.Equal(t, http.StatusInternalServerError, w500VS.Code)
	injectDBFailure.Store(false)

	// Redis failure -> 500 on scheduler pause / resume / cluster topology
	redisSrv.SetFailCmd("SET", numan_error.New("redis write error"))
	w500Pause := doReq(directRouter, http.MethodPost, "/admin/scheduler/pause", `{"ttl_minutes":5,"reason":"fail"}`, "admin", "")
	require.Equal(t, http.StatusInternalServerError, w500Pause.Code)
	redisSrv.SetFailCmd("SET", nil)

	redisSrv.SetFailCmd("DEL", numan_error.New("redis del error"))
	w500Resume := doReq(directRouter, http.MethodPost, "/admin/scheduler/resume", "", "admin", "")
	require.Equal(t, http.StatusInternalServerError, w500Resume.Code)
	redisSrv.SetFailCmd("DEL", nil)

	redisSrv.SetFailCmd("SMEMBERS", numan_error.New("redis smembers error"))
	w500Topo := doReq(directRouter, http.MethodGet, "/admin/cluster/topology", "", "admin", "")
	require.Equal(t, http.StatusInternalServerError, w500Topo.Code)
	redisSrv.SetFailCmd("SMEMBERS", nil)

	// 8. Assert ZERO secret leaks in HTTP response bodies (including sentinelDBInternal!)
	allBodiesStr := allResponseBodies.String()
	for _, secret := range []string{
		sentinelJWT,
		sentinelHMAC,
		sentinelXSecret,
		sentinelPassword,
		sentinelTOTP,
		sentinelDeviceID,
		sentinelDBInternal,
		"SENTINEL_DB_PASS",
	} {
		assert.NotContains(t, allBodiesStr, secret, "HTTP responses must never leak secret %q", secret)
	}

	// 9. Assert ZERO secret leaks in captured structured logs (headers/credentials/DeviceID)
	logsRaw := logBuf.String()
	require.NotEmpty(t, logsRaw)
	for _, secret := range []string{
		sentinelJWT,
		sentinelHMAC,
		sentinelXSecret,
		sentinelPassword,
		sentinelTOTP,
		sentinelDeviceID,
	} {
		assert.NotContains(t, logsRaw, secret, "structured logs must never contain secret %q", secret)
	}

	// 10. Validate structured log fields across error & access logs
	lines := strings.Split(strings.TrimSpace(logsRaw), "\n")
	require.GreaterOrEqual(t, len(lines), 20)

	var (
		sawAccessInfo     bool
		sawAccessWarn     bool
		sawAccessError    bool
		sawErr500WithUser bool
		sawErr401         bool
		sawErr403WithUser bool
		sawErr400WithUser bool
	)

	for _, line := range lines {
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry), "log line must be valid JSON: %s", line)
		assert.NotEmpty(t, entry[numan_log.LogKeyTraceID], "every log line must carry trace_id: %s", line)

		msg, _ := entry["message"].(string)
		level, _ := entry["level"].(string)

		switch msg {
		case "http_request_completed":
			status, _ := entry[numan_log.LogKeyHTTPStatus].(float64)
			if level == "info" && int(status) >= 200 && int(status) < 300 {
				sawAccessInfo = true
			}
			if level == "warn" && (int(status) == http.StatusUnauthorized || int(status) == http.StatusForbidden) {
				sawAccessWarn = true
			}
			if level == "error" && int(status) == http.StatusInternalServerError {
				sawAccessError = true
			}
		case "http_error_response":
			assert.Equal(t, "error", level)
			assert.NotEmpty(t, entry[numan_log.LogKeyErrorCode])
			status, _ := entry[numan_log.LogKeyHTTPStatus].(float64)
			assert.Equal(t, http.StatusInternalServerError, int(status))
			if uid, ok := entry[numan_log.LogKeyUserID].(float64); ok && int64(uid) == adminUserID {
				sawErr500WithUser = true
			}
		case "http_security_error_response":
			assert.Equal(t, "warn", level)
			assert.NotEmpty(t, entry[numan_log.LogKeyErrorCode])
			status, _ := entry[numan_log.LogKeyHTTPStatus].(float64)
			if int(status) == http.StatusUnauthorized {
				sawErr401 = true
			}
			if int(status) == http.StatusForbidden {
				if uid, ok := entry[numan_log.LogKeyUserID].(float64); ok && int64(uid) == nonAdminUserID {
					sawErr403WithUser = true
				}
			}
		case "http_client_error_response":
			assert.Equal(t, "debug", level)
			assert.NotEmpty(t, entry[numan_log.LogKeyErrorCode])
			status, _ := entry[numan_log.LogKeyHTTPStatus].(float64)
			if int(status) == http.StatusBadRequest {
				if uid, ok := entry[numan_log.LogKeyUserID].(float64); ok && int64(uid) == adminUserID {
					sawErr400WithUser = true
				}
			}
		}
	}

	assert.True(t, sawAccessInfo, "expected INFO http_request_completed log")
	assert.True(t, sawAccessWarn, "expected WARN http_request_completed log")
	assert.True(t, sawAccessError, "expected ERROR http_request_completed log")
	assert.True(t, sawErr500WithUser, "expected ERROR http_error_response with user_id=%d", adminUserID)
	assert.True(t, sawErr401, "expected WARN http_security_error_response for 401")
	assert.True(t, sawErr403WithUser, "expected WARN http_security_error_response for 403 with user_id=%d", nonAdminUserID)
	assert.True(t, sawErr400WithUser, "expected DEBUG http_client_error_response for 400 with user_id=%d", adminUserID)
}

func TestAdminHandlers_WriteBehindAndAuditRevokeDemotion(t *testing.T) {
	gin.SetMode(gin.TestMode)
	require.NoError(t, pkg.InitSnowflake(1))

	redisSrv := test.SetupTestRedis(t)
	nowMs := domain.NowMillis()

	const (
		adminID      = int64(4001)
		targetUserID = int64(7050)
		sessionID    = int64(88001)
		demotedModID = int64(3011)
		keepModID    = int64(3012)
	)

	// Seed moderator stats where demotedModID starts at 0.60 so -0.25 drops below 0.50 threshold -> auto-demotion + Write-Behind
	require.NoError(t, cache_service.SaveModeratorStats(context.Background(), &moderation_models.ModeratorStatsRecord{
		UserID:              demotedModID,
		Grade:               variables.UserGradeModerator,
		ModeratorTrustScore: 0.60,
		UpdatedAt:           nowMs,
	}))
	require.NoError(t, repoRedis.UsersLite.SetObject(context.Background(), demotedModID, lite_models.UserLiteRequest{
		ID:       demotedModID,
		Username: "mod_demoted",
		Grade:    variables.UserGradeModerator,
	}))
	require.NoError(t, cache_service.SaveModeratorStats(context.Background(), &moderation_models.ModeratorStatsRecord{
		UserID:              keepModID,
		Grade:               variables.UserGradeModerator,
		ModeratorTrustScore: 0.90,
		UpdatedAt:           nowMs,
	}))

	superReportID := int64(9950)
	require.NoError(t, cache_service.SaveModerationTicket(context.Background(), &moderation_models.ModerationTicketRecord{
		ReportID:       superReportID,
		TargetType:     variables.ReportTargetUser,
		TargetID:       7099,
		TargetOwnerID:  7099,
		ReportOrigin:   variables.ReportOriginSystem,
		State:          variables.ReportStateEscalated,
		EscalationType: "blame_quota_audit",
		AuditBlameRecords: []moderation_models.BlameRecord{
			{ReportID: 501, ProposerModID: demotedModID, ValidatorModID: keepModID},
			{ReportID: 502, ProposerModID: demotedModID, ValidatorModID: keepModID},
			{ReportID: 503, ProposerModID: demotedModID, ValidatorModID: keepModID},
		},
	}))
	require.NoError(t, cache_service.IndexTicketInModerationQueue(context.Background(), variables.ModerationQueueAdmin, superReportID, 100.0))

	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "auth.func_load_sessions"):
			return test.NewMockRows([]string{
				"id", "user_id", "master_token", "firebase_installation_id", "device_info", "ip_history", "created_at", "expires_at",
			}, [][]driver.Value{
				{sessionID, targetUserID, "master-tok", "fcm-device-7050", []byte(`{}`), `{}`, nowMs, nowMs + 86400_000},
			}), nil
		case strings.Contains(query, "func_archive_closed_report"):
			return test.NewMockRows([]string{"archived"}, [][]driver.Value{{true}}), nil
		default:
			return test.NewMockRows([]string{"id"}, nil), nil
		}
	}, func(query string, args []driver.NamedValue) (driver.Result, error) {
		return driver.RowsAffected(1), nil
	})

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("userID", adminID)
		c.Set("user_grade", variables.UserGradeAdmin)
		c.Next()
	})
	r.POST("/admin/moderation/hard-ban", admin_handlers.AdminHardBanHandler)
	r.POST("/admin/moderation/audit/resolve", admin_handlers.ResolveAdminAuditHandler)

	// 1. AdminHardBanHandler -> blacklists session in L1 and enqueues EntitySession ActionDelete in Write-Behind
	banBody, err := json.Marshal(admin_models.AdminHardBanInput{
		TargetUserID: targetUserID,
		Reason:       "Critical platform abuse",
	})
	require.NoError(t, err)
	wBan := httptest.NewRecorder()
	reqBan := httptest.NewRequest(http.MethodPost, "/admin/moderation/hard-ban", bytes.NewReader(banBody))
	reqBan.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(wBan, reqBan)
	require.Equal(t, http.StatusOK, wBan.Code)

	revokedVal, errBL := repoRedis.SessionBlacklist.GetBytes(context.Background(), "7050:fcm-device-7050")
	require.NoError(t, errBL)
	assert.Equal(t, "revoked", string(revokedVal))

	// 2. ResolveAdminAuditHandler ("revoke") -> demotes mod < 0.50, updates L1 UsersLite, and enqueues EntityUser ActionUpdate in Write-Behind
	revokeBody, err := json.Marshal(admin_models.ResolveAdminAuditInput{
		ReportID:  superReportID,
		Decision:  "revoke",
		Rationale: "Blames unfounded on appeal",
	})
	require.NoError(t, err)
	wRevoke := httptest.NewRecorder()
	reqRevoke := httptest.NewRequest(http.MethodPost, "/admin/moderation/audit/resolve", bytes.NewReader(revokeBody))
	reqRevoke.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(wRevoke, reqRevoke)
	require.Equal(t, http.StatusOK, wRevoke.Code)

	var revokeOut admin_models.ResolveAdminAuditOutput
	require.NoError(t, json.Unmarshal(wRevoke.Body.Bytes(), &revokeOut))
	assert.Contains(t, revokeOut.DemotedModIDs, demotedModID)
	assert.NotContains(t, revokeOut.DemotedModIDs, keepModID)

	demotedLite, errLite := cache_service.GetUserLite(context.Background(), demotedModID)
	require.NoError(t, errLite)
	assert.Equal(t, variables.UserGradeUser, demotedLite.Grade)

	// 3. Assert Write-Behind queue contains both EntitySession Delete and EntityUser Update
	events := test.ReadWriteBehindEvents(t, redisSrv)
	var sawSessionDelete, sawUserUpdate bool
	for _, evt := range events {
		if evt.Type == repoRedis.EntitySession && evt.Action == repoRedis.ActionDelete && evt.ID == sessionID && evt.Targets == repoRedis.TargetAll {
			sawSessionDelete = true
		}
		if evt.Type == repoRedis.EntityUser && evt.Action == repoRedis.ActionUpdate && evt.ID == demotedModID && evt.Targets == repoRedis.TargetAll {
			sawUserUpdate = true
		}
	}
	assert.True(t, sawSessionDelete, "expected Write-Behind EntitySession Delete event in request_cache:q:*")
	assert.True(t, sawUserUpdate, "expected Write-Behind EntityUser Update event in request_cache:q:*")
}
