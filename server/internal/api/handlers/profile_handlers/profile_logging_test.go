package profile_handlers_test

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

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/profile_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/profile_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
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
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type profileTestSecrets struct {
	JWT        string
	HMACSig    string
	HMACSecret string
	Password   string
	TOTP       string
	DeviceID   string
	DBInternal string
}

func defaultProfileTestSecrets() profileTestSecrets {
	return profileTestSecrets{
		JWT:        "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.sentinel_profile_jwt_payload.sentinel_sig",
		HMACSig:    "deadbeefcafebabe_sentinel_profile_hmac_signature_998877",
		HMACSecret: "sentinel_profile_hmac_shared_secret_do_not_log_123456",
		Password:   "sentinel_profile_password_hash_bcrypt_do_not_log",
		TOTP:       "sentinel_profile_totp_base32_secret_do_not_log",
		DeviceID:   "sentinel-profile-firebase-device-id-xyz-987654",
		DBInternal: "postgres://numan:sentinel_db_pass@10.0.0.99:5432/numan",
	}
}

type safeProfileLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *safeProfileLogBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *safeProfileLogBuffer) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf.Reset()
}

func (s *safeProfileLogBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func captureProfileTestLogger(t *testing.T) *safeProfileLogBuffer {
	t.Helper()
	buf := &safeProfileLogBuffer{}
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

func buildProfileLoggingRouter(userIDVal any, hasUser bool, traceID, sessionID string, secrets profileTestSecrets) *gin.Engine {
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
	r.POST("/profile/get", profile_handlers.GetProfileHandler)
	return r
}

func performProfileRequest(r *gin.Engine, path string, body []byte, secrets profileTestSecrets) *httptest.ResponseRecorder {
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

func assertNoProfileSecretLeaks(t *testing.T, logs, respBody string, secrets profileTestSecrets) {
	t.Helper()
	for _, secret := range []string{
		secrets.JWT,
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
		"clé 'userID' introuvable",
		"invalid character",
		"PostgresDB",
		"sql:",
		"mongo:",
	} {
		assert.NotContains(t, respBody, internalLeak, "HTTP response must never leak internal detail %q", internalLeak)
	}
}

func parseProfileJSONLogEntries(t *testing.T, raw string) []map[string]any {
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

var profileUserRowColumns = []string{
	"id", "username", "email", "email_verified", "phone", "phone_verified",
	"password_hash", "first_name", "last_name", "birthdate", "sex", "bio",
	"profile_picture_id", "grade", "location", "school", "work", "badges",
	"desactivated", "banned", "ban_reason", "ban_expires_at", "created_at", "updated_at",
	"two_factor_enabled", "two_factor_method", "totp_secret", "trust_score", "last_infraction_at",
}

func seedProfileLoggingFixtures(t *testing.T, userID int64, username string, privacy user_settings_models.PrivacySettings, secrets profileTestSecrets) {
	t.Helper()
	ctx := context.Background()
	now := domain.NowTime()
	nowMs := domain.TimeToMillis(now)

	postID := userID*10 + 1
	commentID := userID*100 + 1

	require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
		ID:         userID,
		Username:   username,
		Grade:      variables.UserGradeUser,
		TrustScore: 0.90,
	}))
	require.NoError(t, object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{
		ID:        userID,
		UserID:    userID,
		Privacy:   privacy,
		CreatedAt: nowMs,
		UpdatedAt: nowMs,
	}))
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID:           postID,
		UserID:       userID,
		Content:      "Profile logging post",
		Visibility:   variables.PostVisibilityAll,
		CommentCount: 1,
		CreatedAt:    nowMs,
		UpdatedAt:    nowMs,
	}))
	require.NoError(t, object_cache_service.SetCommentInObjectCache(ctx, comment_models.CommentPayload{
		ID:        commentID,
		PostID:    postID,
		UserID:    userID,
		Content:   "Profile logging comment",
		CreatedAt: now.UTC().Format(time.RFC3339),
		UpdatedAt: now.UTC().Format(time.RFC3339),
	}))
	require.NoError(t, redis.PostComments.ZAdd(ctx, postID, float64(nowMs), strconv.FormatInt(commentID, 10)))
	require.NoError(t, redis.UserTimeline.ZAdd(ctx, userID, float64(nowMs), strconv.FormatInt(postID, 10)))
	require.NoError(t, redis.UserRepostsIndex.ZAdd(ctx, userID, 0, variables.UserRepostsEmptyMarker))

	_ = secrets
}

func TestProfileHandlers_NominalPathsAndStructuredLogging_NoSecretLeaks(t *testing.T) {
	srv := test.SetupTestRedis(t)
	secrets := defaultProfileTestSecrets()
	now := domain.NowTime()

	const (
		callerID    = int64(2001)
		otherUserID = int64(2002)
	)

	seedProfileLoggingFixtures(t, callerID, "alice_self", user_settings_models.PrivacySettings{
		ProfileVisibility: variables.ProfileVisibilityPublic,
		ShowLocation:      true,
		ShowOnlineStatus:  true,
	}, secrets)
	seedProfileLoggingFixtures(t, otherUserID, "bob_public", user_settings_models.PrivacySettings{
		ProfileVisibility: variables.ProfileVisibilityPublic,
		ShowLocation:      false,
		ShowOnlineStatus:  false,
	}, secrets)

	// Return user rows containing sentinel Password and TOTP secrets from L3 Postgres
	// to prove neither UserProfileView nor numan_log leaks DB-stored secrets.
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "auth.func_load_user") && len(args) > 0 {
			requestedID, _ := args[0].Value.(int64)
			if requestedID == callerID {
				return test.NewMockRows(profileUserRowColumns, [][]driver.Value{{
					callerID, "alice_self", "alice@numan.app", true, "+33612345678", true,
					secrets.Password, "Alice", "Dupont", "2000-01-01T00:00:00Z", 1, "Bio Alice",
					nil, 0, "Paris", nil, nil, "{}",
					false, false, nil, nil, now, now,
					true, 1, secrets.TOTP, 0.90, int64(0),
				}}), nil
			}
			if requestedID == otherUserID {
				return test.NewMockRows(profileUserRowColumns, [][]driver.Value{{
					otherUserID, "bob_public", "bob@numan.app", true, "+33600000002", true,
					secrets.Password, "Bob", "Martin", "2000-01-01T00:00:00Z", 1, "Bio Bob",
					nil, 0, "SecretCity", nil, nil, "{}",
					false, false, nil, nil, now, now,
					true, 1, secrets.TOTP, 0.90, int64(0),
				}}), nil
			}
		}
		return test.NewMockRows([]string{"id"}, nil), nil
	}, nil)

	logBuf := captureProfileTestLogger(t)

	t.Run("self profile 200 emits info access log with trace_id and zero secret leaks", func(t *testing.T) {
		logBuf.Reset()
		router := buildProfileLoggingRouter(callerID, true, "trace-profile-self-200", "sess-profile-self", secrets)
		w := performProfileRequest(router, "/profile/get", []byte(`{"limit":1}`), secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out profile_models.GetProfileOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, callerID, out.User.ID)
		assert.Equal(t, "alice_self", out.User.Username)
		assert.Equal(t, "Paris", out.User.Location)
		assert.Len(t, out.Posts, 1)

		// Allow async L3->L2 promotion goroutine to enqueue into FakeRedis before subtest cleanup.
		require.Eventually(t, func() bool {
			for _, evt := range test.ReadWriteBehindEvents(t, srv) {
				if evt.ID == callerID && evt.Type == redis.EntityUser && evt.Action == redis.ActionUpdate && evt.Targets == redis.TargetMongo {
					return true
				}
			}
			return false
		}, 500*time.Millisecond, 5*time.Millisecond)

		logs := logBuf.String()
		assertNoProfileSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseProfileJSONLogEntries(t, logs)
		var sawAccessLog bool
		for _, e := range entries {
			if e["message"] == "http_request_completed" {
				sawAccessLog = true
				assert.Equal(t, "info", e["level"])
				assert.Equal(t, "trace-profile-self-200", e[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), e[numan_log.LogKeyUserID])
				assert.Equal(t, "sess-profile-self", e[numan_log.LogKeySessionID])
				assert.Equal(t, http.MethodPost, e[numan_log.LogKeyMethod])
				assert.Equal(t, "/profile/get", e[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), e[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccessLog, "expected http_request_completed log entry")
	})

	t.Run("other public profile 200 masks location and online status without secret leaks", func(t *testing.T) {
		logBuf.Reset()
		router := buildProfileLoggingRouter(callerID, true, "trace-profile-other-200", "sess-profile-other", secrets)
		w := performProfileRequest(router, "/profile/get", []byte(`{"target_id":2002,"limit":1}`), secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out profile_models.GetProfileOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, otherUserID, out.User.ID)
		assert.Equal(t, "bob_public", out.User.Username)
		assert.Empty(t, out.User.Location)
		assert.False(t, out.User.IsOnline)

		require.Eventually(t, func() bool {
			for _, evt := range test.ReadWriteBehindEvents(t, srv) {
				if evt.ID == otherUserID && evt.Type == redis.EntityUser && evt.Action == redis.ActionUpdate && evt.Targets == redis.TargetMongo {
					return true
				}
			}
			return false
		}, 500*time.Millisecond, 5*time.Millisecond)

		logs := logBuf.String()
		assertNoProfileSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseProfileJSONLogEntries(t, logs)
		var sawAccessLog bool
		for _, e := range entries {
			if e["message"] == "http_request_completed" {
				sawAccessLog = true
				assert.Equal(t, "info", e["level"])
				assert.Equal(t, "trace-profile-other-200", e[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), e[numan_log.LogKeyUserID])
				assert.Equal(t, "sess-profile-other", e[numan_log.LogKeySessionID])
				assert.Equal(t, float64(http.StatusOK), e[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccessLog, "expected http_request_completed log entry")
	})
}

func TestProfileHandlers_ErrorPathsAndStructuredLogging_NoSecretLeaks(t *testing.T) {
	_ = test.SetupTestRedis(t)
	logBuf := captureProfileTestLogger(t)
	secrets := defaultProfileTestSecrets()

	t.Run("401 and 400 auth context errors emit structured logs without leaks", func(t *testing.T) {
		// Missing userID -> 401 USER_NOT_IDENTIFIED
		logBuf.Reset()
		rMissing := buildProfileLoggingRouter(nil, false, "trace-prof-missing-uid", "sess-prof-unauth", secrets)
		wMissing := performProfileRequest(rMissing, "/profile/get", []byte(`{}`), secrets)
		require.Equal(t, http.StatusUnauthorized, wMissing.Code)
		var respMissing numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wMissing.Body.Bytes(), &respMissing))
		assert.Equal(t, numan_error.CodeUserIsNotIdentified, respMissing.Code)
		assert.Equal(t, "trace-prof-missing-uid", respMissing.TraceID)
		assertNoProfileSecretLeaks(t, logBuf.String(), wMissing.Body.String(), secrets)

		entries := parseProfileJSONLogEntries(t, logBuf.String())
		var sawSecurityWarn, sawAccessWarn bool
		for _, e := range entries {
			if e["message"] == "http_security_error_response" {
				sawSecurityWarn = true
				assert.Equal(t, "warn", e["level"])
				assert.Equal(t, "trace-prof-missing-uid", e[numan_log.LogKeyTraceID])
				assert.Equal(t, numan_error.CodeUserIsNotIdentified, e[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusUnauthorized), e[numan_log.LogKeyHTTPStatus])
			}
			if e["message"] == "http_request_completed" {
				sawAccessWarn = true
				assert.Equal(t, "warn", e["level"])
				assert.Equal(t, float64(http.StatusUnauthorized), e[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawSecurityWarn, "expected http_security_error_response warn log")
		assert.True(t, sawAccessWarn, "expected http_request_completed warn log")

		// Corrupt userID type -> 401 UNAUTHORIZED
		logBuf.Reset()
		rCorrupt := buildProfileLoggingRouter(struct{}{}, true, "trace-prof-corrupt-uid", "sess-prof-corrupt", secrets)
		wCorrupt := performProfileRequest(rCorrupt, "/profile/get", []byte(`{}`), secrets)
		require.Equal(t, http.StatusUnauthorized, wCorrupt.Code)
		var respCorrupt numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wCorrupt.Body.Bytes(), &respCorrupt))
		assert.Equal(t, numan_error.CodeUnauthorized, respCorrupt.Code)
		assert.Equal(t, "trace-prof-corrupt-uid", respCorrupt.TraceID)
		assertNoProfileSecretLeaks(t, logBuf.String(), wCorrupt.Body.String(), secrets)

		// Invalid string userID -> 400 INVALID_PAYLOAD
		logBuf.Reset()
		rBadStr := buildProfileLoggingRouter("not-a-number", true, "trace-prof-badstr-uid", "sess-prof-badstr", secrets)
		wBadStr := performProfileRequest(rBadStr, "/profile/get", []byte(`{}`), secrets)
		require.Equal(t, http.StatusBadRequest, wBadStr.Code)
		var respBadStr numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wBadStr.Body.Bytes(), &respBadStr))
		assert.Equal(t, numan_error.CodeInvalidPayload, respBadStr.Code)
		assert.Equal(t, "trace-prof-badstr-uid", respBadStr.TraceID)
		assertNoProfileSecretLeaks(t, logBuf.String(), wBadStr.Body.String(), secrets)
	})

	t.Run("400 validation and boundary errors emit debug log with trace_id and user_id", func(t *testing.T) {
		const callerID = int64(2003)
		router := buildProfileLoggingRouter(callerID, true, "trace-prof-val-400", "sess-prof-val", secrets)

		for _, tc := range []struct {
			name string
			body []byte
		}{
			{name: "malformed json", body: []byte(`{malformed`)},
			{name: "limit above max", body: []byte(`{"limit":99}`)},
			{name: "negative offset", body: []byte(`{"offset":-1}`)},
			{name: "negative target_id", body: []byte(`{"target_id":-5}`)},
		} {
			logBuf.Reset()
			w := performProfileRequest(router, "/profile/get", tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "case=%s body=%s", tc.name, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-prof-val-400", resp.TraceID)
			assertNoProfileSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)

			entries := parseProfileJSONLogEntries(t, logBuf.String())
			var sawDebug bool
			for _, e := range entries {
				if e["message"] == "http_client_error_response" {
					sawDebug = true
					assert.Equal(t, "debug", e["level"])
					assert.Equal(t, "trace-prof-val-400", e[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(callerID), e[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeInvalidPayload, e[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusBadRequest), e[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawDebug, "expected http_client_error_response debug log for %s", tc.name)
		}

		// Non-positive callerID (0) -> 400 INVALID_PAYLOAD
		logBuf.Reset()
		rZero := buildProfileLoggingRouter(int64(0), true, "trace-prof-zero-uid", "sess-prof-zero", secrets)
		wZero := performProfileRequest(rZero, "/profile/get", []byte(`{}`), secrets)
		require.Equal(t, http.StatusBadRequest, wZero.Code)
		var respZero numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wZero.Body.Bytes(), &respZero))
		assert.Equal(t, numan_error.CodeInvalidPayload, respZero.Code)
		assert.Equal(t, "trace-prof-zero-uid", respZero.TraceID)
		assertNoProfileSecretLeaks(t, logBuf.String(), wZero.Body.String(), secrets)
	})

	t.Run("403 private profile emits warn security log without secret leaks", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		ctx := context.Background()
		nowMs := domain.NowMillis()
		const (
			callerID      = int64(2004)
			privateTarget = int64(2005)
		)

		require.NoError(t, object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{
			ID:     privateTarget,
			UserID: privateTarget,
			Privacy: user_settings_models.PrivacySettings{
				ProfileVisibility: variables.ProfileVisibilityFriends,
			},
			CreatedAt: nowMs,
			UpdatedAt: nowMs,
		}))

		logBuf.Reset()
		router := buildProfileLoggingRouter(callerID, true, "trace-prof-403", "sess-prof-403", secrets)
		w := performProfileRequest(router, "/profile/get", []byte(`{"target_id":2005}`), secrets)
		require.Equal(t, http.StatusForbidden, w.Code, "body=%s", w.Body.String())

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeForbidden, resp.Code)
		assert.Equal(t, "trace-prof-403", resp.TraceID)
		assertNoProfileSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)

		entries := parseProfileJSONLogEntries(t, logBuf.String())
		var sawSecurityWarn, sawAccessWarn bool
		for _, e := range entries {
			if e["message"] == "http_security_error_response" {
				sawSecurityWarn = true
				assert.Equal(t, "warn", e["level"])
				assert.Equal(t, "trace-prof-403", e[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), e[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeForbidden, e[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusForbidden), e[numan_log.LogKeyHTTPStatus])
			}
			if e["message"] == "http_request_completed" {
				sawAccessWarn = true
				assert.Equal(t, "warn", e["level"])
				assert.Equal(t, float64(http.StatusForbidden), e[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawSecurityWarn, "expected http_security_error_response warn log on 403")
		assert.True(t, sawAccessWarn, "expected http_request_completed warn log on 403")
	})

	t.Run("404 blocked shadow-ban and missing user emit structured logs without secret leaks", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		ctx := context.Background()
		nowMs := domain.NowMillis()
		const (
			callerID      = int64(2006)
			blockerTarget = int64(2007)
		)

		// 1. Target blocked caller -> shadow-ban 404 RESOURCE_NOT_FOUND
		require.NoError(t, cache_service.UpdateRelationState(ctx, callerID, blockerTarget, variables.RelationStateBlocked, nowMs))

		logBuf.Reset()
		router := buildProfileLoggingRouter(callerID, true, "trace-prof-404-block", "sess-prof-404", secrets)
		wBlocked := performProfileRequest(router, "/profile/get", []byte(`{"target_id":2007}`), secrets)
		require.Equal(t, http.StatusNotFound, wBlocked.Code)

		var respBlocked numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wBlocked.Body.Bytes(), &respBlocked))
		assert.Equal(t, numan_error.CodeNotFound, respBlocked.Code)
		assert.Equal(t, "trace-prof-404-block", respBlocked.TraceID)
		assertNoProfileSecretLeaks(t, logBuf.String(), wBlocked.Body.String(), secrets)

		// 2. User does not exist in L2/L3 -> 404 RESOURCE_NOT_FOUND
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(profileUserRowColumns, nil), nil
		}, nil)

		logBuf.Reset()
		rMissing := buildProfileLoggingRouter(callerID, true, "trace-prof-404-missing", "sess-prof-404-m", secrets)
		wMissing := performProfileRequest(rMissing, "/profile/get", []byte(`{"target_id":99999}`), secrets)
		require.Equal(t, http.StatusNotFound, wMissing.Code)

		var respMissing numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(wMissing.Body.Bytes(), &respMissing))
		assert.Equal(t, numan_error.CodeNotFound, respMissing.Code)
		assert.Equal(t, "trace-prof-404-missing", respMissing.TraceID)
		assertNoProfileSecretLeaks(t, logBuf.String(), wMissing.Body.String(), secrets)

		entries := parseProfileJSONLogEntries(t, logBuf.String())
		var sawClientErr bool
		for _, e := range entries {
			if e["message"] == "http_client_error_response" {
				sawClientErr = true
				assert.Equal(t, "debug", e["level"])
				assert.Equal(t, "trace-prof-404-missing", e[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), e[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeNotFound, e[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusNotFound), e[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawClientErr, "expected http_client_error_response debug log on 404")
	})

	t.Run("500 downstream database failure emits error log with trace_id and user_id without leaks", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		origDB := infradb.PostgresDB
		origReadDB := infradb.PostgresReadDB
		infradb.PostgresDB = nil
		infradb.PostgresReadDB = nil
		t.Cleanup(func() {
			infradb.PostgresDB = origDB
			infradb.PostgresReadDB = origReadDB
		})

		const callerID = int64(2008)
		logBuf.Reset()
		router := buildProfileLoggingRouter(callerID, true, "trace-prof-db-500", "sess-prof-500", secrets)
		w := performProfileRequest(router, "/profile/get", []byte(`{"target_id":2009}`), secrets)
		require.Equal(t, http.StatusInternalServerError, w.Code, "body=%s", w.Body.String())

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeDatabaseError, resp.Code)
		assert.Equal(t, "trace-prof-db-500", resp.TraceID)
		assert.NotEmpty(t, resp.Error)

		logs := logBuf.String()
		assertNoProfileSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseProfileJSONLogEntries(t, logs)
		var sawErrorLog, sawAccessErrorLog, sawSettingsWarnLog bool
		for _, e := range entries {
			if e["message"] == "http_error_response" {
				sawErrorLog = true
				assert.Equal(t, "error", e["level"])
				assert.Equal(t, "trace-prof-db-500", e[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), e[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeDatabaseError, e[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusInternalServerError), e[numan_log.LogKeyHTTPStatus])
			}
			if e["message"] == "http_request_completed" {
				sawAccessErrorLog = true
				assert.Equal(t, "error", e["level"])
				assert.Equal(t, float64(http.StatusInternalServerError), e[numan_log.LogKeyHTTPStatus])
			}
			if e["message"] == "profile_privacy_settings_load_failed" {
				sawSettingsWarnLog = true
				assert.Equal(t, "warn", e["level"])
				assert.Equal(t, "trace-prof-db-500", e[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), e[numan_log.LogKeyUserID])
				assert.Equal(t, float64(2009), e[numan_log.LogKeyTargetUserID])
			}
		}
		assert.True(t, sawErrorLog, "expected http_error_response error log")
		assert.True(t, sawAccessErrorLog, "expected http_request_completed error log")
		assert.True(t, sawSettingsWarnLog, "expected profile_privacy_settings_load_failed warn log")
	})

	t.Run("500 with Redis unavailable and Postgres unavailable logs cleanly without leaks", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		restoreRedis := test.DisableTestRedis(t)
		defer restoreRedis()

		origDB := infradb.PostgresDB
		origReadDB := infradb.PostgresReadDB
		infradb.PostgresDB = nil
		infradb.PostgresReadDB = nil
		t.Cleanup(func() {
			infradb.PostgresDB = origDB
			infradb.PostgresReadDB = origReadDB
		})

		const callerID = int64(2010)
		logBuf.Reset()
		router := buildProfileLoggingRouter(callerID, true, "trace-prof-redis-down", "sess-prof-redis-down", secrets)
		w := performProfileRequest(router, "/profile/get", []byte(`{}`), secrets)
		require.Equal(t, http.StatusInternalServerError, w.Code)

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeDatabaseError, resp.Code)
		assert.Equal(t, "trace-prof-redis-down", resp.TraceID)

		logs := logBuf.String()
		assertNoProfileSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseProfileJSONLogEntries(t, logs)
		var sawErrorLog bool
		for _, e := range entries {
			if e["message"] == "http_error_response" {
				sawErrorLog = true
				assert.Equal(t, "error", e["level"])
				assert.Equal(t, "trace-prof-redis-down", e[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(callerID), e[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeDatabaseError, e[numan_log.LogKeyErrorCode])
			}
		}
		assert.True(t, sawErrorLog, "expected http_error_response error log")
	})
}
