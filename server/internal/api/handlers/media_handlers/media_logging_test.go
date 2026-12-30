package media_handlers_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/media_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mediaTestSecrets struct {
	JWT                 string
	HMACSig             string
	XSecret             string
	DeviceID            string
	SigningKeyHMAC      string
	SigningKeyEd25519   string
	WatermarkHMACLegacy string
	DBInternal          string
}

func defaultMediaTestSecrets() mediaTestSecrets {
	seed := sha256.Sum256([]byte("sentinel-media-ed25519-signing-seed-do-not-log"))
	priv := ed25519.NewKeyFromSeed(seed[:])
	return mediaTestSecrets{
		JWT:                 "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.SENTINEL_MEDIA_JWT_PAYLOAD.sentinel_sig",
		HMACSig:             "deadbeefcafebabe_SENTINEL_MEDIA_HMAC_SIG_998877",
		XSecret:             "SENTINEL_MEDIA_X_SECRET_ratchet_do_not_log_123456",
		DeviceID:            "SENTINEL_MEDIA_FIREBASE_DEVICE_ID_xyz_987654",
		SigningKeyHMAC:      "SENTINEL_WM_CAPABILITY_HMAC_SIGNING_KEY_32BYTES!",
		SigningKeyEd25519:   base64.StdEncoding.EncodeToString(priv),
		WatermarkHMACLegacy: "SENTINEL_WATERMARK_HMAC_SECRET_LEGACY_32BYTES",
		DBInternal:          "pq: password=SENTINEL_MEDIA_DB_PASS host=10.0.0.99 dbname=numan",
	}
}

func captureMediaTestLogger(t *testing.T) *bytes.Buffer {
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

func buildMediaLoggingRouter(userIDVal any, hasUser bool, traceID string, secrets mediaTestSecrets) *gin.Engine {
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
		c.Set("firebase_installation_id", secrets.DeviceID)
		c.Set("hmac_secret", secrets.XSecret)
		c.Next()
	})
	r.POST("/media/sign", media_handlers.SignMediaHandler)
	return r
}

func performMediaRequest(r *gin.Engine, body []byte, secrets mediaTestSecrets) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/media/sign", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+secrets.JWT)
	req.Header.Set("X-Signature", secrets.HMACSig)
	req.Header.Set("X-Secret", secrets.XSecret)
	req.Header.Set("X-Timestamp", "1760000000")
	req.Header.Set("X-Device-ID", secrets.DeviceID)
	req.RemoteAddr = "198.51.100.42:54321"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func assertMediaNoSecretLeaks(t *testing.T, logs string, respBody string, secrets mediaTestSecrets, capTokens ...string) {
	t.Helper()
	for _, secret := range []string{
		secrets.JWT,
		secrets.HMACSig,
		secrets.XSecret,
		secrets.DeviceID,
		secrets.SigningKeyHMAC,
		secrets.SigningKeyEd25519,
		secrets.WatermarkHMACLegacy,
	} {
		assert.NotContains(t, logs, secret, "structured logs must never leak secret %q", secret)
		assert.NotContains(t, respBody, secret, "HTTP response must never leak secret %q", secret)
	}
	for _, capTok := range capTokens {
		if capTok != "" {
			assert.NotContains(t, logs, capTok, "structured logs must never leak issued watermark capability token")
		}
	}
	assert.NotContains(t, logs, "?cap=", "structured logs must never log capability query strings")
	assert.NotContains(t, respBody, secrets.DBInternal, "HTTP response must never leak internal DB error details")
	for _, internalLeak := range []string{
		"SENTINEL_MEDIA_DB_PASS",
		"10.0.0.99",
		"pq:",
		"sql:",
		"mongo:",
		"strconv.ParseInt",
		"invalid character",
		"redis client is nil",
		"clé 'userID' introuvable",
		"struct {}",
	} {
		assert.NotContains(t, respBody, internalLeak, "HTTP response must never leak internal error detail %q", internalLeak)
	}
}

func parseMediaLogEntries(t *testing.T, logs string) []map[string]any {
	t.Helper()
	trimmed := strings.TrimSpace(logs)
	if trimmed == "" {
		return nil
	}
	var entries []map[string]any
	for line := range strings.SplitSeq(trimmed, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry), "invalid JSON log line: %s", line)
		entries = append(entries, entry)
	}
	return entries
}

func extractCapabilityToken(t *testing.T, rawURL string) string {
	t.Helper()
	u, err := url.Parse(rawURL)
	require.NoError(t, err)
	tok := u.Query().Get("cap")
	require.NotEmpty(t, tok, "signed URL must contain cap query token: %s", rawURL)
	return tok
}

func seedMediaLoggingFixtures(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	now := domain.NowMillis()

	const (
		ownerID    = int64(1001)
		otherID    = int64(2002)
		postMedia  = int64(9101)
		avatarID   = int64(9102)
		convMsgID  = int64(9103)
		convAvtID  = int64(9104)
		quarantID  = int64(9105)
		rejectedID = int64(9106)
		pendingID  = int64(9107)
		deletedID  = int64(9108)
		postID     = int64(5101)
		convID     = int64(7101)
		msgID      = int64(8101)
	)

	for _, m := range []media_models.MediaPayload{
		{ID: postMedia, OwnerID: ownerID, StoragePath: "posts/9101.avif", Visibility: variables.MediaVisibilityPublic, CreatedAt: now, UpdatedAt: now},
		{ID: avatarID, OwnerID: ownerID, StoragePath: "avatars/9102.avif", Visibility: variables.MediaVisibilityPublic, CreatedAt: now, UpdatedAt: now},
		{ID: convMsgID, OwnerID: ownerID, StoragePath: "messages/9103.avif", Visibility: variables.MediaVisibilityPublic, CreatedAt: now, UpdatedAt: now},
		{ID: convAvtID, OwnerID: ownerID, StoragePath: "conversations/9104.avif", Visibility: variables.MediaVisibilityPublic, CreatedAt: now, UpdatedAt: now},
		{ID: quarantID, OwnerID: ownerID, StoragePath: "posts/9105.avif", Visibility: variables.MediaVisibilityQuarantine, CreatedAt: now, UpdatedAt: now},
		{ID: rejectedID, OwnerID: ownerID, StoragePath: "posts/9106.avif", Visibility: variables.MediaVisibilityRejected, CreatedAt: now, UpdatedAt: now},
		{ID: pendingID, OwnerID: ownerID, StoragePath: "posts/9107.avif", Visibility: variables.MediaVisibilityPending, CreatedAt: now, UpdatedAt: now},
		{ID: deletedID, OwnerID: ownerID, StoragePath: "posts/9108.avif", Visibility: -1, CreatedAt: now, UpdatedAt: now},
	} {
		require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, m))
	}

	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID:         postID,
		UserID:     ownerID,
		Content:    "Post média nominal",
		MediaIDs:   []int64{postMedia},
		Visibility: variables.PostVisibilityAll,
		CreatedAt:  now,
		UpdatedAt:  now,
	}))

	require.NoError(t, redis.UsersLite.SetObject(ctx, ownerID, lite_models.UserLiteRequest{
		ID:               ownerID,
		Username:         "media_owner",
		ProfilePictureID: avatarID,
	}))

	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID:             1,
		ConversationID: convID,
		UserID:         ownerID,
		Role:           variables.MemberRoleNormal,
	}))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID:             2,
		ConversationID: convID,
		UserID:         otherID,
		Role:           variables.MemberRoleBanned,
	}))
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conversation_models.ConversationPayload{
		ID:       convID,
		AvatarID: convAvtID,
		State:    variables.ConversationStateActive,
	}))
	require.NoError(t, object_cache_service.SetMessageInObjectCache(ctx, message_models.MessagePayload{
		ID:             msgID,
		ConversationID: convID,
		SenderID:       ownerID,
		Visibility:     true,
		Attachments:    map[string]any{"media_id": convMsgID},
	}))
}

func TestSignMediaHandler_NominalPaths_StructuredLogsAndZeroSecretLeaks(t *testing.T) {
	_ = test.SetupTestRedis(t)
	seedMediaLoggingFixtures(t)
	logBuf := captureMediaTestLogger(t)
	secrets := defaultMediaTestSecrets()

	t.Setenv("WATERMARK_API_URL", "https://media.numan.app")
	t.Setenv("WATERMARK_HMAC_SECRET", secrets.WatermarkHMACLegacy)

	t.Run("200 OK post media with HMAC-SHA256 signing logs info access entry without leaking signing key or capability", func(t *testing.T) {
		t.Setenv("WATERMARK_CAPABILITY_ALG", "hmac-sha256")
		t.Setenv("WATERMARK_CAPABILITY_HMAC_SECRET", secrets.SigningKeyHMAC)
		t.Setenv("WATERMARK_CAPABILITY_SIGNING_PRIVATE_KEY", "")

		logBuf.Reset()
		r := buildMediaLoggingRouter(int64(1001), true, "trace-media-200-post", secrets)
		body, err := json.Marshal(media_models.SignMediaInput{MediaID: 9101, PostID: 5101})
		require.NoError(t, err)

		w := performMediaRequest(r, body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out media_models.SignMediaOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, int64(9101), out.MediaID)
		capToken := extractCapabilityToken(t, out.URL)

		logs := logBuf.String()
		assertMediaNoSecretLeaks(t, logs, w.Body.String(), secrets, capToken)

		entries := parseMediaLogEntries(t, logs)
		var sawAccess bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawAccess = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-media-200-post", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(1001), entry[numan_log.LogKeyUserID])
				assert.Equal(t, http.MethodPost, entry[numan_log.LogKeyMethod])
				assert.Equal(t, "/media/sign", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccess, "expected http_request_completed log entry")
	})

	t.Run("200 OK conversation message media with Ed25519 signing logs info access entry without leaking private key or capability", func(t *testing.T) {
		t.Setenv("WATERMARK_CAPABILITY_ALG", "ed25519")
		t.Setenv("WATERMARK_CAPABILITY_SIGNING_PRIVATE_KEY", secrets.SigningKeyEd25519)
		t.Setenv("WATERMARK_CAPABILITY_HMAC_SECRET", "")

		logBuf.Reset()
		r := buildMediaLoggingRouter(int64(1001), true, "trace-media-200-conv", secrets)
		body, err := json.Marshal(media_models.SignMediaInput{
			MediaID:        9103,
			ConversationID: 7101,
			MessageID:      8101,
		})
		require.NoError(t, err)

		w := performMediaRequest(r, body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out media_models.SignMediaOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, int64(9103), out.MediaID)
		capToken := extractCapabilityToken(t, out.URL)

		logs := logBuf.String()
		assertMediaNoSecretLeaks(t, logs, w.Body.String(), secrets, capToken)
		assert.Contains(t, logs, `"trace_id":"trace-media-200-conv"`)
		assert.Contains(t, logs, `"user_id":1001`)
		assert.Contains(t, logs, `"http_request_completed"`)
	})

	t.Run("200 OK avatar media logs info access entry without leaking secrets or capability", func(t *testing.T) {
		t.Setenv("WATERMARK_CAPABILITY_ALG", "ed25519")
		t.Setenv("WATERMARK_CAPABILITY_SIGNING_PRIVATE_KEY", secrets.SigningKeyEd25519)

		logBuf.Reset()
		r := buildMediaLoggingRouter(int64(1001), true, "trace-media-200-avatar", secrets)
		body, err := json.Marshal(media_models.SignMediaInput{MediaID: 9102})
		require.NoError(t, err)

		w := performMediaRequest(r, body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out media_models.SignMediaOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, int64(9102), out.MediaID)
		capToken := extractCapabilityToken(t, out.URL)

		logs := logBuf.String()
		assertMediaNoSecretLeaks(t, logs, w.Body.String(), secrets, capToken)
		assert.Contains(t, logs, `"trace_id":"trace-media-200-avatar"`)
		assert.Contains(t, logs, `"user_id":1001`)
		assert.Contains(t, logs, `"http_request_completed"`)
	})
}

func TestSignMediaHandler_ErrorPaths_StructuredLogsAndZeroSecretLeaks(t *testing.T) {
	_ = test.SetupTestRedis(t)
	seedMediaLoggingFixtures(t)
	logBuf := captureMediaTestLogger(t)
	secrets := defaultMediaTestSecrets()

	t.Setenv("WATERMARK_API_URL", "https://media.numan.app")
	t.Setenv("WATERMARK_HMAC_SECRET", secrets.WatermarkHMACLegacy)
	t.Setenv("WATERMARK_CAPABILITY_ALG", "hmac-sha256")
	t.Setenv("WATERMARK_CAPABILITY_HMAC_SECRET", secrets.SigningKeyHMAC)

	t.Run("401 Unauthorized on missing or corrupt userID emits warn log with trace_id and zero secret leaks", func(t *testing.T) {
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
				traceID:      "trace-media-401-missing",
				expectedCode: numan_error.CodeUserIsNotIdentified,
			},
			{
				name:         "corrupt_userID",
				userID:       struct{}{},
				hasUser:      true,
				traceID:      "trace-media-401-corrupt",
				expectedCode: numan_error.CodeUnauthorized,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				logBuf.Reset()
				r := buildMediaLoggingRouter(tc.userID, tc.hasUser, tc.traceID, secrets)
				w := performMediaRequest(r, []byte(`{"media_id":9101,"post_id":5101}`), secrets)
				require.Equal(t, http.StatusUnauthorized, w.Code)

				var resp numan_error.PublicErrorResponse
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
				assert.Equal(t, tc.expectedCode, resp.Code)
				assert.Equal(t, tc.traceID, resp.TraceID)
				assert.NotEmpty(t, resp.Error)

				logs := logBuf.String()
				assertMediaNoSecretLeaks(t, logs, w.Body.String(), secrets)

				entries := parseMediaLogEntries(t, logs)
				var sawSecWarn, sawAccess bool
				for _, entry := range entries {
					switch entry["message"] {
					case "http_security_error_response":
						sawSecWarn = true
						assert.Equal(t, "warn", entry["level"])
						assert.Equal(t, tc.traceID, entry[numan_log.LogKeyTraceID])
						assert.Equal(t, tc.expectedCode, entry[numan_log.LogKeyErrorCode])
						assert.Equal(t, float64(http.StatusUnauthorized), entry[numan_log.LogKeyHTTPStatus])
					case "http_request_completed":
						sawAccess = true
						assert.Equal(t, "warn", entry["level"])
						assert.Equal(t, float64(http.StatusUnauthorized), entry[numan_log.LogKeyHTTPStatus])
					}
				}
				assert.True(t, sawSecWarn, "expected http_security_error_response warn log")
				assert.True(t, sawAccess, "expected http_request_completed warn log")
			})
		}
	})

	t.Run("400 Bad Request on invalid inputs and ambiguous context emits debug log without internal error leaks", func(t *testing.T) {
		cases := []struct {
			name         string
			userID       any
			traceID      string
			body         []byte
			expectedCode string
		}{
			{
				name:         "invalid_string_userID",
				userID:       "not-a-number",
				traceID:      "trace-media-400-uid",
				body:         []byte(`{"media_id":9101}`),
				expectedCode: numan_error.CodeInvalidPayload,
			},
			{
				name:         "malformed_json",
				userID:       int64(1001),
				traceID:      "trace-media-400-json",
				body:         []byte(`{malformed-json`),
				expectedCode: numan_error.CodeInvalidPayload,
			},
			{
				name:         "missing_media_id",
				userID:       int64(1001),
				traceID:      "trace-media-400-nomedia",
				body:         []byte(`{}`),
				expectedCode: numan_error.CodeInvalidPayload,
			},
			{
				name:         "ambiguous_post_and_conversation",
				userID:       int64(1001),
				traceID:      "trace-media-400-ambig",
				body:         []byte(`{"media_id":9101,"post_id":5101,"conversation_id":7101}`),
				expectedCode: numan_error.CodeAmbiguousContext,
			},
			{
				name:         "message_without_conversation",
				userID:       int64(1001),
				traceID:      "trace-media-400-msg-noconv",
				body:         []byte(`{"media_id":9103,"message_id":8101}`),
				expectedCode: numan_error.CodeAmbiguousContext,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				logBuf.Reset()
				r := buildMediaLoggingRouter(tc.userID, true, tc.traceID, secrets)
				w := performMediaRequest(r, tc.body, secrets)
				require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())

				var resp numan_error.PublicErrorResponse
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
				assert.Equal(t, tc.expectedCode, resp.Code)
				assert.Equal(t, tc.traceID, resp.TraceID)
				assert.NotEmpty(t, resp.Error)

				logs := logBuf.String()
				assertMediaNoSecretLeaks(t, logs, w.Body.String(), secrets)

				entries := parseMediaLogEntries(t, logs)
				var sawClientErr bool
				for _, entry := range entries {
					if entry["message"] == "http_client_error_response" {
						sawClientErr = true
						assert.Equal(t, "debug", entry["level"])
						assert.Equal(t, tc.traceID, entry[numan_log.LogKeyTraceID])
						assert.Equal(t, tc.expectedCode, entry[numan_log.LogKeyErrorCode])
						assert.Equal(t, float64(http.StatusBadRequest), entry[numan_log.LogKeyHTTPStatus])
						if uid, ok := tc.userID.(int64); ok {
							assert.Equal(t, float64(uid), entry[numan_log.LogKeyUserID])
						}
					}
				}
				assert.True(t, sawClientErr, "expected http_client_error_response debug log")
			})
		}
	})

	t.Run("403 Forbidden across quarantine, moderation rejection, and anti-IDOR checks emits warn log", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, _ []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"exists"}, [][]driver.Value{{false}}), nil
		}, nil)

		cases := []struct {
			name         string
			callerID     int64
			traceID      string
			input        media_models.SignMediaInput
			expectedCode string
		}{
			{
				name:         "quarantined_media",
				callerID:     1001,
				traceID:      "trace-media-403-quarantine",
				input:        media_models.SignMediaInput{MediaID: 9105, PostID: 5101},
				expectedCode: numan_error.CodeMediaUnderReview,
			},
			{
				name:         "rejected_media",
				callerID:     1001,
				traceID:      "trace-media-403-rejected",
				input:        media_models.SignMediaInput{MediaID: 9106, PostID: 5101},
				expectedCode: numan_error.CodeMediaRejected,
			},
			{
				name:         "post_idor_wrong_media",
				callerID:     1001,
				traceID:      "trace-media-403-post-idor",
				input:        media_models.SignMediaInput{MediaID: 9103, PostID: 5101},
				expectedCode: numan_error.CodeForbidden,
			},
			{
				name:         "conversation_idor_banned_member",
				callerID:     2002,
				traceID:      "trace-media-403-conv-banned",
				input:        media_models.SignMediaInput{MediaID: 9103, ConversationID: 7101, MessageID: 8101},
				expectedCode: numan_error.CodeForbidden,
			},
			{
				name:         "conversation_idor_foreign_media",
				callerID:     1001,
				traceID:      "trace-media-403-conv-foreign",
				input:        media_models.SignMediaInput{MediaID: 9101, ConversationID: 7101},
				expectedCode: numan_error.CodeForbidden,
			},
			{
				name:         "avatar_idor_non_profile_media",
				callerID:     2002,
				traceID:      "trace-media-403-avatar-idor",
				input:        media_models.SignMediaInput{MediaID: 9101},
				expectedCode: numan_error.CodeForbidden,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				logBuf.Reset()
				r := buildMediaLoggingRouter(tc.callerID, true, tc.traceID, secrets)
				body, err := json.Marshal(tc.input)
				require.NoError(t, err)

				w := performMediaRequest(r, body, secrets)
				require.Equal(t, http.StatusForbidden, w.Code, "body=%s", w.Body.String())

				var resp numan_error.PublicErrorResponse
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
				assert.Equal(t, tc.expectedCode, resp.Code)
				assert.Equal(t, tc.traceID, resp.TraceID)
				assert.NotEmpty(t, resp.Error)

				logs := logBuf.String()
				assertMediaNoSecretLeaks(t, logs, w.Body.String(), secrets)

				entries := parseMediaLogEntries(t, logs)
				var sawSecWarn bool
				for _, entry := range entries {
					if entry["message"] == "http_security_error_response" {
						sawSecWarn = true
						assert.Equal(t, "warn", entry["level"])
						assert.Equal(t, tc.traceID, entry[numan_log.LogKeyTraceID])
						assert.Equal(t, float64(tc.callerID), entry[numan_log.LogKeyUserID])
						assert.Equal(t, tc.expectedCode, entry[numan_log.LogKeyErrorCode])
						assert.Equal(t, float64(http.StatusForbidden), entry[numan_log.LogKeyHTTPStatus])
					}
				}
				assert.True(t, sawSecWarn, "expected http_security_error_response warn log")
			})
		}
	})

	t.Run("404 Not Found on missing/pending/soft-deleted media or missing post emits debug log without secret leaks", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, _ []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "get_media") {
				return nil, sql.ErrNoRows
			}
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)

		cases := []struct {
			name    string
			traceID string
			input   media_models.SignMediaInput
		}{
			{
				name:    "media_l1_l2_l3_miss",
				traceID: "trace-media-404-miss",
				input:   media_models.SignMediaInput{MediaID: 999901, PostID: 5101},
			},
			{
				name:    "media_pending",
				traceID: "trace-media-404-pending",
				input:   media_models.SignMediaInput{MediaID: 9107, PostID: 5101},
			},
			{
				name:    "media_soft_deleted",
				traceID: "trace-media-404-deleted",
				input:   media_models.SignMediaInput{MediaID: 9108, PostID: 5101},
			},
			{
				name:    "post_l1_l2_l3_miss",
				traceID: "trace-media-404-post-miss",
				input:   media_models.SignMediaInput{MediaID: 9101, PostID: 999501},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				logBuf.Reset()
				r := buildMediaLoggingRouter(int64(1001), true, tc.traceID, secrets)
				body, err := json.Marshal(tc.input)
				require.NoError(t, err)

				w := performMediaRequest(r, body, secrets)
				require.Equal(t, http.StatusNotFound, w.Code, "body=%s", w.Body.String())

				var resp numan_error.PublicErrorResponse
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
				assert.Equal(t, numan_error.CodeNotFound, resp.Code)
				assert.Equal(t, tc.traceID, resp.TraceID)
				assert.NotEmpty(t, resp.Error)

				logs := logBuf.String()
				assertMediaNoSecretLeaks(t, logs, w.Body.String(), secrets)

				entries := parseMediaLogEntries(t, logs)
				var sawClientErr bool
				for _, entry := range entries {
					if entry["message"] == "http_client_error_response" {
						sawClientErr = true
						assert.Equal(t, "debug", entry["level"])
						assert.Equal(t, tc.traceID, entry[numan_log.LogKeyTraceID])
						assert.Equal(t, float64(1001), entry[numan_log.LogKeyUserID])
						assert.Equal(t, numan_error.CodeNotFound, entry[numan_log.LogKeyErrorCode])
						assert.Equal(t, float64(http.StatusNotFound), entry[numan_log.LogKeyHTTPStatus])
					}
				}
				assert.True(t, sawClientErr, "expected http_client_error_response debug log")
			})
		}
	})

	t.Run("500 Internal Server Error on L3 DB failure sanitizes HTTP response and logs error with trace_id and user_id", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, _ []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New(secrets.DBInternal)
		}, nil)

		logBuf.Reset()
		r := buildMediaLoggingRouter(int64(1001), true, "trace-media-500-db", secrets)
		body, err := json.Marshal(media_models.SignMediaInput{MediaID: 888901, PostID: 5101})
		require.NoError(t, err)

		w := performMediaRequest(r, body, secrets)
		require.Equal(t, http.StatusInternalServerError, w.Code, "body=%s", w.Body.String())

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeDatabaseError, resp.Code)
		assert.Equal(t, "trace-media-500-db", resp.TraceID)
		assert.NotEmpty(t, resp.Error)

		logs := logBuf.String()
		assertMediaNoSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseMediaLogEntries(t, logs)
		var sawHTTPError, sawAccessError bool
		for _, entry := range entries {
			switch entry["message"] {
			case "http_error_response":
				sawHTTPError = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-media-500-db", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(1001), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeDatabaseError, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			case "http_request_completed":
				sawAccessError = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-media-500-db", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(1001), entry[numan_log.LogKeyUserID])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawHTTPError, "expected http_error_response error log")
		assert.True(t, sawAccessError, "expected http_request_completed error log")
	})

	t.Run("500 Internal Server Error on invalid watermark signing config leaks no signing secrets", func(t *testing.T) {
		t.Setenv("WATERMARK_CAPABILITY_ALG", "unsupported-alg")
		t.Setenv("WATERMARK_CAPABILITY_HMAC_SECRET", secrets.SigningKeyHMAC)
		t.Setenv("WATERMARK_CAPABILITY_SIGNING_PRIVATE_KEY", secrets.SigningKeyEd25519)

		logBuf.Reset()
		r := buildMediaLoggingRouter(int64(1001), true, "trace-media-500-wmcfg", secrets)
		body, err := json.Marshal(media_models.SignMediaInput{MediaID: 9101, PostID: 5101})
		require.NoError(t, err)

		w := performMediaRequest(r, body, secrets)
		require.Equal(t, http.StatusInternalServerError, w.Code, "body=%s", w.Body.String())

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeWatermarkConfigError, resp.Code)
		assert.Equal(t, "trace-media-500-wmcfg", resp.TraceID)
		assert.NotEmpty(t, resp.Error)

		logs := logBuf.String()
		assertMediaNoSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseMediaLogEntries(t, logs)
		var sawHTTPError bool
		for _, entry := range entries {
			if entry["message"] == "http_error_response" {
				sawHTTPError = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-media-500-wmcfg", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(1001), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeWatermarkConfigError, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawHTTPError, "expected http_error_response error log")
	})
}
