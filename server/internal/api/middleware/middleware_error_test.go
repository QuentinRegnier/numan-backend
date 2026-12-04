package middleware_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func computeTestHMAC(t *testing.T, secret, stringToSign string) string {
	t.Helper()
	h := hmac.New(sha256.New, []byte(secret))
	_, err := h.Write([]byte(stringToSign))
	require.NoError(t, err)
	return hex.EncodeToString(h.Sum(nil))
}

func TestAdminGuard_FailClosedAndErrorPropagation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(101), lite_models.UserLiteRequest{
		ID:       101,
		Username: "admin_user",
		Grade:    variables.UserGradeAdmin,
	}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(102), lite_models.UserLiteRequest{
		ID:       102,
		Username: "regular_user",
		Grade:    0,
	}))

	t.Run("invalid WIREGUARD_SUBNET fails closed without panic", func(t *testing.T) {
		t.Setenv("WIREGUARD_SUBNET", "not-a-valid-cidr")

		r := gin.New()
		r.Use(middleware.AdminGuard())
		r.GET("/admin/test", func(c *gin.Context) {
			c.Status(http.StatusOK)
		})

		req := httptest.NewRequest(http.MethodGet, "/admin/test", nil)
		req.RemoteAddr = "10.8.0.5:12345"
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusNotFound, w.Code)
		assert.Contains(t, w.Body.String(), numan_error.CodeNotFound)
	})

	t.Run("missing userID propagates pkg.GetUserIDFromContext AppError", func(t *testing.T) {
		t.Setenv("WIREGUARD_SUBNET", "10.8.0.0/24")

		r := gin.New()
		r.Use(middleware.AdminGuard())
		r.GET("/admin/test", func(c *gin.Context) {
			c.Status(http.StatusOK)
		})

		req := httptest.NewRequest(http.MethodGet, "/admin/test", nil)
		req.RemoteAddr = "10.8.0.5:12345"
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusUnauthorized, w.Code)
		assert.Contains(t, w.Body.String(), numan_error.CodeUserIsNotIdentified)
	})

	t.Run("non-admin user rejected with 403 FORBIDDEN_ACCESS", func(t *testing.T) {
		t.Setenv("WIREGUARD_SUBNET", "10.8.0.0/24")

		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set("userID", int64(102))
			c.Next()
		})
		r.Use(middleware.AdminGuard())
		r.GET("/admin/test", func(c *gin.Context) {
			c.Status(http.StatusOK)
		})

		req := httptest.NewRequest(http.MethodGet, "/admin/test", nil)
		req.RemoteAddr = "10.8.0.5:12345"
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusForbidden, w.Code)
		assert.Contains(t, w.Body.String(), numan_error.CodeForbidden)
	})

	t.Run("admin user inside WireGuard passes", func(t *testing.T) {
		t.Setenv("WIREGUARD_SUBNET", "10.8.0.0/24")

		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set("userID", int64(101))
			c.Next()
		})
		r.Use(middleware.AdminGuard())
		r.GET("/admin/test", func(c *gin.Context) {
			c.JSON(http.StatusOK, gin.H{"grade": c.GetInt("user_grade")})
		})

		req := httptest.NewRequest(http.MethodGet, "/admin/test", nil)
		req.RemoteAddr = "10.8.0.5:12345"
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Contains(t, w.Body.String(), fmt.Sprintf(`"grade":%d`, variables.UserGradeAdmin))
	})
}

func TestModeratorGuard_ErrorPropagationAndAccess(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(201), lite_models.UserLiteRequest{
		ID:       201,
		Username: "mod_user",
		Grade:    variables.UserGradeModerator,
	}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(202), lite_models.UserLiteRequest{
		ID:       202,
		Username: "normal_user",
		Grade:    0,
	}))

	t.Run("missing userID returns 401 USER_NOT_IDENTIFIED", func(t *testing.T) {
		r := gin.New()
		r.Use(middleware.ModeratorGuard())
		r.POST("/mod/test", func(c *gin.Context) { c.Status(http.StatusOK) })

		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/mod/test", nil))
		assert.Equal(t, http.StatusUnauthorized, w.Code)
		assert.Contains(t, w.Body.String(), numan_error.CodeUserIsNotIdentified)
	})

	t.Run("normal user returns 403 FORBIDDEN_ACCESS", func(t *testing.T) {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set("userID", int64(202))
			c.Next()
		})
		r.Use(middleware.ModeratorGuard())
		r.POST("/mod/test", func(c *gin.Context) { c.Status(http.StatusOK) })

		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/mod/test", nil))
		assert.Equal(t, http.StatusForbidden, w.Code)
		assert.Contains(t, w.Body.String(), numan_error.CodeForbidden)
	})

	t.Run("moderator passes", func(t *testing.T) {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set("userID", int64(201))
			c.Next()
		})
		r.Use(middleware.ModeratorGuard())
		r.POST("/mod/test", func(c *gin.Context) { c.Status(http.StatusOK) })

		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/mod/test", nil))
		assert.Equal(t, http.StatusOK, w.Code)
	})
}

func TestMaxBodySize_ReturnsStandardPayloadTooLargeCode(t *testing.T) {
	gin.SetMode(gin.TestMode)

	r := gin.New()
	r.Use(middleware.MaxBodySize())
	r.POST("/big", func(c *gin.Context) { c.Status(http.StatusOK) })

	req := httptest.NewRequest(http.MethodPost, "/big", nil)
	req.Header.Set("Content-Type", "application/json")
	req.ContentLength = (2 << 20) + 1

	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
	assert.Contains(t, w.Body.String(), numan_error.CodePayloadTooLarge)
}

func TestJWTMiddleware_ErrorCodesAndNoDoubleWrap(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("JWT_SECRET", "unit-test-jwt-secret")

	buildRouter := func() *gin.Engine {
		r := gin.New()
		r.Use(middleware.JWTMiddleware())
		r.GET("/protected", func(c *gin.Context) {
			c.JSON(http.StatusOK, gin.H{"ok": true})
		})
		return r
	}

	t.Run("missing Authorization returns MISSING_TOKEN", func(t *testing.T) {
		w := httptest.NewRecorder()
		buildRouter().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/protected", nil))
		assert.Equal(t, http.StatusUnauthorized, w.Code)
		assert.Contains(t, w.Body.String(), "MISSING_TOKEN")
	})

	t.Run("non-HMAC algorithm propagates INVALID_SIGNING_ALGORITHM without double-wrap", func(t *testing.T) {
		tok := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{
			"sub": float64(42),
			"dev": "device-abc",
			"exp": float64(time.Now().Add(time.Hour).Unix()),
		})
		signed, err := tok.SignedString(jwt.UnsafeAllowNoneSignatureType)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/protected", nil)
		req.Header.Set("Authorization", "Bearer "+signed)
		w := httptest.NewRecorder()
		buildRouter().ServeHTTP(w, req)

		assert.Equal(t, http.StatusUnauthorized, w.Code)
		assert.Contains(t, w.Body.String(), "INVALID_SIGNING_ALGORITHM")
	})

	t.Run("expired token returns EXPIRED_TOKEN", func(t *testing.T) {
		tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"sub": float64(42),
			"dev": "device-abc",
			"exp": float64(time.Now().Add(-time.Hour).Unix()),
		})
		signed, err := tok.SignedString([]byte("unit-test-jwt-secret"))
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/protected", nil)
		req.Header.Set("Authorization", "Bearer "+signed)
		w := httptest.NewRecorder()
		buildRouter().ServeHTTP(w, req)

		assert.Equal(t, http.StatusUnauthorized, w.Code)
		assert.Contains(t, w.Body.String(), "EXPIRED_TOKEN")
	})

	t.Run("valid token without dev claim returns OBSOLETE_TOKEN", func(t *testing.T) {
		tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"sub": float64(42),
			"exp": float64(time.Now().Add(time.Hour).Unix()),
		})
		signed, err := tok.SignedString([]byte("unit-test-jwt-secret"))
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/protected", nil)
		req.Header.Set("Authorization", "Bearer "+signed)
		w := httptest.NewRecorder()
		buildRouter().ServeHTTP(w, req)

		assert.Equal(t, http.StatusUnauthorized, w.Code)
		assert.Contains(t, w.Body.String(), "OBSOLETE_TOKEN")
	})

	t.Run("valid token succeeds", func(t *testing.T) {
		tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"sub": float64(42),
			"dev": "device-abc",
			"exp": float64(time.Now().Add(time.Hour).Unix()),
		})
		signed, err := tok.SignedString([]byte("unit-test-jwt-secret"))
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/protected", nil)
		req.Header.Set("Authorization", "Bearer "+signed)
		w := httptest.NewRecorder()
		buildRouter().ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
	})
}

func TestHMACMiddleware_ZeroTrustAndResponseSigning(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	const (
		userID   = int64(555)
		deviceID = "dev-hmac-secret-id"
		secret   = "super-secret-ratchet-key-123"
	)

	require.NoError(t, cache_service.SetSessionInCache(ctx, auth_models.SessionsPayload{
		ID:                     9001,
		UserID:                 userID,
		FirebaseInstallationID: deviceID,
		CurrentSecret:          secret,
	}))

	buildRouter := func() *gin.Engine {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set("userID", userID)
			c.Set("firebaseInstallationID", deviceID)
			c.Next()
		})
		r.Use(middleware.HMACMiddleware())
		r.POST("/secure", func(c *gin.Context) {
			c.JSON(http.StatusOK, gin.H{"status": "ok"})
		})
		return r
	}

	t.Run("missing headers rejected with MISSING_HEADERS", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/secure", bytes.NewBufferString(`{}`))
		w := httptest.NewRecorder()
		buildRouter().ServeHTTP(w, req)

		assert.Equal(t, http.StatusUnauthorized, w.Code)
		assert.Contains(t, w.Body.String(), "MISSING_HEADERS")
	})

	t.Run("invalid signature rejected without leaking secret or device ID", func(t *testing.T) {
		ts := strconv.FormatInt(domain.TimeToSeconds(domain.NowTime()), 10)
		req := httptest.NewRequest(http.MethodPost, "/secure", bytes.NewBufferString(`{"hello":"world"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Timestamp", ts)
		req.Header.Set("X-Signature", "deadbeef")

		w := httptest.NewRecorder()
		buildRouter().ServeHTTP(w, req)

		assert.Equal(t, http.StatusUnauthorized, w.Code)
		assert.Contains(t, w.Body.String(), "INVALID_HMAC")
		assert.NotContains(t, w.Body.String(), secret)
		assert.NotContains(t, w.Body.String(), deviceID)
	})

	t.Run("valid signature succeeds and signs outbound response", func(t *testing.T) {
		body := `{"hello":"world"}`
		ts := strconv.FormatInt(domain.TimeToSeconds(domain.NowTime()), 10)
		stringToSign := security.BuildStringToSign(http.MethodPost, "/secure", ts, body)
		sig := computeTestHMAC(t, secret, stringToSign)

		req := httptest.NewRequest(http.MethodPost, "/secure", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Timestamp", ts)
		req.Header.Set("X-Signature", sig)

		w := httptest.NewRecorder()
		buildRouter().ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		var parsed map[string]string
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &parsed))
		assert.Equal(t, "ok", parsed["status"])

		respTs := w.Header().Get("X-Timestamp")
		respSig := w.Header().Get("X-Signature")
		require.NotEmpty(t, respTs)
		require.NotEmpty(t, respSig)
		expectedRespSig := computeTestHMAC(t, secret, security.BuildStringToSign(http.MethodPost, "/secure", respTs, w.Body.String()))
		assert.Equal(t, expectedRespSig, respSig)
	})
}
