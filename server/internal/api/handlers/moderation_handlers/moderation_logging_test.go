package moderation_handlers_test

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/moderation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type moderationTestSecrets struct {
	JWT        string
	HMACSig    string
	HMACSecret string
	Password   string
	TOTP       string
	DeviceID   string
	DBInternal string
}

func defaultModerationTestSecrets() moderationTestSecrets {
	return moderationTestSecrets{
		JWT:        "eyJhbGciOiJIUzI1NiJ9.MOD_SENTINEL_JWT_PAYLOAD.MOD_SENTINEL_SIG",
		HMACSig:    "MOD_SENTINEL_HMAC_SIGNATURE_deadbeef998877",
		HMACSecret: "MOD_SENTINEL_X_SECRET_RATCHET_KEY_123456",
		Password:   "MOD_SENTINEL_PASSWORD_HASH_BCRYPT_9988",
		TOTP:       "MOD_SENTINEL_TOTP_BASE32_SECRET_ABCD",
		DeviceID:   "MOD_SENTINEL_FIREBASE_DEVICE_ID_XYZ_001",
		DBInternal: "pq: password=MOD_SENTINEL_DB_PASS host=10.0.0.99 sslmode=disable",
	}
}

func captureModerationTestLogger(t *testing.T) *bytes.Buffer {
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

func buildModerationLoggingRouter(
	userID any,
	hasUser bool,
	userGrade int,
	useModeratorGuard bool,
	traceID string,
	secrets moderationTestSecrets,
) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(middleware.AccessLogMiddleware())
	r.Use(func(c *gin.Context) {
		if traceID != "" {
			c.Set(numan_log.LogKeyTraceID, traceID)
			c.Request = c.Request.WithContext(numan_log.WithTraceID(c.Request.Context(), traceID))
		}
		if hasUser {
			c.Set("userID", userID)
			if id, ok := userID.(int64); ok && id > 0 {
				c.Request = c.Request.WithContext(numan_log.WithUserID(c.Request.Context(), id))
			}
		}
		if userGrade > 0 {
			c.Set("user_grade", userGrade)
		}
		c.Set("firebaseInstallationID", secrets.DeviceID)
		c.Set("hmac_secret", secrets.HMACSecret)
		c.Next()
	})

	// Secured user-facing moderation route (no ModeratorGuard in routes.go)
	r.POST("/moderation/tickets/info/reply", moderation_handlers.ReplyTicketInfoHandler)

	modGroup := r.Group("/moderation")
	if useModeratorGuard {
		modGroup.Use(middleware.ModeratorGuard())
	}
	modGroup.POST("/queue", moderation_handlers.GetModerationQueueHandler)
	modGroup.POST("/quarantine/review", moderation_handlers.ReviewQuarantineHandler)
	modGroup.POST("/content/takedown", moderation_handlers.TakedownContentHandler)
	modGroup.POST("/tickets/claim", moderation_handlers.ClaimTicketHandler)
	modGroup.POST("/tickets/release", moderation_handlers.ReleaseTicketHandler)
	modGroup.POST("/tickets/close", moderation_handlers.CloseTicketHandler)
	modGroup.POST("/tickets/info/request", moderation_handlers.RequestTicketInfoHandler)
	modGroup.POST("/tickets/blame/propose", moderation_handlers.ProposeBlameHandler)
	modGroup.POST("/tickets/blame/review", moderation_handlers.ReviewBlameHandler)
	modGroup.POST("/tickets/blame/final-vote", moderation_handlers.FinalVoteBlameHandler)
	modGroup.POST("/tickets/escalate", moderation_handlers.EscalateTicketHandler)
	modGroup.POST("/batch-like", moderation_handlers.ModBatchLikeHandler)

	return r
}

func performModerationRequest(r *gin.Engine, path string, body []byte, secrets moderationTestSecrets) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+secrets.JWT)
	req.Header.Set("X-Signature", secrets.HMACSig)
	req.Header.Set("X-Secret", secrets.HMACSecret)
	req.Header.Set("X-Device-ID", secrets.DeviceID)
	req.Header.Set("X-Password-Hash", secrets.Password)
	req.Header.Set("X-TOTP-Secret", secrets.TOTP)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func assertNoModerationSecretLeaks(t *testing.T, logs string, respBody string, secrets moderationTestSecrets) {
	t.Helper()
	for _, secret := range []string{
		secrets.JWT,
		secrets.HMACSig,
		secrets.HMACSecret,
		secrets.Password,
		secrets.TOTP,
		secrets.DeviceID,
	} {
		assert.NotContains(t, logs, secret, "structured logs must never leak secret %q", secret)
		assert.NotContains(t, respBody, secret, "HTTP response must never leak secret %q", secret)
	}
	assert.NotContains(t, respBody, secrets.DBInternal, "HTTP response must never leak internal DB error")
	for _, internalLeak := range []string{"sql:", "mongo:", "redis client is nil", "invalid character", "unexpected EOF"} {
		assert.NotContains(t, respBody, internalLeak, "HTTP response must never leak internal error detail %q", internalLeak)
	}
}

func parseLogLines(t *testing.T, logs string) []map[string]any {
	t.Helper()
	trimmed := strings.TrimSpace(logs)
	if trimmed == "" {
		return nil
	}
	rawLines := strings.Split(trimmed, "\n")
	entries := make([]map[string]any, 0, len(rawLines))
	for _, line := range rawLines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry), "invalid JSON log line: %s", line)
		entries = append(entries, entry)
	}
	return entries
}

func seedModerationLoggingUsers(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	users := []lite_models.UserLiteRequest{
		{ID: 2001, Username: "regular_user", Grade: variables.UserGradeUser, TrustScore: 0.6},
		{ID: 3001, Username: "mod_alpha", Grade: variables.UserGradeModerator, TrustScore: 0.9},
		{ID: 3002, Username: "mod_beta", Grade: variables.UserGradeModerator, TrustScore: 0.8},
		{ID: 3003, Username: "super_mod", Grade: variables.UserGradeModerator, TrustScore: 0.95},
		{ID: 3004, Username: "admin_mod", Grade: variables.UserGradeAdmin, TrustScore: 1.0},
		{ID: 6001, Username: "reporter_user", Grade: variables.UserGradeUser, TrustScore: 0.7},
	}
	for _, u := range users {
		require.NoError(t, redis.UsersLite.SetObject(ctx, u.ID, u))
	}
	require.NoError(t, cache_service.SaveModeratorStats(ctx, &moderation_models.ModeratorStatsRecord{
		UserID: 3002, Grade: variables.UserGradeModerator, ModeratorTrustScore: 0.80,
	}))
	require.NoError(t, cache_service.SaveModeratorStats(ctx, &moderation_models.ModeratorStatsRecord{
		UserID: 3003, Grade: variables.UserGradeModerator, ModeratorTrustScore: 0.95,
	}))
}

func TestModerationHandlers_StructuredLoggingNominalAll13Routes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	seedModerationLoggingUsers(t)
	logBuf := captureModerationTestLogger(t)
	secrets := defaultModerationTestSecrets()

	ctx := context.Background()
	now := domain.NowMillis()
	mediaCols := []string{"id", "owner_id", "blob_id", "storage_path", "visibility", "created_at", "updated_at"}
	postCols := []string{
		"id", "user_id", "content", "hashtags", "indirect_hashtags", "identifiers",
		"media_ids", "visibility", "priority_level", "location", "created_at", "updated_at",
		"like_count", "comment_count", "view_count", "report_count", "has_media",
		"vector", "vector_version", "telemetry_dwell_sum", "telemetry_dwell_sq", "telemetry_clicks",
	}

	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "content.get_media"):
			return test.NewMockRows(mediaCols, [][]driver.Value{
				{int64(70), int64(10), int64(0), "uploads/log_test.avif", int64(2), now, now},
			}), nil
		case strings.Contains(query, "content.func_load_posts"):
			return test.NewMockRows(postCols, [][]driver.Value{
				{
					int64(500), int64(10), "Quarantine post", "{tag}", "{}", "{}",
					"{70}", 3, 0, "Paris", now, now, 0, 0, 0, 0, true,
					"{}", 1, float64(0), float64(0), 0,
				},
			}), nil
		case strings.Contains(query, "func_archive_closed_report"):
			return test.NewMockRows([]string{"archived"}, [][]driver.Value{{true}}), nil
		default:
			return test.NewMockRows([]string{}, nil), nil
		}
	}, func(query string, args []driver.NamedValue) (driver.Result, error) {
		return driver.RowsAffected(1), nil
	})

	// Seed tickets for all ticket lifecycle routes
	require.NoError(t, cache_service.SaveModerationTicket(ctx, &moderation_models.ModerationTicketRecord{
		ReportID: 901, TargetType: variables.ReportTargetPost, TargetID: 101,
		State: variables.ReportStatePending, PriorityScore: 20.0,
	}))
	require.NoError(t, cache_service.IndexTicketInModerationQueue(ctx, variables.ModerationQueueActive, 901, 20.0))
	require.NoError(t, cache_service.SaveModerationTicket(ctx, &moderation_models.ModerationTicketRecord{
		ReportID: 902, TargetType: variables.ReportTargetPost, TargetID: 102,
		State: variables.ReportStateInProgress, ClaimedByModID: 3001, PriorityScore: 20.0,
	}))
	require.NoError(t, cache_service.SaveModerationTicket(ctx, &moderation_models.ModerationTicketRecord{
		ReportID: 903, TargetType: variables.ReportTargetPost, TargetID: 103,
		State: variables.ReportStateInProgress, ClaimedByModID: 3001, ReporterIDs: []int64{6001},
	}))
	require.NoError(t, cache_service.SaveModerationTicket(ctx, &moderation_models.ModerationTicketRecord{
		ReportID: 904, TargetType: variables.ReportTargetPost, TargetID: 104,
		State: variables.ReportStateWaitingForInfo, ClaimedByModID: 3001, ReporterIDs: []int64{6001}, InfoRequestMessage: "Clarification?",
	}))
	require.NoError(t, cache_service.SaveModerationTicket(ctx, &moderation_models.ModerationTicketRecord{
		ReportID: 905, TargetType: variables.ReportTargetPost, TargetID: 105,
		State: variables.ReportStateInProgress, ClaimedByModID: 3001, PriorityScore: 30.0,
	}))
	require.NoError(t, cache_service.SaveModerationTicket(ctx, &moderation_models.ModerationTicketRecord{
		ReportID: 906, TargetType: variables.ReportTargetPost, TargetID: 106, TargetOwnerID: 7006,
		State: variables.ReportStatePendingPeerReview, ProposerModID: 3001, BlameMotivation: "Infraction", PriorityScore: 30.0,
	}))
	require.NoError(t, cache_service.SaveModerationTicket(ctx, &moderation_models.ModerationTicketRecord{
		ReportID: 907, TargetType: variables.ReportTargetPost, TargetID: 107,
		State: variables.ReportStatePendingFinalVote, ProposerModID: 3001, ReviewerModID: 3002, BlameMotivation: "Dispute", PriorityScore: 35.0,
	}))
	require.NoError(t, cache_service.SaveModerationTicket(ctx, &moderation_models.ModerationTicketRecord{
		ReportID: 908, TargetType: variables.ReportTargetPost, TargetID: 108,
		State: variables.ReportStateInProgress, ClaimedByModID: 3001, PriorityScore: 50.0,
	}))
	require.NoError(t, cache_service.SaveModerationTicket(ctx, &moderation_models.ModerationTicketRecord{
		ReportID: 909, TargetType: variables.ReportTargetPost, TargetID: 109,
		State: variables.ReportStateInProgress, ClaimedByModID: 3001, ReporterIDs: []int64{6001},
	}))

	cases := []struct {
		path   string
		userID int64
		grade  int
		body   string
	}{
		{path: "/moderation/queue", userID: 3001, grade: variables.UserGradeModerator, body: `{"limit":10,"offset":0}`},
		{path: "/moderation/quarantine/review", userID: 3001, grade: variables.UserGradeModerator, body: `{"media_id":70,"post_id":500,"decision":"approve","reason":"OK"}`},
		{path: "/moderation/content/takedown", userID: 3001, grade: variables.UserGradeModerator, body: `{"target_type":0,"target_id":12345,"reason":"Contenu illicite"}`},
		{path: "/moderation/tickets/claim", userID: 3001, grade: variables.UserGradeModerator, body: `{"report_id":901}`},
		{path: "/moderation/tickets/release", userID: 3001, grade: variables.UserGradeModerator, body: `{"report_id":902}`},
		{path: "/moderation/tickets/close", userID: 3001, grade: variables.UserGradeModerator, body: `{"report_id":909,"is_dismiss":true,"rationale":"Sans suite"}`},
		{path: "/moderation/tickets/info/request", userID: 3001, grade: variables.UserGradeModerator, body: `{"report_id":903,"question":"Pouvez-vous préciser ?"}`},
		{path: "/moderation/tickets/info/reply", userID: 6001, grade: variables.UserGradeUser, body: `{"report_id":904,"reply":"Voici la précision."}`},
		{path: "/moderation/tickets/blame/propose", userID: 3001, grade: variables.UserGradeModerator, body: `{"report_id":905,"motivation":"Harcèlement"}`},
		{path: "/moderation/tickets/blame/review", userID: 3002, grade: variables.UserGradeModerator, body: `{"report_id":906,"decision":"validate","rationale":"Confirmé"}`},
		{path: "/moderation/tickets/blame/final-vote", userID: 3003, grade: variables.UserGradeModerator, body: `{"report_id":907,"decision":"reject_blame","rationale":"Rejeté"}`},
		{path: "/moderation/tickets/escalate", userID: 3001, grade: variables.UserGradeModerator, body: `{"report_id":908,"escalation_type":"hard_ban_request","reason":"Critique"}`},
		{path: "/moderation/batch-like", userID: 3001, grade: variables.UserGradeModerator, body: `{"author_user_ids":[101,102],"reason":"Qualité"}`},
	}

	for _, tc := range cases {
		logBuf.Reset()
		traceID := "trace-mod-ok-" + strings.ReplaceAll(strings.TrimPrefix(tc.path, "/moderation/"), "/", "-")
		r := buildModerationLoggingRouter(tc.userID, true, tc.grade, true, traceID, secrets)
		w := performModerationRequest(r, tc.path, []byte(tc.body), secrets)
		require.Equal(t, http.StatusOK, w.Code, "path=%s body=%s", tc.path, w.Body.String())

		logs := logBuf.String()
		assertNoModerationSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseLogLines(t, logs)
		var sawCompleted bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawCompleted = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, traceID, entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(tc.userID), entry[numan_log.LogKeyUserID])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
				assert.Equal(t, tc.path, entry[numan_log.LogKeyRoute])
			}
		}
		assert.True(t, sawCompleted, "expected http_request_completed log for %s", tc.path)
	}
}

func TestModerationHandlers_ErrorPathsAndSecurityLoggingAll13Routes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	seedModerationLoggingUsers(t)
	logBuf := captureModerationTestLogger(t)
	secrets := defaultModerationTestSecrets()

	all13Routes := []string{
		"/moderation/queue",
		"/moderation/quarantine/review",
		"/moderation/content/takedown",
		"/moderation/tickets/claim",
		"/moderation/tickets/release",
		"/moderation/tickets/close",
		"/moderation/tickets/info/request",
		"/moderation/tickets/info/reply",
		"/moderation/tickets/blame/propose",
		"/moderation/tickets/blame/review",
		"/moderation/tickets/blame/final-vote",
		"/moderation/tickets/escalate",
		"/moderation/batch-like",
	}

	modGuardRoutes := []string{
		"/moderation/queue",
		"/moderation/quarantine/review",
		"/moderation/content/takedown",
		"/moderation/tickets/claim",
		"/moderation/tickets/release",
		"/moderation/tickets/close",
		"/moderation/tickets/info/request",
		"/moderation/tickets/blame/propose",
		"/moderation/tickets/blame/review",
		"/moderation/tickets/blame/final-vote",
		"/moderation/tickets/escalate",
		"/moderation/batch-like",
	}

	t.Run("400_Bad_Request_all_13_routes_emit_debug_log_with_trace_id_user_id_error_code_and_no_secrets", func(t *testing.T) {
		r := buildModerationLoggingRouter(int64(3001), true, variables.UserGradeModerator, true, "trace-mod-400", secrets)
		for _, path := range all13Routes {
			logBuf.Reset()
			w := performModerationRequest(r, path, []byte(`{malformed_json`), secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "path=%s", path)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-mod-400", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertNoModerationSecretLeaks(t, logs, w.Body.String(), secrets)

			entries := parseLogLines(t, logs)
			var sawErrLog bool
			for _, entry := range entries {
				if entry["message"] == "http_client_error_response" {
					sawErrLog = true
					assert.Equal(t, "debug", entry["level"])
					assert.Equal(t, "trace-mod-400", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(3001), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeInvalidPayload, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusBadRequest), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawErrLog, "expected http_client_error_response log for %s", path)
		}
	})

	t.Run("401_Unauthorized_missing_and_corrupt_userID_all_13_routes", func(t *testing.T) {
		rMissing := buildModerationLoggingRouter(nil, false, 0, true, "trace-mod-401-missing", secrets)
		rCorrupt := buildModerationLoggingRouter(struct{}{}, true, 0, true, "trace-mod-401-corrupt", secrets)

		for _, path := range all13Routes {
			// Missing userID
			logBuf.Reset()
			wMissing := performModerationRequest(rMissing, path, []byte(`{}`), secrets)
			require.Equal(t, http.StatusUnauthorized, wMissing.Code, "path=%s", path)

			var respMissing numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wMissing.Body.Bytes(), &respMissing))
			assert.Equal(t, numan_error.CodeUserIsNotIdentified, respMissing.Code)
			assert.Equal(t, "trace-mod-401-missing", respMissing.TraceID)
			assertNoModerationSecretLeaks(t, logBuf.String(), wMissing.Body.String(), secrets)

			var sawWarnMissing bool
			for _, entry := range parseLogLines(t, logBuf.String()) {
				if entry["message"] == "http_security_error_response" {
					sawWarnMissing = true
					assert.Equal(t, "warn", entry["level"])
					assert.Equal(t, "trace-mod-401-missing", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, numan_error.CodeUserIsNotIdentified, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusUnauthorized), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawWarnMissing, "expected http_security_error_response for missing userID on %s", path)

			// Corrupt userID
			logBuf.Reset()
			wCorrupt := performModerationRequest(rCorrupt, path, []byte(`{}`), secrets)
			require.Equal(t, http.StatusUnauthorized, wCorrupt.Code, "path=%s", path)

			var respCorrupt numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wCorrupt.Body.Bytes(), &respCorrupt))
			assert.Equal(t, numan_error.CodeUnauthorized, respCorrupt.Code)
			assert.Equal(t, "trace-mod-401-corrupt", respCorrupt.TraceID)
			assertNoModerationSecretLeaks(t, logBuf.String(), wCorrupt.Body.String(), secrets)
		}
	})

	t.Run("403_Forbidden_ModeratorGuard_blocks_regular_user_across_all_12_mod_routes_and_business_403_on_reply", func(t *testing.T) {
		r := buildModerationLoggingRouter(int64(2001), true, variables.UserGradeUser, true, "trace-mod-403", secrets)
		for _, path := range modGuardRoutes {
			logBuf.Reset()
			w := performModerationRequest(r, path, []byte(`{}`), secrets)
			require.Equal(t, http.StatusForbidden, w.Code, "path=%s", path)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeForbidden, resp.Code)
			assert.Equal(t, "trace-mod-403", resp.TraceID)
			assertNoModerationSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)

			var sawSecWarn bool
			for _, entry := range parseLogLines(t, logBuf.String()) {
				if entry["message"] == "http_security_error_response" {
					sawSecWarn = true
					assert.Equal(t, "warn", entry["level"])
					assert.Equal(t, "trace-mod-403", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(2001), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeForbidden, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusForbidden), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawSecWarn, "expected http_security_error_response on %s", path)
		}

		// Business 403 on /moderation/tickets/info/reply (non-reporter caller)
		ctx := context.Background()
		require.NoError(t, cache_service.SaveModerationTicket(ctx, &moderation_models.ModerationTicketRecord{
			ReportID: 950, TargetType: variables.ReportTargetPost, TargetID: 550,
			State: variables.ReportStateWaitingForInfo, ClaimedByModID: 3001, ReporterIDs: []int64{6001},
		}))
		logBuf.Reset()
		wReply := performModerationRequest(r, "/moderation/tickets/info/reply", []byte(`{"report_id":950,"reply":"Not reporter"}`), secrets)
		require.Equal(t, http.StatusForbidden, wReply.Code)
		assertNoModerationSecretLeaks(t, logBuf.String(), wReply.Body.String(), secrets)
		assert.Contains(t, logBuf.String(), `"error_code":"FORBIDDEN_ACCESS"`)
		assert.Contains(t, logBuf.String(), `"http_status":403`)

		// Business 403 Four-Eyes self-review prohibition on /moderation/tickets/blame/review
		require.NoError(t, cache_service.SaveModerationTicket(ctx, &moderation_models.ModerationTicketRecord{
			ReportID: 951, TargetType: variables.ReportTargetPost, TargetID: 551,
			State: variables.ReportStatePendingPeerReview, ProposerModID: 3001, BlameMotivation: "Test",
		}))
		rMod := buildModerationLoggingRouter(int64(3001), true, variables.UserGradeModerator, true, "trace-mod-403-4eyes", secrets)
		logBuf.Reset()
		w4Eyes := performModerationRequest(rMod, "/moderation/tickets/blame/review", []byte(`{"report_id":951,"decision":"validate","rationale":"Self"}`), secrets)
		require.Equal(t, http.StatusForbidden, w4Eyes.Code)
		assertNoModerationSecretLeaks(t, logBuf.String(), w4Eyes.Body.String(), secrets)
		assert.Contains(t, logBuf.String(), `"error_code":"FORBIDDEN_ACCESS"`)
		assert.Contains(t, logBuf.String(), `"trace_id":"trace-mod-403-4eyes"`)
	})

	t.Run("404_Not_Found_and_409_Conflict_emit_structured_logs_without_secrets", func(t *testing.T) {
		mediaCols := []string{"id", "owner_id", "blob_id", "storage_path", "visibility", "created_at", "updated_at"}
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "content.get_media") {
				return test.NewMockRows(mediaCols, [][]driver.Value{}), nil
			}
			return test.NewMockRows([]string{}, nil), nil
		}, nil)

		r := buildModerationLoggingRouter(int64(3004), true, variables.UserGradeAdmin, true, "trace-mod-404", secrets)
		notFoundCases := []struct {
			path string
			body string
		}{
			{path: "/moderation/quarantine/review", body: `{"media_id":99999,"decision":"approve"}`},
			{path: "/moderation/tickets/claim", body: `{"report_id":99999}`},
			{path: "/moderation/tickets/release", body: `{"report_id":99999}`},
			{path: "/moderation/tickets/close", body: `{"report_id":99999,"is_dismiss":true,"rationale":"N/A"}`},
			{path: "/moderation/tickets/info/request", body: `{"report_id":99999,"question":"Question ?"}`},
			{path: "/moderation/tickets/info/reply", body: `{"report_id":99999,"reply":"Reply"}`},
			{path: "/moderation/tickets/blame/propose", body: `{"report_id":99999,"motivation":"Reason"}`},
			{path: "/moderation/tickets/blame/review", body: `{"report_id":99999,"decision":"validate","rationale":"Validé"}`},
			{path: "/moderation/tickets/blame/final-vote", body: `{"report_id":99999,"decision":"reject_blame","rationale":"Rejeté"}`},
			{path: "/moderation/tickets/escalate", body: `{"report_id":99999,"escalation_type":"hard_ban_request","reason":"Urgent"}`},
		}

		for _, tc := range notFoundCases {
			logBuf.Reset()
			w := performModerationRequest(r, tc.path, []byte(tc.body), secrets)
			require.Equal(t, http.StatusNotFound, w.Code, "path=%s body=%s", tc.path, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeNotFound, resp.Code)
			assert.Equal(t, "trace-mod-404", resp.TraceID)
			assertNoModerationSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
			assert.Contains(t, logBuf.String(), `"error_code":"RESOURCE_NOT_FOUND"`)
			assert.Contains(t, logBuf.String(), `"http_status":404`)
		}

		// 409 Conflict: claiming a ticket that is already InProgress
		ctx := context.Background()
		require.NoError(t, cache_service.SaveModerationTicket(ctx, &moderation_models.ModerationTicketRecord{
			ReportID: 960, TargetType: variables.ReportTargetPost, TargetID: 560,
			State: variables.ReportStateInProgress, ClaimedByModID: 3001,
		}))
		r409 := buildModerationLoggingRouter(int64(3002), true, variables.UserGradeModerator, true, "trace-mod-409", secrets)
		logBuf.Reset()
		w409 := performModerationRequest(r409, "/moderation/tickets/claim", []byte(`{"report_id":960}`), secrets)
		require.Equal(t, http.StatusConflict, w409.Code)

		var resp409 numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w409.Body.Bytes(), &resp409))
		assert.Equal(t, numan_error.CodeConflict, resp409.Code)
		assert.Equal(t, "trace-mod-409", resp409.TraceID)
		assertNoModerationSecretLeaks(t, logBuf.String(), w409.Body.String(), secrets)
		assert.Contains(t, logBuf.String(), `"error_code":"RESOURCE_CONFLICT"`)
		assert.Contains(t, logBuf.String(), `"http_status":409`)
	})

	t.Run("500_Internal_Server_Error_DB_and_Redis_failures_across_all_13_routes_never_leak_internal_details_or_secrets", func(t *testing.T) {
		// Part A: Postgres DB error with sentinelDBInternal on DB-backed routes
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New(secrets.DBInternal)
		}, func(query string, args []driver.NamedValue) (driver.Result, error) {
			return nil, numan_error.New(secrets.DBInternal)
		})

		rDB := buildModerationLoggingRouter(int64(3004), true, variables.UserGradeAdmin, true, "trace-mod-500-db", secrets)
		dbFailCases := []struct {
			path string
			body string
		}{
			{path: "/moderation/queue", body: `{"limit":10,"offset":0}`},
			{path: "/moderation/quarantine/review", body: `{"media_id":70,"decision":"approve"}`},
			{path: "/moderation/content/takedown", body: `{"target_type":0,"target_id":12345,"reason":"Severe","severe_illicit":true,"dsa_category":"hate_speech"}`},
		}

		for _, tc := range dbFailCases {
			logBuf.Reset()
			w := performModerationRequest(rDB, tc.path, []byte(tc.body), secrets)
			require.Equal(t, http.StatusInternalServerError, w.Code, "path=%s body=%s", tc.path, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, "trace-mod-500-db", resp.TraceID)
			assert.NotEmpty(t, resp.Error)
			assertNoModerationSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)

			var saw500 bool
			for _, entry := range parseLogLines(t, logBuf.String()) {
				if entry["message"] == "http_error_response" {
					saw500 = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, "trace-mod-500-db", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(3004), entry[numan_log.LogKeyUserID])
					assert.NotEmpty(t, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, saw500, "expected http_error_response for %s", tc.path)
		}

		// Part B: Redis unavailable on all 10 Redis-backed routes (without ModeratorGuard blocking pre-handler)
		restoreRedis := test.DisableTestRedis(t)
		defer restoreRedis()

		rRedis := buildModerationLoggingRouter(int64(3004), true, variables.UserGradeAdmin, false, "trace-mod-500-redis", secrets)
		redisFailCases := []struct {
			path string
			body string
		}{
			{path: "/moderation/tickets/claim", body: `{"report_id":901}`},
			{path: "/moderation/tickets/release", body: `{"report_id":902}`},
			{path: "/moderation/tickets/close", body: `{"report_id":909,"is_dismiss":true,"rationale":"Close"}`},
			{path: "/moderation/tickets/info/request", body: `{"report_id":903,"question":"Question?"}`},
			{path: "/moderation/tickets/info/reply", body: `{"report_id":904,"reply":"Reply"}`},
			{path: "/moderation/tickets/blame/propose", body: `{"report_id":905,"motivation":"Motif"}`},
			{path: "/moderation/tickets/blame/review", body: `{"report_id":906,"decision":"validate","rationale":"Validé"}`},
			{path: "/moderation/tickets/blame/final-vote", body: `{"report_id":907,"decision":"reject_blame","rationale":"Rejeté"}`},
			{path: "/moderation/tickets/escalate", body: `{"report_id":908,"escalation_type":"hard_ban_request","reason":"Urgent"}`},
			{path: "/moderation/batch-like", body: `{"author_user_ids":[101,102],"reason":"Qualité"}`},
		}

		for _, tc := range redisFailCases {
			logBuf.Reset()
			w := performModerationRequest(rRedis, tc.path, []byte(tc.body), secrets)
			require.Equal(t, http.StatusInternalServerError, w.Code, "path=%s body=%s", tc.path, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, "trace-mod-500-redis", resp.TraceID)
			assert.NotEmpty(t, resp.Error)
			assertNoModerationSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)

			var saw500 bool
			for _, entry := range parseLogLines(t, logBuf.String()) {
				if entry["message"] == "http_error_response" {
					saw500 = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, "trace-mod-500-redis", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(3004), entry[numan_log.LogKeyUserID])
					assert.NotEmpty(t, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, saw500, "expected http_error_response for %s", tc.path)
		}
	})
}
