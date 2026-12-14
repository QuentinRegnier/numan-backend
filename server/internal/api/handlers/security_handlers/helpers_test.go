package security_handlers_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/security_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/gin-gonic/gin"
)

func setupSecurityRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "trace-security-test")
		c.Next()
	})
	r.POST("/refresh/jwt", security_handlers.RefreshJWT)
	r.POST("/refresh/master", security_handlers.RefreshMaster)
	return r
}

func signSecurityRequest(req *http.Request, body []byte, ts, secret string) string {
	contentToSign := security.GetBodyToSign(req, body)
	stringToSign := security.BuildStringToSign(req.Method, req.URL.Path, ts, contentToSign)
	h := hmac.New(sha256.New, []byte(secret))
	_, _ = h.Write([]byte(stringToSign))
	return hex.EncodeToString(h.Sum(nil))
}

func makeTestSession(sessionID, userID int64, deviceID, masterToken, currentSecret string) auth_models.SessionsPayload {
	now := domain.NowTime().UTC()
	return auth_models.SessionsPayload{
		ID:                     sessionID,
		UserID:                 userID,
		FirebaseInstallationID: deviceID,
		MasterToken:            masterToken,
		CurrentSecret:          currentSecret,
		LastSecret:             "prev-secret-0",
		ExpiresAt:              domain.TimeToMillis(now.Add(24 * time.Hour)),
		CreatedAt:              domain.TimeToMillis(now),
	}
}

func nowTimestampStr(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("%d", domain.TimeToSeconds(domain.NowTime()))
}
