package comment_handlers_test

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

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/comment_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type commentTestSecrets struct {
	JWT        string
	HMACSig    string
	HMACSecret string
	Password   string
	TOTPSecret string
	DeviceID   string
	DBInternal string
}

func defaultCommentTestSecrets() commentTestSecrets {
	return commentTestSecrets{
		JWT:        "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.SENTINEL_COMMENT_JWT_PAYLOAD.sentinel_sig",
		HMACSig:    "deadbeefcafebabe_SENTINEL_COMMENT_HMAC_SIG_998877",
		HMACSecret: "SENTINEL_COMMENT_HMAC_SECRET_DO_NOT_LOG_123456",
		Password:   "SENTINEL_COMMENT_PASSWORD_HASH_BCRYPT",
		TOTPSecret: "SENTINEL_COMMENT_TOTP_BASE32_SECRET",
		DeviceID:   "SENTINEL_COMMENT_FIREBASE_DEVICE_ID_987654",
		DBInternal: "pq: password=SENTINEL_DB_PASS host=10.0.0.99",
	}
}

func captureCommentTestLogger(t *testing.T) *bytes.Buffer {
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

func buildCommentLoggingRouter(userIDVal any, hasUser bool, traceID string, secrets commentTestSecrets) *gin.Engine {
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
		c.Set("totp_secret", secrets.TOTPSecret)
		c.Next()
	})

	r.POST("/comment/get", comment_handlers.GetCommentsHandler)
	r.POST("/comment/set", comment_handlers.CreateCommentHandler)
	r.PUT("/comment/update", comment_handlers.UpdateCommentHandler)
	r.DELETE("/comment/delete", comment_handlers.DeleteCommentHandler)

	return r
}

func performCommentRequest(r *gin.Engine, method, path string, body []byte, secrets commentTestSecrets) *httptest.ResponseRecorder {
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
	req.RemoteAddr = "198.51.100.25:41234"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func assertCommentNoSecretLeaks(t *testing.T, logs string, respBody string, secrets commentTestSecrets) {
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
		"clé 'userID' introuvable",
		"struct {}",
	} {
		assert.NotContains(t, respBody, internalLeak, "HTTP response must never leak internal error detail %q", internalLeak)
	}
}

func parseCommentLogEntries(t *testing.T, logs string) []map[string]any {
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

func TestCommentHandlers_NominalStructuredLoggingAndWriteBehind(t *testing.T) {
	fakeRedis := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	seedCommentFixtures(t, 5001, 6001, 1001)
	logBuf := captureCommentTestLogger(t)
	secrets := defaultCommentTestSecrets()

	t.Run("POST /comment/set nominal 200 emits info access log, enqueues write-behind, and leaks no secrets", func(t *testing.T) {
		logBuf.Reset()
		r := buildCommentLoggingRouter(int64(1001), true, "trace-cmt-set-200", secrets)
		body, _ := json.Marshal(comment_models.CreateCommentInput{
			PostID:  5001,
			Content: "Super commentaire nominal !",
		})

		w := performCommentRequest(r, http.MethodPost, "/comment/set", body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.Contains(t, w.Body.String(), "Commentaire en cours de publication")
		assert.NotEmpty(t, fakeRedis.Keys("request_cache:q:*"), "CreateComment must enqueue Write-Behind event")

		logs := logBuf.String()
		assertCommentNoSecretLeaks(t, logs, w.Body.String(), secrets)
		entries := parseCommentLogEntries(t, logs)
		var sawAccessLog bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawAccessLog = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-cmt-set-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(1001), entry[numan_log.LogKeyUserID])
				assert.Equal(t, http.MethodPost, entry[numan_log.LogKeyMethod])
				assert.Equal(t, "/comment/set", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccessLog, "expected http_request_completed log entry")
	})

	t.Run("POST /comment/get nominal 200 emits info access log and leaks no secrets", func(t *testing.T) {
		logBuf.Reset()
		r := buildCommentLoggingRouter(int64(1001), true, "trace-cmt-get-200", secrets)
		body, _ := json.Marshal(comment_models.GetCommentsInput{
			PostID: 5001,
			Limit:  20,
			Offset: 0,
		})

		w := performCommentRequest(r, http.MethodPost, "/comment/get", body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		var comments []comment_models.GetCommentOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &comments))
		require.NotEmpty(t, comments)

		logs := logBuf.String()
		assertCommentNoSecretLeaks(t, logs, w.Body.String(), secrets)
		entries := parseCommentLogEntries(t, logs)
		var sawAccessLog bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawAccessLog = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-cmt-get-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(1001), entry[numan_log.LogKeyUserID])
				assert.Equal(t, http.MethodPost, entry[numan_log.LogKeyMethod])
				assert.Equal(t, "/comment/get", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccessLog, "expected http_request_completed log entry")
	})

	t.Run("PUT /comment/update nominal 200 emits info access log and leaks no secrets", func(t *testing.T) {
		logBuf.Reset()
		r := buildCommentLoggingRouter(int64(1001), true, "trace-cmt-upd-200", secrets)
		body, _ := json.Marshal(comment_models.UpdateCommentInput{
			CommentID: 6001,
			Content:   "Commentaire mis à jour proprement",
		})

		w := performCommentRequest(r, http.MethodPut, "/comment/update", body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.Contains(t, w.Body.String(), "Commentaire mis à jour")

		logs := logBuf.String()
		assertCommentNoSecretLeaks(t, logs, w.Body.String(), secrets)
		entries := parseCommentLogEntries(t, logs)
		var sawAccessLog bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawAccessLog = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-cmt-upd-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(1001), entry[numan_log.LogKeyUserID])
				assert.Equal(t, http.MethodPut, entry[numan_log.LogKeyMethod])
				assert.Equal(t, "/comment/update", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccessLog, "expected http_request_completed log entry")
	})

	t.Run("DELETE /comment/delete nominal 200 emits info access log and leaks no secrets", func(t *testing.T) {
		logBuf.Reset()
		r := buildCommentLoggingRouter(int64(1001), true, "trace-cmt-del-200", secrets)
		body, _ := json.Marshal(comment_models.DeleteCommentInput{
			CommentID: 6001,
		})

		w := performCommentRequest(r, http.MethodDelete, "/comment/delete", body, secrets)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.Contains(t, w.Body.String(), "Commentaire supprimé")

		logs := logBuf.String()
		assertCommentNoSecretLeaks(t, logs, w.Body.String(), secrets)
		entries := parseCommentLogEntries(t, logs)
		var sawAccessLog bool
		for _, entry := range entries {
			if entry["message"] == "http_request_completed" {
				sawAccessLog = true
				assert.Equal(t, "info", entry["level"])
				assert.Equal(t, "trace-cmt-del-200", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(1001), entry[numan_log.LogKeyUserID])
				assert.Equal(t, http.MethodDelete, entry[numan_log.LogKeyMethod])
				assert.Equal(t, "/comment/delete", entry[numan_log.LogKeyRoute])
				assert.Equal(t, float64(http.StatusOK), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawAccessLog, "expected http_request_completed log entry")
	})
}

func TestCommentHandlers_ErrorEnvelopesAndStructuredLogging(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	seedCommentFixtures(t, 5001, 6001, 1001)
	logBuf := captureCommentTestLogger(t)
	secrets := defaultCommentTestSecrets()

	routes := []struct {
		method string
		path   string
		body   []byte
	}{
		{method: http.MethodPost, path: "/comment/get", body: []byte(`{"post_id":5001}`)},
		{method: http.MethodPost, path: "/comment/set", body: []byte(`{"post_id":5001,"content":"hello"}`)},
		{method: http.MethodPut, path: "/comment/update", body: []byte(`{"comment_id":6001,"content":"updated"}`)},
		{method: http.MethodDelete, path: "/comment/delete", body: []byte(`{"comment_id":6001}`)},
	}

	t.Run("missing or corrupt userID emits 401 warn log with trace_id and zero secret leaks", func(t *testing.T) {
		for _, rt := range routes {
			logBuf.Reset()
			router := buildCommentLoggingRouter(nil, false, "trace-cmt-401-missing", secrets)
			w := performCommentRequest(router, rt.method, rt.path, rt.body, secrets)
			require.Equal(t, http.StatusUnauthorized, w.Code, "route=%s %s", rt.method, rt.path)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeUserIsNotIdentified, resp.Code)
			assert.Equal(t, "trace-cmt-401-missing", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertCommentNoSecretLeaks(t, logs, w.Body.String(), secrets)
			assert.Contains(t, logs, `"level":"warn"`)
			assert.Contains(t, logs, `"trace_id":"trace-cmt-401-missing"`)
			assert.Contains(t, logs, `"error_code":"USER_NOT_IDENTIFIED"`)

			logBuf.Reset()
			corruptRouter := buildCommentLoggingRouter(struct{}{}, true, "trace-cmt-401-corrupt", secrets)
			wCorrupt := performCommentRequest(corruptRouter, rt.method, rt.path, rt.body, secrets)
			require.Equal(t, http.StatusUnauthorized, wCorrupt.Code, "route=%s %s", rt.method, rt.path)

			var corruptResp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(wCorrupt.Body.Bytes(), &corruptResp))
			assert.Equal(t, numan_error.CodeUnauthorized, corruptResp.Code)
			assert.Equal(t, "trace-cmt-401-corrupt", corruptResp.TraceID)
			assertCommentNoSecretLeaks(t, logBuf.String(), wCorrupt.Body.String(), secrets)
			assert.Contains(t, logBuf.String(), `"error_code":"UNAUTHORIZED"`)
		}
	})

	t.Run("validation errors produce sanitized 400 PublicErrorResponse and structured debug log with trace_id and user_id", func(t *testing.T) {
		router := buildCommentLoggingRouter(int64(1001), true, "trace-cmt-400", secrets)
		tooLongContent := strings.Repeat("a", 2201)
		longBody, _ := json.Marshal(comment_models.CreateCommentInput{PostID: 5001, Content: tooLongContent})
		longUpdateBody, _ := json.Marshal(comment_models.UpdateCommentInput{CommentID: 6001, Content: tooLongContent})

		cases := []struct {
			method string
			path   string
			body   []byte
		}{
			{method: http.MethodPost, path: "/comment/get", body: []byte(`{malformed`)},
			{method: http.MethodPost, path: "/comment/get", body: []byte(`{}`)},
			{method: http.MethodPost, path: "/comment/get", body: []byte(`{"post_id":5001,"limit":101}`)},
			{method: http.MethodPost, path: "/comment/get", body: []byte(`{"post_id":5001,"offset":-1}`)},
			{method: http.MethodPost, path: "/comment/set", body: []byte(`{malformed`)},
			{method: http.MethodPost, path: "/comment/set", body: []byte(`{"post_id":5001,"content":"   "}`)},
			{method: http.MethodPost, path: "/comment/set", body: longBody},
			{method: http.MethodPut, path: "/comment/update", body: []byte(`{malformed`)},
			{method: http.MethodPut, path: "/comment/update", body: []byte(`{"comment_id":6001,"content":"   "}`)},
			{method: http.MethodPut, path: "/comment/update", body: longUpdateBody},
			{method: http.MethodDelete, path: "/comment/delete", body: []byte(`{malformed`)},
			{method: http.MethodDelete, path: "/comment/delete", body: []byte(`{"comment_id":-5}`)},
		}

		for _, tc := range cases {
			logBuf.Reset()
			w := performCommentRequest(router, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusBadRequest, w.Code, "route=%s %s body=%s", tc.method, tc.path, string(tc.body))

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-cmt-400", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertCommentNoSecretLeaks(t, logs, w.Body.String(), secrets)
			entries := parseCommentLogEntries(t, logs)
			var sawClientErr bool
			for _, entry := range entries {
				if entry["message"] == "http_client_error_response" {
					sawClientErr = true
					assert.Equal(t, "debug", entry["level"])
					assert.Equal(t, "trace-cmt-400", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(1001), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeInvalidPayload, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusBadRequest), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawClientErr, "expected http_client_error_response log for %s %s", tc.method, tc.path)
		}
	})

	t.Run("403 Forbidden across get/update/delete emits warn log with trace_id and user_id", func(t *testing.T) {
		ctx := context.Background()
		nowMs := domain.NowMillis()
		require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
			ID:         5002,
			UserID:     1001,
			Content:    "Post amis seulement",
			Visibility: variables.PostVisibilityFriend,
			CreatedAt:  nowMs,
			UpdatedAt:  nowMs,
		}))

		nonOwnerRouter := buildCommentLoggingRouter(int64(2002), true, "trace-cmt-403", secrets)
		forbiddenCases := []struct {
			method string
			path   string
			body   []byte
		}{
			{method: http.MethodPost, path: "/comment/get", body: []byte(`{"post_id":5002}`)},
			{method: http.MethodPut, path: "/comment/update", body: []byte(`{"comment_id":6001,"content":"pirate"}`)},
			{method: http.MethodDelete, path: "/comment/delete", body: []byte(`{"comment_id":6001}`)},
		}

		for _, tc := range forbiddenCases {
			logBuf.Reset()
			w := performCommentRequest(nonOwnerRouter, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusForbidden, w.Code, "route=%s %s", tc.method, tc.path)

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeForbidden, resp.Code)
			assert.Equal(t, "trace-cmt-403", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertCommentNoSecretLeaks(t, logs, w.Body.String(), secrets)
			entries := parseCommentLogEntries(t, logs)
			var sawSecWarn bool
			for _, entry := range entries {
				if entry["message"] == "http_security_error_response" {
					sawSecWarn = true
					assert.Equal(t, "warn", entry["level"])
					assert.Equal(t, "trace-cmt-403", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(2002), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeForbidden, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusForbidden), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawSecWarn, "expected http_security_error_response log for %s %s", tc.method, tc.path)
		}
	})

	t.Run("404 Not Found on L1/L2/L3 miss emits debug log without leaking secrets", func(t *testing.T) {
		_, cleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "func_get_comment") {
				return nil, sql.ErrNoRows
			}
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)
		defer cleanup()

		router := buildCommentLoggingRouter(int64(1001), true, "trace-cmt-404", secrets)
		notFoundCases := []struct {
			method string
			path   string
			body   []byte
		}{
			{method: http.MethodPost, path: "/comment/get", body: []byte(`{"post_id":999901}`)},
			{method: http.MethodPut, path: "/comment/update", body: []byte(`{"comment_id":999902,"content":"missing"}`)},
			{method: http.MethodDelete, path: "/comment/delete", body: []byte(`{"comment_id":999903}`)},
		}

		for _, tc := range notFoundCases {
			logBuf.Reset()
			w := performCommentRequest(router, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusNotFound, w.Code, "route=%s %s body=%s", tc.method, tc.path, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeNotFound, resp.Code)
			assert.Equal(t, "trace-cmt-404", resp.TraceID)
			assert.NotEmpty(t, resp.Error)

			logs := logBuf.String()
			assertCommentNoSecretLeaks(t, logs, w.Body.String(), secrets)
			entries := parseCommentLogEntries(t, logs)
			var sawNotFound bool
			for _, entry := range entries {
				if entry["message"] == "http_client_error_response" {
					sawNotFound = true
					assert.Equal(t, "debug", entry["level"])
					assert.Equal(t, "trace-cmt-404", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(1001), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeNotFound, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusNotFound), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawNotFound, "expected http_client_error_response log for %s %s", tc.method, tc.path)
		}
	})

	t.Run("500 Database Error on L3 fallback sanitizes HTTP response and emits error log with trace_id and user_id", func(t *testing.T) {
		_, cleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New(secrets.DBInternal)
		}, nil)
		defer cleanup()

		router := buildCommentLoggingRouter(int64(1001), true, "trace-cmt-500-db", secrets)
		dbErrorCases := []struct {
			method string
			path   string
			body   []byte
		}{
			{method: http.MethodPost, path: "/comment/get", body: []byte(`{"post_id":888801}`)},
			{method: http.MethodPut, path: "/comment/update", body: []byte(`{"comment_id":888802,"content":"db fail"}`)},
			{method: http.MethodDelete, path: "/comment/delete", body: []byte(`{"comment_id":888803}`)},
		}

		for _, tc := range dbErrorCases {
			logBuf.Reset()
			w := performCommentRequest(router, tc.method, tc.path, tc.body, secrets)
			require.Equal(t, http.StatusInternalServerError, w.Code, "route=%s %s body=%s", tc.method, tc.path, w.Body.String())

			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeDatabaseError, resp.Code)
			assert.Equal(t, "trace-cmt-500-db", resp.TraceID)
			assert.NotEmpty(t, resp.Error)
			assert.NotContains(t, w.Body.String(), secrets.DBInternal)
			assert.NotContains(t, w.Body.String(), "10.0.0.99")

			logs := logBuf.String()
			for _, hdrSecret := range []string{secrets.JWT, secrets.HMACSig, secrets.HMACSecret, secrets.Password, secrets.TOTPSecret, secrets.DeviceID} {
				assert.NotContains(t, logs, hdrSecret)
				assert.NotContains(t, w.Body.String(), hdrSecret)
			}

			entries := parseCommentLogEntries(t, logs)
			var sawErrorLog bool
			for _, entry := range entries {
				if entry["message"] == "http_error_response" {
					sawErrorLog = true
					assert.Equal(t, "error", entry["level"])
					assert.Equal(t, "trace-cmt-500-db", entry[numan_log.LogKeyTraceID])
					assert.Equal(t, float64(1001), entry[numan_log.LogKeyUserID])
					assert.Equal(t, numan_error.CodeDatabaseError, entry[numan_log.LogKeyErrorCode])
					assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
				}
			}
			assert.True(t, sawErrorLog, "expected http_error_response log for %s %s", tc.method, tc.path)
		}
	})

	t.Run("500 Cache Error on POST /comment/set when Redis unavailable logs error with trace_id and user_id without secrets", func(t *testing.T) {
		restoreRedis := test.DisableTestRedis(t)
		defer restoreRedis()

		logBuf.Reset()
		router := buildCommentLoggingRouter(int64(1001), true, "trace-cmt-500-redis", secrets)
		w := performCommentRequest(router, http.MethodPost, "/comment/set", []byte(`{"post_id":5001,"content":"redis down"}`), secrets)
		require.Equal(t, http.StatusInternalServerError, w.Code, "body=%s", w.Body.String())

		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeInternalError, resp.Code)
		assert.Equal(t, "trace-cmt-500-redis", resp.TraceID)
		assert.NotEmpty(t, resp.Error)

		logs := logBuf.String()
		assertCommentNoSecretLeaks(t, logs, w.Body.String(), secrets)

		entries := parseCommentLogEntries(t, logs)
		var sawEnqueueErr, sawHTTP500 bool
		for _, entry := range entries {
			switch entry["message"] {
			case "comment_create_enqueue_failed":
				sawEnqueueErr = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-cmt-500-redis", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(1001), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_log.DepRedis, entry[numan_log.LogKeyDependency])
			case "http_error_response":
				sawHTTP500 = true
				assert.Equal(t, "error", entry["level"])
				assert.Equal(t, "trace-cmt-500-redis", entry[numan_log.LogKeyTraceID])
				assert.Equal(t, float64(1001), entry[numan_log.LogKeyUserID])
				assert.Equal(t, numan_error.CodeInternalError, entry[numan_log.LogKeyErrorCode])
				assert.Equal(t, float64(http.StatusInternalServerError), entry[numan_log.LogKeyHTTPStatus])
			}
		}
		assert.True(t, sawEnqueueErr, "expected comment_create_enqueue_failed log")
		assert.True(t, sawHTTP500, "expected http_error_response log")
	})

}
