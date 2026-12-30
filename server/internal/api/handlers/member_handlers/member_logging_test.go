package member_handlers_test

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/member_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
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

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncLogBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

type memberTestSecrets struct {
	JWT        string
	HMACSig    string
	HMACSecret string
	DeviceID   string
	Password   string
	TOTP       string
	DBInternal string
}

func defaultMemberTestSecrets() memberTestSecrets {
	return memberTestSecrets{
		JWT:        "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.SENTINEL_MEMBER_JWT_PAYLOAD.sentinel_sig",
		HMACSig:    "deadbeefcafebabe_SENTINEL_MEMBER_HMAC_SIG_998877",
		HMACSecret: "SENTINEL_MEMBER_HMAC_SHARED_SECRET_123456",
		DeviceID:   "SENTINEL_MEMBER_FIREBASE_DEVICE_ID_XYZ",
		Password:   "SENTINEL_MEMBER_PASSWORD_HASH_BCRYPT",
		TOTP:       "SENTINEL_MEMBER_TOTP_BASE32_SECRET",
		DBInternal: "pq: password=SENTINEL_MEMBER_DB_PASS host=10.0.0.99",
	}
}

func captureMemberTestLogger(t *testing.T) *syncLogBuffer {
	t.Helper()
	buf := &syncLogBuffer{}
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

func buildMemberLoggingRouter(callerIDVal any, hasUser bool, traceID string, secrets memberTestSecrets) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(middleware.AccessLogMiddleware())
	r.Use(func(c *gin.Context) {
		if traceID != "" {
			c.Set(numan_log.LogKeyTraceID, traceID)
			c.Request = c.Request.WithContext(numan_log.WithTraceID(c.Request.Context(), traceID))
		}
		if hasUser {
			c.Set("userID", callerIDVal)
			if id, ok := callerIDVal.(int64); ok && id > 0 {
				c.Request = c.Request.WithContext(numan_log.WithUserID(c.Request.Context(), id))
			}
		}
		c.Set("firebaseInstallationID", secrets.DeviceID)
		c.Set("hmac_secret", secrets.HMACSecret)
		c.Next()
	})

	r.POST("/conversation/members/get", member_handlers.GetConversationMembersHandler)
	r.POST("/conversation/community/members/requests/get", member_handlers.GetCommunityRequestsHandler)
	r.POST("/conversation/community/members/requests/accept", member_handlers.AcceptCommunityRequestHandler)
	r.POST("/conversation/community/members/requests/refusal", member_handlers.RefuseCommunityRequestHandler)
	r.PATCH("/conversation/settings", member_handlers.UpdateMemberSettingsHandler)
	r.POST("/conversations/members/mute", member_handlers.MuteMemberHandler)
	r.POST("/conversations/members/muted", member_handlers.GetMutedMembersHandler)
	r.DELETE("/group/user/ban/set", member_handlers.BanMemberHandler)
	r.POST("/group/user/ban/get", member_handlers.GetBannedMembersHandler)
	r.POST("/group/user/ban/delete", member_handlers.UnbanMembersHandler)
	r.POST("/group/promote/set", member_handlers.PromoteMemberHandler)
	r.DELETE("/group/promote/delete", member_handlers.DemoteMemberHandler)

	return r
}

func performMemberLoggingRequest(r *gin.Engine, method, path string, body []byte, secrets memberTestSecrets) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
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

func assertMemberNoSecretLeaks(t *testing.T, logs string, respBody string, secrets memberTestSecrets) {
	t.Helper()
	for _, secret := range []string{
		secrets.JWT,
		secrets.HMACSig,
		secrets.HMACSecret,
		secrets.DeviceID,
		secrets.Password,
		secrets.TOTP,
	} {
		assert.NotContains(t, logs, secret, "structured logs must never leak secret %q", secret)
		assert.NotContains(t, respBody, secret, "HTTP response must never leak secret %q", secret)
	}
	for _, dbLeak := range []string{
		secrets.DBInternal,
		"SENTINEL_MEMBER_DB_PASS",
		"10.0.0.99",
		"pq:",
		"strconv.ParseInt",
		"invalid character",
		"clé 'userID' introuvable",
		"struct {}",
	} {
		assert.NotContains(t, respBody, dbLeak, "HTTP response must never leak internal detail %q", dbLeak)
	}
}

func parseMemberLogEntries(t *testing.T, logs string) []map[string]any {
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

func TestMemberHandlers_NominalPaths_StructuredLoggingAndZeroSecretLeaks(t *testing.T) {
	srv := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"id"}, nil), nil
	}, nil)
	logBuf := captureMemberTestLogger(t)
	secrets := defaultMemberTestSecrets()

	// Seed 12 independent conversations so every route runs cleanly in nominal conditions.
	seedMemberConvL1(t, 8101, 1001, 1002, variables.MemberRolePending) // AcceptCommunityRequest
	seedMemberConvL1(t, 8102, 1001, 1002, variables.MemberRoleNormal)  // BanMember
	seedMemberConvL1(t, 8103, 1001, 1002, variables.MemberRoleAdmin)   // DemoteMember
	seedMemberConvL1(t, 8104, 1001, 1002, variables.MemberRoleBanned)  // GetBannedMembers
	seedMemberConvL1(t, 8105, 1001, 1002, variables.MemberRolePending) // GetCommunityRequests
	seedMemberConvL1(t, 8106, 1001, 1002, variables.MemberRoleNormal)  // GetConversationMembers
	seedMemberConvL1(t, 8107, 1001, 1002, variables.MemberRoleNormal)  // GetMutedMembers
	seedMemberConvL1(t, 8108, 1001, 1002, variables.MemberRoleNormal)  // MuteMember
	seedMemberConvL1(t, 8109, 1001, 1002, variables.MemberRoleNormal)  // PromoteMember
	seedMemberConvL1(t, 8110, 1001, 1002, variables.MemberRolePending) // RefuseCommunityRequest
	seedMemberConvL1(t, 8111, 1001, 1002, variables.MemberRoleBanned)  // UnbanMembers
	seedMemberConvL1(t, 8112, 1001, 1002, variables.MemberRoleNormal)  // UpdateMemberSettings

	futureMute := domain.NowMillis() + int64(time.Hour/time.Millisecond)
	muteBody, _ := json.Marshal(member_models.MuteMemberInput{
		ConversationID:  8108,
		TargetUserID:    1002,
		RestrictedUntil: futureMute,
	})

	routes := []struct {
		name         string
		method       string
		path         string
		callerID     int64
		body         []byte
		writeBehind  bool
		expectedConv int64
	}{
		{
			name:         "GetConversationMembersHandler",
			method:       http.MethodPost,
			path:         "/conversation/members/get",
			callerID:     1001,
			body:         []byte(`{"conversation_id":8106,"limit":20,"offset":0}`),
			expectedConv: 8106,
		},
		{
			name:         "GetCommunityRequestsHandler",
			method:       http.MethodPost,
			path:         "/conversation/community/members/requests/get",
			callerID:     1001,
			body:         []byte(`{"conversation_id":8105,"limit":20,"offset":0}`),
			expectedConv: 8105,
		},
		{
			name:         "AcceptCommunityRequestHandler",
			method:       http.MethodPost,
			path:         "/conversation/community/members/requests/accept",
			callerID:     1001,
			body:         []byte(`{"conversation_id":8101,"target_user_id":1002}`),
			writeBehind:  true,
			expectedConv: 8101,
		},
		{
			name:         "RefuseCommunityRequestHandler",
			method:       http.MethodPost,
			path:         "/conversation/community/members/requests/refusal",
			callerID:     1001,
			body:         []byte(`{"conversation_id":8110,"target_user_id":1002}`),
			writeBehind:  true,
			expectedConv: 8110,
		},
		{
			name:         "UpdateMemberSettingsHandler",
			method:       http.MethodPatch,
			path:         "/conversation/settings",
			callerID:     1002,
			body:         []byte(`{"conversation_id":8112,"is_muted":1,"media_auto_download":true}`),
			writeBehind:  true,
			expectedConv: 8112,
		},
		{
			name:         "MuteMemberHandler",
			method:       http.MethodPost,
			path:         "/conversations/members/mute",
			callerID:     1001,
			body:         muteBody,
			writeBehind:  true,
			expectedConv: 8108,
		},
		{
			name:         "GetMutedMembersHandler",
			method:       http.MethodPost,
			path:         "/conversations/members/muted",
			callerID:     1001,
			body:         []byte(`{"conversation_id":8107,"limit":20,"offset":0}`),
			expectedConv: 8107,
		},
		{
			name:         "BanMemberHandler",
			method:       http.MethodDelete,
			path:         "/group/user/ban/set",
			callerID:     1001,
			body:         []byte(`{"conversation_id":8102,"target_user_id":1002}`),
			writeBehind:  true,
			expectedConv: 8102,
		},
		{
			name:         "GetBannedMembersHandler",
			method:       http.MethodPost,
			path:         "/group/user/ban/get",
			callerID:     1001,
			body:         []byte(`{"conversation_id":8104,"limit":20,"offset":0}`),
			expectedConv: 8104,
		},
		{
			name:         "UnbanMembersHandler",
			method:       http.MethodPost,
			path:         "/group/user/ban/delete",
			callerID:     1001,
			body:         []byte(`{"conversation_id":8111,"target_user_ids":[1002]}`),
			writeBehind:  true,
			expectedConv: 8111,
		},
		{
			name:         "PromoteMemberHandler",
			method:       http.MethodPost,
			path:         "/group/promote/set",
			callerID:     1001,
			body:         []byte(`{"conversation_id":8109,"target_user_id":1002}`),
			writeBehind:  true,
			expectedConv: 8109,
		},
		{
			name:         "DemoteMemberHandler",
			method:       http.MethodDelete,
			path:         "/group/promote/delete",
			callerID:     1001,
			body:         []byte(`{"conversation_id":8103,"target_user_id":1002}`),
			writeBehind:  true,
			expectedConv: 8103,
		},
	}

	for _, tc := range routes {
		t.Run(tc.name+"_200", func(t *testing.T) {
			logBuf.Reset()
			traceID := "trace-member-ok-" + tc.name
			r := buildMemberLoggingRouter(tc.callerID, true, traceID, secrets)

			beforeCount := len(test.ReadWriteBehindEvents(t, srv))
			w := performMemberLoggingRequest(r, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

			logs := logBuf.String()
			assertMemberNoSecretLeaks(t, logs, w.Body.String(), secrets)

			entries := parseMemberLogEntries(t, logs)
			var sawAccessLog bool
			for _, entry := range entries {
				if entry["message"] == "http_request_completed" {
					sawAccessLog = true
					assert.Equal(t, "info", entry["level"])
					assert.Equal(t, traceID, entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(tc.callerID), entry[numan_log.LogKeyUserID])
					assert.Equal(t, tc.method, entry[numan_log.LogKeyMethod])
					assert.Equal(t, tc.path, entry[numan_log.LogKeyRoute])
					assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawAccessLog, "expected http_request_completed info log for %s", tc.path)

			if tc.writeBehind {
				events := test.ReadWriteBehindEvents(t, srv)
				require.Greater(t, len(events), beforeCount, "expected write-behind event enqueued for %s", tc.name)
				var sawMemberUpd bool
				for _, evt := range events[beforeCount:] {
					if evt.Type == redis.EntityMembers && evt.Action == redis.ActionUpdate {
						sawMemberUpd = true
						break
					}
				}
				assert.True(t, sawMemberUpd, "expected EntityMembers ActionUpdate write-behind event for %s", tc.name)
			}
		})
	}
}

func TestMemberHandlers_ErrorPaths_StructuredLoggingAndZeroSecretLeaks(t *testing.T) {
	srv := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	logBuf := captureMemberTestLogger(t)
	secrets := defaultMemberTestSecrets()

	allRoutes := []struct {
		name           string
		method         string
		path           string
		validBody      []byte
		invalidValBody []byte
	}{
		{"GetConversationMembersHandler", http.MethodPost, "/conversation/members/get", []byte(`{"conversation_id":8201,"limit":10,"offset":0}`), []byte(`{"conversation_id":0}`)},
		{"GetCommunityRequestsHandler", http.MethodPost, "/conversation/community/members/requests/get", []byte(`{"conversation_id":8201,"limit":10,"offset":0}`), []byte(`{"conversation_id":-1}`)},
		{"AcceptCommunityRequestHandler", http.MethodPost, "/conversation/community/members/requests/accept", []byte(`{"conversation_id":8201,"target_user_id":1002}`), []byte(`{"conversation_id":8201,"target_user_id":0}`)},
		{"RefuseCommunityRequestHandler", http.MethodPost, "/conversation/community/members/requests/refusal", []byte(`{"conversation_id":8201,"target_user_id":1002}`), []byte(`{"conversation_id":0,"target_user_id":1002}`)},
		{"UpdateMemberSettingsHandler", http.MethodPatch, "/conversation/settings", []byte(`{"conversation_id":8201,"is_muted":1}`), []byte(`{"conversation_id":8201,"is_muted":9}`)},
		{"MuteMemberHandler", http.MethodPost, "/conversations/members/mute", []byte(`{"conversation_id":8201,"target_user_id":1002,"restricted_until":0}`), []byte(`{"conversation_id":8201,"target_user_id":1002,"restricted_until":-1}`)},
		{"GetMutedMembersHandler", http.MethodPost, "/conversations/members/muted", []byte(`{"conversation_id":8201,"limit":10,"offset":0}`), []byte(`{"conversation_id":8201,"limit":-5}`)},
		{"BanMemberHandler", http.MethodDelete, "/group/user/ban/set", []byte(`{"conversation_id":8201,"target_user_id":1002}`), []byte(`{"conversation_id":8201,"target_user_id":-1}`)},
		{"GetBannedMembersHandler", http.MethodPost, "/group/user/ban/get", []byte(`{"conversation_id":8201,"limit":10,"offset":0}`), []byte(`{"conversation_id":8201,"offset":-1}`)},
		{"UnbanMembersHandler", http.MethodPost, "/group/user/ban/delete", []byte(`{"conversation_id":8201,"target_user_ids":[1002]}`), []byte(`{"conversation_id":8201,"target_user_ids":[]}`)},
		{"PromoteMemberHandler", http.MethodPost, "/group/promote/set", []byte(`{"conversation_id":8201,"target_user_id":1002}`), []byte(`{"conversation_id":0,"target_user_id":1002}`)},
		{"DemoteMemberHandler", http.MethodDelete, "/group/promote/delete", []byte(`{"conversation_id":8201,"target_user_id":1002}`), []byte(`{"conversation_id":8201,"target_user_id":0}`)},
	}

	t.Run("401_missing_and_corrupt_userID_all_routes", func(t *testing.T) {
		for _, tc := range allRoutes {
			// Missing userID
			logBuf.Reset()
			rMissing := buildMemberLoggingRouter(nil, false, "trace-m-401-missing", secrets)
			w := performMemberLoggingRequest(rMissing, tc.method, tc.path, tc.validBody, secrets)
			require.Equal(t, http.StatusUnauthorized, w.Code, "route=%s", tc.path)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeUserIsNotIdentified, resp.Code)
			assert.Equal(t, "trace-m-401-missing", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertMemberNoSecretLeaks(t, logs, w.Body.String(), secrets)
			entries := parseMemberLogEntries(t, logs)
			var sawSecErr bool
			for _, e := range entries {
				if e["message"] == "http_security_error_response" {
					sawSecErr = true
					assert.Equal(t, "warn", e["level"])
					assert.Equal(t, "trace-m-401-missing", e[numan_log.LogKeyTraceID])
					assert.Equal(t, numan_error.CodeUserIsNotIdentified, e[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusUnauthorized), e[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawSecErr, "expected http_security_error_response for %s", tc.path)

			// Corrupt userID type
			logBuf.Reset()
			rCorrupt := buildMemberLoggingRouter(struct{}{}, true, "trace-m-401-corrupt", secrets)
			w2 := performMemberLoggingRequest(rCorrupt, tc.method, tc.path, tc.validBody, secrets)
			require.Equal(t, http.StatusUnauthorized, w2.Code, "route=%s", tc.path)
			var resp2 numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w2.Body.Bytes(), &resp2))
			assert.Equal(t, numan_error.CodeUnauthorized, resp2.Code)
			assert.Equal(t, "trace-m-401-corrupt", resp2.TraceID)
			assertMemberNoSecretLeaks(t, logBuf.String(), w2.Body.String(), secrets)
		}
	})

	t.Run("400_malformed_json_invalid_userID_and_validation_boundaries_all_routes", func(t *testing.T) {
		for _, tc := range allRoutes {
			// Malformed JSON
			logBuf.Reset()
			r := buildMemberLoggingRouter(int64(1001), true, "trace-m-400-json", secrets)
			w := performMemberLoggingRequest(r, tc.method, tc.path, []byte(`{malformed`), secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "route=%s", tc.path)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-m-400-json", resp.TraceID)
			assertMemberNoSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)

			entries := parseMemberLogEntries(t, logBuf.String())
			var sawClientErr bool
			for _, e := range entries {
				if e["message"] == "http_client_error_response" {
					sawClientErr = true
					assert.Equal(t, "debug", e["level"])
					assert.Equal(t, float64(1001), e[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeInvalidPayload, e[numan_log.LogKeyErrorCode])
				}
			}
			assert.True(t, sawClientErr, "expected http_client_error_response debug log for %s", tc.path)

			// Validation boundary
			logBuf.Reset()
			wVal := performMemberLoggingRequest(r, tc.method, tc.path, tc.invalidValBody, secrets)
			require.Equal(t, http.StatusBadRequest, wVal.Code, "route=%s body=%s", tc.path, string(tc.invalidValBody))
			var respVal numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wVal.Body.Bytes(), &respVal))
			assert.Equal(t, numan_error.CodeInvalidPayload, respVal.Code)
			assert.Equal(t, "trace-m-400-json", respVal.TraceID)
			assertMemberNoSecretLeaks(t, logBuf.String(), wVal.Body.String(), secrets)

			// Invalid string userID
			logBuf.Reset()
			rBadUID := buildMemberLoggingRouter("not-a-number", true, "trace-m-400-uid", secrets)
			wUID := performMemberLoggingRequest(rBadUID, tc.method, tc.path, tc.validBody, secrets)
			require.Equal(t, http.StatusBadRequest, wUID.Code, "route=%s", tc.path)
			assertMemberNoSecretLeaks(t, logBuf.String(), wUID.Body.String(), secrets)
		}
	})

	t.Run("400_business_state_errors", func(t *testing.T) {
		seedMemberConvL1(t, 8210, 1001, 1002, variables.MemberRoleNormal)
		seedMemberConvL1(t, 8211, 1001, 1002, variables.MemberRoleBanned)

		cases := []struct {
			method string
			path   string
			body   []byte
		}{
			{http.MethodPost, "/conversation/community/members/requests/accept", []byte(`{"conversation_id":8210,"target_user_id":1002}`)},
			{http.MethodPost, "/conversation/community/members/requests/refusal", []byte(`{"conversation_id":8210,"target_user_id":1002}`)},
			{http.MethodDelete, "/group/user/ban/set", []byte(`{"conversation_id":8211,"target_user_id":1002}`)},
			{http.MethodPost, "/group/promote/set", []byte(`{"conversation_id":8211,"target_user_id":1002}`)},
			{http.MethodDelete, "/group/promote/delete", []byte(`{"conversation_id":8211,"target_user_id":1002}`)},
		}
		for _, tc := range cases {
			logBuf.Reset()
			r := buildMemberLoggingRouter(int64(1001), true, "trace-m-400-biz", secrets)
			w := performMemberLoggingRequest(r, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "path=%s body=%s", tc.path, w.Body.String())
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-m-400-biz", resp.TraceID)
			assertMemberNoSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
		}
	})

	t.Run("403_forbidden_banned_member_insufficient_role_hierarchy_and_write_permission", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)
		seedMemberConvL1(t, 8220, 1001, 1002, variables.MemberRoleNormal)
		seedMemberConvL1(t, 8221, 1001, 1003, variables.MemberRoleAdmin)
		now := domain.NowMillis()
		require.NoError(t, object_cache_service.SetMemberInObjectCache(context.Background(), member_models.MemberPayload{
			ID: 82209, ConversationID: 8220, UserID: 9998, Role: variables.MemberRoleBanned,
			Settings: member_models.DefaultMemberSettings(variables.ConversationTypeCommunityPub),
			JoinedAt: now, CreatedAt: now, UpdatedAt: now,
		}))

		// 1. Banned caller (role < MemberRoleNormal) across all 12 routes -> 403
		for _, tc := range allRoutes {
			body := strings.ReplaceAll(string(tc.validBody), "8201", "8220")
			logBuf.Reset()
			rBanned := buildMemberLoggingRouter(int64(9998), true, "trace-m-403-banned", secrets)
			w := performMemberLoggingRequest(rBanned, tc.method, tc.path, []byte(body), secrets)
			require.Equal(t, http.StatusForbidden, w.Code, "route=%s body=%s", tc.path, w.Body.String())
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeForbidden, resp.Code)
			assert.Equal(t, "trace-m-403-banned", resp.TraceID)

			logs := logBuf.String()
			assertMemberNoSecretLeaks(t, logs, w.Body.String(), secrets)
			entries := parseMemberLogEntries(t, logs)
			var sawWarn bool
			for _, e := range entries {
				if e["message"] == "http_security_error_response" {
					sawWarn = true
					assert.Equal(t, "warn", e["level"])
					assert.Equal(t, float64(9998), e[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeForbidden, e[numan_log.LogKeyErrorCode])
				}
			}
			assert.True(t, sawWarn, "expected warn log for 403 on %s", tc.path)
		}

		// 2. Normal member calling admin/owner routes -> 403
		normalCases := []struct {
			method string
			path   string
			body   []byte
		}{
			{http.MethodPost, "/conversation/community/members/requests/get", []byte(`{"conversation_id":8220,"limit":10,"offset":0}`)},
			{http.MethodPost, "/conversation/community/members/requests/accept", []byte(`{"conversation_id":8220,"target_user_id":1001}`)},
			{http.MethodPost, "/conversation/community/members/requests/refusal", []byte(`{"conversation_id":8220,"target_user_id":1001}`)},
			{http.MethodPost, "/conversations/members/mute", []byte(`{"conversation_id":8220,"target_user_id":1001,"restricted_until":0}`)},
			{http.MethodPost, "/conversations/members/muted", []byte(`{"conversation_id":8220,"limit":10,"offset":0}`)},
			{http.MethodDelete, "/group/user/ban/set", []byte(`{"conversation_id":8220,"target_user_id":1001}`)},
			{http.MethodPost, "/group/user/ban/get", []byte(`{"conversation_id":8220,"limit":10,"offset":0}`)},
			{http.MethodPost, "/group/user/ban/delete", []byte(`{"conversation_id":8220,"target_user_ids":[1001]}`)},
			{http.MethodPost, "/group/promote/set", []byte(`{"conversation_id":8220,"target_user_id":1001}`)},
			{http.MethodDelete, "/group/promote/delete", []byte(`{"conversation_id":8220,"target_user_id":1001}`)},
		}
		for _, tc := range normalCases {
			logBuf.Reset()
			rNormal := buildMemberLoggingRouter(int64(1002), true, "trace-m-403-role", secrets)
			w := performMemberLoggingRequest(rNormal, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusForbidden, w.Code, "path=%s", tc.path)
			assertMemberNoSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
		}

		// 3. Admin calling owner-only routes or targeting equal/higher rank -> 403
		adminCases := []struct {
			method string
			path   string
			body   []byte
		}{
			{http.MethodPost, "/group/promote/set", []byte(`{"conversation_id":8221,"target_user_id":1001}`)},
			{http.MethodDelete, "/group/promote/delete", []byte(`{"conversation_id":8221,"target_user_id":1001}`)},
			{http.MethodDelete, "/group/user/ban/set", []byte(`{"conversation_id":8221,"target_user_id":1001}`)},
			{http.MethodPost, "/conversations/members/mute", []byte(`{"conversation_id":8221,"target_user_id":1001,"restricted_until":0}`)},
		}
		for _, tc := range adminCases {
			logBuf.Reset()
			rAdmin := buildMemberLoggingRouter(int64(1003), true, "trace-m-403-hier", secrets)
			w := performMemberLoggingRequest(rAdmin, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusForbidden, w.Code, "path=%s", tc.path)
			assertMemberNoSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
		}

		// 4. MuteMember on admins-only write group (WritePermission == 1) -> 403
		seedMemberConvL1(t, 8222, 1001, 1002, variables.MemberRoleNormal)
		require.NoError(t, object_cache_service.SetConversationInObjectCache(context.Background(), conversation_models.ConversationPayload{
			ID: 8222, Type: variables.ConversationTypeCommunityPub, Title: "Admins Only",
			State: variables.ConversationStateActive, Lang: "fr",
			Settings:  conversation_models.ConversationSettings{WritePermission: 1},
			CreatedAt: now, UpdatedAt: now,
		}))
		logBuf.Reset()
		rOwner := buildMemberLoggingRouter(int64(1001), true, "trace-m-403-writeperm", secrets)
		wWritePerm := performMemberLoggingRequest(rOwner, http.MethodPost, "/conversations/members/mute", []byte(`{"conversation_id":8222,"target_user_id":1002,"restricted_until":0}`), secrets)
		require.Equal(t, http.StatusForbidden, wWritePerm.Code, "body=%s", wWritePerm.Body.String())
		assertMemberNoSecretLeaks(t, logBuf.String(), wWritePerm.Body.String(), secrets)
	})

	t.Run("404_not_found_non_member_missing_candidate_and_missing_conversation", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)
		seedMemberConvL1(t, 8230, 1001, 1002, variables.MemberRoleNormal)
		// Remove conversation 8230 from L1 object cache while keeping members in L1 so GetConversationMembers & MuteMember hit missing conversation 404.
		srv.DeleteKey(redis.Conversations.KeyInt64(8230))

		// Non-existent caller (userID 9999) across all 12 routes -> 404
		for _, tc := range allRoutes {
			logBuf.Reset()
			rNonMember := buildMemberLoggingRouter(int64(9999), true, "trace-m-404", secrets)
			w := performMemberLoggingRequest(rNonMember, tc.method, tc.path, tc.validBody, secrets)
			require.Equal(t, http.StatusNotFound, w.Code, "route=%s body=%s", tc.path, w.Body.String())
			assertMemberNoSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
		}

		notFoundCases := []struct {
			method string
			path   string
			body   []byte
		}{
			{http.MethodPost, "/conversation/community/members/requests/accept", []byte(`{"conversation_id":8230,"target_user_id":99999}`)},
			{http.MethodPost, "/conversation/community/members/requests/refusal", []byte(`{"conversation_id":8230,"target_user_id":99999}`)},
			{http.MethodPost, "/conversation/members/get", []byte(`{"conversation_id":8230,"limit":10,"offset":0}`)},
			{http.MethodPost, "/conversations/members/mute", []byte(`{"conversation_id":8230,"target_user_id":1002,"restricted_until":0}`)},
		}
		for _, tc := range notFoundCases {
			logBuf.Reset()
			r := buildMemberLoggingRouter(int64(1001), true, "trace-m-404", secrets)
			w := performMemberLoggingRequest(r, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusNotFound, w.Code, "path=%s body=%s", tc.path, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeNotFound, resp.Code)
			assert.Equal(t, "trace-m-404", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertMemberNoSecretLeaks(t, logs, w.Body.String(), secrets)
			entries := parseMemberLogEntries(t, logs)
			var sawNotFoundLog bool
			for _, e := range entries {
				if e["message"] == "http_client_error_response" {
					sawNotFoundLog = true
					assert.Equal(t, "debug", e["level"])
					assert.Equal(t, numan_error.CodeNotFound, e[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusNotFound), e[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawNotFoundLog, "expected http_client_error_response log for 404 on %s", tc.path)
		}
	})

	t.Run("500_postgres_error_sanitized_no_dsn_or_secret_leak", func(t *testing.T) {
		seedMemberConvL1(t, 8240, 1001, 1002, variables.MemberRoleNormal)
		// Force GetConversationMembers to hit Postgres for participant IDs by clearing ConvParticipants set in L1.
		srv.DeleteKey(redis.ConvParticipants.KeyInt64(8240))

		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New(secrets.DBInternal)
		}, nil)

		dbFailCases := []struct {
			method string
			path   string
			body   []byte
		}{
			{http.MethodPost, "/group/user/ban/get", []byte(`{"conversation_id":8240,"limit":10,"offset":0}`)},
			{http.MethodPost, "/conversations/members/muted", []byte(`{"conversation_id":8240,"limit":10,"offset":0}`)},
			{http.MethodPost, "/conversation/community/members/requests/get", []byte(`{"conversation_id":8240,"limit":10,"offset":0}`)},
			{http.MethodPost, "/conversation/members/get", []byte(`{"conversation_id":8240,"limit":10,"offset":0}`)},
		}

		for _, tc := range dbFailCases {
			logBuf.Reset()
			r := buildMemberLoggingRouter(int64(1001), true, "trace-m-500-db", secrets)
			w := performMemberLoggingRequest(r, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusInternalServerError, w.Code, "path=%s body=%s", tc.path, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeDatabaseError, resp.Code)
			assert.Equal(t, "trace-m-500-db", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertMemberNoSecretLeaks(t, logs, w.Body.String(), secrets)

			entries := parseMemberLogEntries(t, logs)
			var sawErrLog bool
			for _, e := range entries {
				if e["message"] == "http_error_response" {
					sawErrLog = true
					assert.Equal(t, "error", e["level"])
					assert.Equal(t, "trace-m-500-db", e[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(1001), e[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeDatabaseError, e[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusInternalServerError), e[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawErrLog, "expected http_error_response log for %s", tc.path)
		}
	})

	t.Run("500_redis_rpush_failure_on_write_behind_routes", func(t *testing.T) {
		seedMemberConvL1(t, 8251, 1001, 1002, variables.MemberRolePending) // Accept
		seedMemberConvL1(t, 8252, 1001, 1002, variables.MemberRoleNormal)  // Ban
		seedMemberConvL1(t, 8253, 1001, 1002, variables.MemberRoleAdmin)   // Demote
		seedMemberConvL1(t, 8254, 1001, 1002, variables.MemberRoleNormal)  // Mute
		seedMemberConvL1(t, 8255, 1001, 1002, variables.MemberRoleNormal)  // Promote
		seedMemberConvL1(t, 8256, 1001, 1002, variables.MemberRolePending) // Refuse
		seedMemberConvL1(t, 8257, 1001, 1002, variables.MemberRoleNormal)  // UpdateSettings
		seedMemberConvL1(t, 8258, 1001, 1002, variables.MemberRoleBanned)  // Unban (logs error without failing HTTP)

		srv.SetFailCmd("RPUSH", numan_error.New("sentinel_redis_rpush_internal_fail"))
		t.Cleanup(func() {
			srv.SetFailCmd("RPUSH", nil)
		})

		fail500Cases := []struct {
			method   string
			path     string
			callerID int64
			body     []byte
		}{
			{http.MethodPost, "/conversation/community/members/requests/accept", 1001, []byte(`{"conversation_id":8251,"target_user_id":1002}`)},
			{http.MethodDelete, "/group/user/ban/set", 1001, []byte(`{"conversation_id":8252,"target_user_id":1002}`)},
			{http.MethodDelete, "/group/promote/delete", 1001, []byte(`{"conversation_id":8253,"target_user_id":1002}`)},
			{http.MethodPost, "/conversations/members/mute", 1001, []byte(`{"conversation_id":8254,"target_user_id":1002,"restricted_until":0}`)},
			{http.MethodPost, "/group/promote/set", 1001, []byte(`{"conversation_id":8255,"target_user_id":1002}`)},
			{http.MethodPost, "/conversation/community/members/requests/refusal", 1001, []byte(`{"conversation_id":8256,"target_user_id":1002}`)},
			{http.MethodPatch, "/conversation/settings", 1002, []byte(`{"conversation_id":8257,"is_muted":1}`)},
		}

		for _, tc := range fail500Cases {
			logBuf.Reset()
			r := buildMemberLoggingRouter(tc.callerID, true, "trace-m-500-redis", secrets)
			w := performMemberLoggingRequest(r, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusInternalServerError, w.Code, "path=%s body=%s", tc.path, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInternalError, resp.Code)
			assert.Equal(t, "trace-m-500-redis", resp.TraceID)
			assert.NotContains(t, w.Body.String(), "sentinel_redis_rpush_internal_fail")
			assertMemberNoSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)

			entries := parseMemberLogEntries(t, logBuf.String())
			var sawErrLog bool
			for _, e := range entries {
				if e["message"] == "http_error_response" {
					sawErrLog = true
					assert.Equal(t, "error", e["level"])
					assert.Equal(t, "trace-m-500-redis", e[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(tc.callerID), e[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeInternalError, e[numan_log.LogKeyErrorCode])
				}
			}
			assert.True(t, sawErrLog, "expected http_error_response log for %s", tc.path)
		}

		// UnbanMembers logs member_unban_enqueue_failed at error level with trace_id & user_id
		logBuf.Reset()
		rUnban := buildMemberLoggingRouter(int64(1001), true, "trace-m-unban-redis-err", secrets)
		wUnban := performMemberLoggingRequest(rUnban, http.MethodPost, "/group/user/ban/delete", []byte(`{"conversation_id":8258,"target_user_ids":[1002]}`), secrets)
		require.Equal(t, http.StatusOK, wUnban.Code)
		assertMemberNoSecretLeaks(t, logBuf.String(), wUnban.Body.String(), secrets)
		entries := parseMemberLogEntries(t, logBuf.String())
		var sawUnbanErr bool
		for _, e := range entries {
			if e["message"] == "member_unban_enqueue_failed" {
				sawUnbanErr = true
				assert.Equal(t, "error", e["level"])
				assert.Equal(t, "trace-m-unban-redis-err", e[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(1001), e[numan_log.LogKeyUserID])
			}
		}
		assert.True(t, sawUnbanErr, "expected member_unban_enqueue_failed error log")
	})

	t.Run("500_redis_disabled_and_postgres_error_sanitized", func(t *testing.T) {
		restoreRedis := test.DisableTestRedis(t)
		defer restoreRedis()

		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New(secrets.DBInternal)
		}, nil)

		logBuf.Reset()
		r := buildMemberLoggingRouter(int64(1001), true, "trace-m-500-noredis", secrets)
		w := performMemberLoggingRequest(r, http.MethodPost, "/conversation/members/get", []byte(`{"conversation_id":8260,"limit":10,"offset":0}`), secrets)
		require.Equal(t, http.StatusInternalServerError, w.Code)

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeDatabaseError, resp.Code)
		assert.Equal(t, "trace-m-500-noredis", resp.TraceID)
		assertMemberNoSecretLeaks(t, logBuf.String(), w.Body.String(), secrets)
	})
}
