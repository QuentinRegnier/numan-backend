package websocket

import (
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

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/realtime_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func computeWSTestHMAC(t *testing.T, secret, stringToSign string) string {
	t.Helper()
	h := hmac.New(sha256.New, []byte(secret))
	_, err := h.Write([]byte(stringToSign))
	require.NoError(t, err)
	return hex.EncodeToString(h.Sum(nil))
}

func TestRouter_SanitizesInternalErrors(t *testing.T) {
	c := &client{
		UserID:   77,
		DeviceID: "secret-device-id-do-not-leak",
		Send:     make(chan []byte, 4),
	}

	t.Run("AppError sends only safe public message and hides internal cause", func(t *testing.T) {
		internalCause := numan_error.New("pq: password authentication failed for user postgres")
		appErr := numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Payload invalide.", internalCause)

		c.respondWithRouteError(context.Background(), "req-1", "message.create", appErr)

		raw := <-c.Send
		var resp realtime_models.WSEnvelope
		require.NoError(t, json.Unmarshal(raw, &resp))
		assert.Equal(t, "command.ack", resp.EventType)
		assert.Equal(t, realtime_models.WSModeAck, resp.Mode)
		assert.Equal(t, realtime_models.WSSchemaVersionV1, resp.SchemaVersion)
		assert.Equal(t, "req-1", resp.RequestID)
		assert.Equal(t, realtime_models.WSStatusError, resp.Status)
		assert.Equal(t, "Payload invalide.", resp.ErrorMessage)
		assert.NotContains(t, string(raw), "password authentication failed")
		assert.NotContains(t, string(raw), c.DeviceID)
	})

	t.Run("raw non-AppError sends generic internal message and hides raw details", func(t *testing.T) {
		rawErr := numan_error.New("redis tcp dial 10.0.0.42:6379 refused")

		c.respondWithRouteError(context.Background(), "req-2", "ping", rawErr)

		raw := <-c.Send
		var resp realtime_models.WSEnvelope
		require.NoError(t, json.Unmarshal(raw, &resp))
		assert.Equal(t, realtime_models.WSModeAck, resp.Mode)
		assert.Equal(t, realtime_models.WSStatusError, resp.Status)
		assert.Equal(t, numan_error.NewInternal(nil).Message, resp.ErrorMessage)
		assert.NotContains(t, string(raw), "10.0.0.42")
		assert.NotContains(t, string(raw), "redis tcp")
	})
}

func TestRouter_ZeroTrustHMACAndPing(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	const (
		userID   = int64(888)
		deviceID = "ws-device-secret-42"
		secret   = "ws-ratchet-secret-xyz"
	)

	require.NoError(t, cache_service.SetSessionInCache(ctx, auth_models.SessionsPayload{
		ID:                     3001,
		UserID:                 userID,
		FirebaseInstallationID: deviceID,
		CurrentSecret:          secret,
	}))

	c := &client{
		UserID:   userID,
		DeviceID: deviceID,
		Send:     make(chan []byte, 4),
	}

	t.Run("invalid timestamp rejected", func(t *testing.T) {
		frame, err := json.Marshal(wsRequest{
			RequestID: "r-ts",
			Action:    "ping",
			Payload:   json.RawMessage(`{}`),
			Timestamp: "not-an-int",
			Signature: "abc",
		})
		require.NoError(t, err)

		c.route(frame)
		var resp realtime_models.WSEnvelope
		require.NoError(t, json.Unmarshal(<-c.Send, &resp))
		assert.Equal(t, realtime_models.WSStatusError, resp.Status)
		assert.Equal(t, "Timestamp invalide", resp.ErrorMessage)
	})

	t.Run("invalid HMAC rejected without leaking secret", func(t *testing.T) {
		ts := strconv.FormatInt(domain.TimeToSeconds(domain.NowTime()), 10)
		frame, err := json.Marshal(wsRequest{
			RequestID: "r-hmac",
			Action:    "ping",
			Payload:   json.RawMessage(`{}`),
			Timestamp: ts,
			Signature: "bad-signature",
		})
		require.NoError(t, err)

		c.route(frame)
		raw := <-c.Send
		var resp realtime_models.WSEnvelope
		require.NoError(t, json.Unmarshal(raw, &resp))
		assert.Equal(t, realtime_models.WSStatusError, resp.Status)
		assert.Equal(t, "Signature HMAC invalide", resp.ErrorMessage)
		assert.NotContains(t, string(raw), secret)
		assert.NotContains(t, string(raw), deviceID)
	})

	t.Run("valid HMAC ping succeeds and marks user online", func(t *testing.T) {
		ts := strconv.FormatInt(domain.TimeToSeconds(domain.NowTime()), 10)
		payload := json.RawMessage(`{}`)
		sig := computeWSTestHMAC(t, secret, fmt.Sprintf("%s|%s|%s", "ping", ts, string(payload)))

		frame, err := json.Marshal(wsRequest{
			RequestID: "r-ping",
			Action:    "ping",
			Payload:   payload,
			Timestamp: ts,
			Signature: sig,
		})
		require.NoError(t, err)

		c.route(frame)
		var resp realtime_models.WSEnvelope
		require.NoError(t, json.Unmarshal(<-c.Send, &resp))
		assert.Equal(t, realtime_models.WSStatusOK, resp.Status)
		assert.Equal(t, realtime_models.WSModeAck, resp.Mode)
		assert.True(t, cache_service.IsUserOnline(ctx, userID))
	})
}

func TestServeWS_ContextValidationAndHubGuard(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("missing userID returns 401 USER_NOT_IDENTIFIED", func(t *testing.T) {
		r := gin.New()
		r.GET("/ws", ServeWS)

		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ws", nil))
		assert.Equal(t, http.StatusUnauthorized, w.Code)
		assert.Contains(t, w.Body.String(), numan_error.CodeUserIsNotIdentified)
	})

	t.Run("non-string firebaseInstallationID returns 401 MISSING_DEVICE_ID without panic", func(t *testing.T) {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set("userID", int64(42))
			c.Set("firebaseInstallationID", 12345) // wrong type must not panic
			c.Next()
		})
		r.GET("/ws", ServeWS)

		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ws", nil))
		assert.Equal(t, http.StatusUnauthorized, w.Code)
		assert.Contains(t, w.Body.String(), "MISSING_DEVICE_ID")
	})

	t.Run("nil globalHub returns 503 SERVICE_UNAVAILABLE", func(t *testing.T) {
		globalHubMu.Lock()
		prevHub := globalHub
		globalHub = nil
		globalHubMu.Unlock()
		t.Cleanup(func() {
			globalHubMu.Lock()
			globalHub = prevHub
			globalHubMu.Unlock()
		})

		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set("userID", int64(42))
			c.Set("firebaseInstallationID", "valid-device")
			c.Next()
		})
		r.GET("/ws", ServeWS)

		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ws", nil))
		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		assert.Contains(t, w.Body.String(), numan_error.CodeServiceUnavailable)
	})
}
