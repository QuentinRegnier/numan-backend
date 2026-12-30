package security_handlers_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/security_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func computeTestHMAC(t *testing.T, method, path, ts, body, secret string) string {
	t.Helper()
	stringToSign := security.BuildStringToSign(method, path, ts, body)
	h := hmac.New(sha256.New, []byte(secret))
	_, err := h.Write([]byte(stringToSign))
	require.NoError(t, err)
	return hex.EncodeToString(h.Sum(nil))
}

func makeTestJWT(t *testing.T, claims jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := tok.SignedString([]byte("test-signing-key"))
	require.NoError(t, err)
	return signed
}

func TestRefreshJWT_ErrorContract(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedis(t)

	t.Run("missing_security_headers_returns_400_CodeInvalidPayload", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("trace_id", "trace-refresh-jwt-headers")
		c.Request = httptest.NewRequest(http.MethodPost, "/refresh/jwt", bytes.NewBufferString(`{}`))

		security_handlers.RefreshJWT(c)

		require.Equal(t, http.StatusBadRequest, w.Code)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
		assert.Equal(t, "trace-refresh-jwt-headers", resp.TraceID)
		assert.NotEmpty(t, resp.Error)
	})

	t.Run("malformed_jwt_returns_400_CodeInvalidPayload_without_leaking_jwt_error", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("trace_id", "trace-refresh-jwt-malformed")
		c.Request = httptest.NewRequest(http.MethodPost, "/refresh/jwt", bytes.NewBufferString(`{}`))
		c.Request.Header.Set("Authorization", "Bearer not-a-jwt")
		c.Request.Header.Set("X-Secret", "sec")
		c.Request.Header.Set("X-Signature", "sig")
		c.Request.Header.Set("X-Timestamp", "1700000000")

		security_handlers.RefreshJWT(c)

		require.Equal(t, http.StatusBadRequest, w.Code)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
		assert.NotContains(t, resp.Error, "token contains an invalid number of segments")
	})

	t.Run("invalid_subject_format_returns_400_CodeInvalidPayload", func(t *testing.T) {
		tokenStr := makeTestJWT(t, jwt.MapClaims{"sub": "not-numeric", "dev": "dev-1"})
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("trace_id", "trace-refresh-jwt-sub")
		c.Request = httptest.NewRequest(http.MethodPost, "/refresh/jwt", bytes.NewBufferString(`{}`))
		c.Request.Header.Set("Authorization", "Bearer "+tokenStr)
		c.Request.Header.Set("X-Secret", "sec")
		c.Request.Header.Set("X-Signature", "sig")
		c.Request.Header.Set("X-Timestamp", "1700000000")

		security_handlers.RefreshJWT(c)

		require.Equal(t, http.StatusBadRequest, w.Code)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
		assert.NotContains(t, resp.Error, "strconv.ParseInt")
	})

	t.Run("missing_device_id_returns_400_CodeInvalidPayload", func(t *testing.T) {
		tokenStr := makeTestJWT(t, jwt.MapClaims{"sub": "42"})
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/refresh/jwt", bytes.NewBufferString(`{}`))
		c.Request.Header.Set("Authorization", "Bearer "+tokenStr)
		c.Request.Header.Set("X-Secret", "sec")
		c.Request.Header.Set("X-Signature", "sig")
		c.Request.Header.Set("X-Timestamp", "1700000000")

		security_handlers.RefreshJWT(c)

		require.Equal(t, http.StatusBadRequest, w.Code)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
	})

	t.Run("invalid_hmac_returns_403_CodeForbidden", func(t *testing.T) {
		tokenStr := makeTestJWT(t, jwt.MapClaims{"sub": "42", "dev": "dev-1"})
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("trace_id", "trace-refresh-jwt-hmac")
		c.Request = httptest.NewRequest(http.MethodPost, "/refresh/jwt", bytes.NewBufferString(`{}`))
		c.Request.Header.Set("Authorization", "Bearer "+tokenStr)
		c.Request.Header.Set("X-Secret", "client-secret")
		c.Request.Header.Set("X-Signature", "deadbeef")
		c.Request.Header.Set("X-Timestamp", "1700000000")

		security_handlers.RefreshJWT(c)

		require.Equal(t, http.StatusForbidden, w.Code)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeForbidden, resp.Code)
		assert.Equal(t, "trace-refresh-jwt-hmac", resp.TraceID)
	})

	t.Run("missing_jwt_secret_returns_500_CodeInternalError_without_disclosing_env_var", func(t *testing.T) {
		t.Setenv("JWT_SECRET", "")
		tokenStr := makeTestJWT(t, jwt.MapClaims{"sub": "42", "dev": "dev-1"})
		secret := "client-secret"
		ts := "1700000000"
		body := `{}`
		sig := computeTestHMAC(t, http.MethodPost, "/refresh/jwt", ts, body, secret)

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("trace_id", "trace-refresh-jwt-env")
		c.Request = httptest.NewRequest(http.MethodPost, "/refresh/jwt", bytes.NewBufferString(body))
		c.Request.Header.Set("Authorization", "Bearer "+tokenStr)
		c.Request.Header.Set("X-Secret", secret)
		c.Request.Header.Set("X-Signature", sig)
		c.Request.Header.Set("X-Timestamp", ts)

		security_handlers.RefreshJWT(c)

		require.Equal(t, http.StatusInternalServerError, w.Code)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeInternalError, resp.Code)
		assert.NotContains(t, resp.Error, "JWT_SECRET")
	})

	t.Run("revoked_session_from_RotateRatchet_propagates_403_CodeForbidden_without_double_wrap", func(t *testing.T) {
		t.Setenv("JWT_SECRET", "super-secret-jwt-key-for-tests")
		require.NoError(t, redis.SessionBlacklist.SetPrimitive(context.Background(), "42:dev-revoked", "1"))

		tokenStr := makeTestJWT(t, jwt.MapClaims{"sub": "42", "dev": "dev-revoked"})
		secret := "client-secret"
		ts := "1700000000"
		body := `{}`
		sig := computeTestHMAC(t, http.MethodPost, "/refresh/jwt", ts, body, secret)

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("trace_id", "trace-refresh-jwt-revoked")
		c.Request = httptest.NewRequest(http.MethodPost, "/refresh/jwt", bytes.NewBufferString(body))
		c.Request.Header.Set("Authorization", "Bearer "+tokenStr)
		c.Request.Header.Set("X-Secret", secret)
		c.Request.Header.Set("X-Signature", sig)
		c.Request.Header.Set("X-Timestamp", ts)

		security_handlers.RefreshJWT(c)

		require.Equal(t, http.StatusForbidden, w.Code)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeForbidden, resp.Code)
		assert.NotContains(t, resp.Error, "tombstone")
	})
}

func TestRefreshMaster_ErrorContract(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedis(t)
	t.Cleanup(test.ResetCollections())
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{}, nil), nil
	}, nil)

	t.Run("empty_body_returns_400_CodeInvalidPayload", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("trace_id", "trace-master-empty")
		c.Request = httptest.NewRequest(http.MethodPost, "/refresh/master", bytes.NewBuffer(nil))

		security_handlers.RefreshMaster(c)

		require.Equal(t, http.StatusBadRequest, w.Code)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
		assert.Equal(t, "trace-master-empty", resp.TraceID)
	})

	t.Run("missing_headers_returns_400_CodeInvalidPayload", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/refresh/master", bytes.NewBufferString(`{"id_user":1,"master_token":"tok","username":"alice"}`))
		c.Request.Header.Set("Content-Type", "application/json")

		security_handlers.RefreshMaster(c)

		require.Equal(t, http.StatusBadRequest, w.Code)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
	})

	t.Run("expired_timestamp_returns_401_CodeRequestExpired", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("trace_id", "trace-master-expired-ts")
		c.Request = httptest.NewRequest(http.MethodPost, "/refresh/master", bytes.NewBufferString(`{"id_user":9999,"master_token":"missing-master-tok","username":"alice"}`))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Header.Set("X-Signature", "sig")
		c.Request.Header.Set("X-Timestamp", "1700000000")

		security_handlers.RefreshMaster(c)

		require.Equal(t, http.StatusUnauthorized, w.Code)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeRequestExpired, resp.Code)
		assert.Equal(t, "trace-master-expired-ts", resp.TraceID)
	})

	t.Run("session_not_found_returns_403_CodeForbidden", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("trace_id", "trace-master-nosession")
		c.Request = httptest.NewRequest(http.MethodPost, "/refresh/master", bytes.NewBufferString(`{"id_user":9999,"master_token":"missing-master-tok","username":"alice"}`))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Header.Set("X-Signature", "sig")
		c.Request.Header.Set("X-Timestamp", strconv.FormatInt(domain.TimeToSeconds(domain.NowTime()), 10))

		security_handlers.RefreshMaster(c)

		require.Equal(t, http.StatusForbidden, w.Code)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeForbidden, resp.Code)
		assert.Equal(t, "trace-master-nosession", resp.TraceID)
	})
}
