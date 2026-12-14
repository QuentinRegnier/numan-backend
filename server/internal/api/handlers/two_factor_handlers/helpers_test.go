package two_factor_handlers_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"database/sql/driver"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/two_factor_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func setupTwoFactorRouter(callerID any) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "trace-2fa-test")
		if callerID != nil {
			c.Set("userID", callerID)
		}
		c.Next()
	})
	r.POST("/auth/2fa/setup", two_factor_handlers.SetupTwoFactorHandler)
	r.POST("/auth/2fa/confirm", two_factor_handlers.ConfirmTwoFactorSetupHandler)
	r.POST("/auth/2fa/disable", two_factor_handlers.DisableTwoFactorHandler)
	r.GET("/auth/passkeys", two_factor_handlers.GetPasskeysHandler)
	r.DELETE("/auth/passkeys", two_factor_handlers.DeletePasskeyHandler)
	r.POST("/verify-2fa/email/send", two_factor_handlers.SendTwoFactorEmailCodeHandler)
	r.POST("/verify-2fa/email", two_factor_handlers.VerifyTwoFactorEmailHandler)
	r.POST("/verify-2fa/totp", two_factor_handlers.VerifyTwoFactorTOTPHandler)
	r.POST("/verify-2fa/passkey", two_factor_handlers.VerifyTwoFactorPasskeyHandler)
	return r
}

func performTwoFactorRequest(r *gin.Engine, method, path string, body any) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		if s, ok := body.(string); ok {
			buf.WriteString(s)
		} else {
			_ = json.NewEncoder(&buf).Encode(body)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func mockTwoFactorUserRows(userID int64, username, email, passwordHash, totpSecret string, twoFactorMethod int) driver.Rows {
	now := domain.NowTime().UTC()
	var totpVal any
	if totpSecret != "" {
		totpVal = totpSecret
	}
	return test.NewMockRows(
		[]string{
			"id", "username", "email", "email_verified", "phone", "phone_verified",
			"password_hash", "first_name", "last_name", "birthdate", "sex", "bio",
			"profile_picture_id", "grade", "location", "school", "work", "badges",
			"desactivated", "banned", "ban_reason", "ban_expires_at", "created_at", "updated_at",
			"two_factor_enabled", "two_factor_method", "totp_secret", "trust_score", "last_infraction_at",
		},
		[][]driver.Value{{
			userID, username, email, true, "+33612345678", true,
			passwordHash, "Alice", "Dupont", "2000-01-01T00:00:00Z", 1, "Bio",
			nil, 0, "Paris", nil, nil, "{}",
			false, false, nil, nil, now, now,
			twoFactorMethod > 0, twoFactorMethod, totpVal, 0.85, int64(0),
		}},
	)
}

func mockTwoFactorDBQuery(userID int64, username, email, passwordHash, totpSecret string, twoFactorMethod int) func(string, []driver.NamedValue) (driver.Rows, error) {
	return func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "func_load_sessions") {
			return test.NewMockRows(
				[]string{"id", "user_id", "master_token", "firebase_installation_id", "device_info", "ip_history", "created_at", "expires_at"},
				nil,
			), nil
		}
		return mockTwoFactorUserRows(userID, username, email, passwordHash, totpSecret, twoFactorMethod), nil
	}
}

func generateTestTOTPCode(t *testing.T, base32Secret string, now time.Time) string {
	t.Helper()
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(base32Secret)
	require.NoError(t, err)
	counter := uint64(domain.TimeToSeconds(now.UTC()) / 30)
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], counter)
	mac := hmac.New(sha1.New, key)
	_, _ = mac.Write(buf[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	code := (uint32(sum[offset]&0x7f) << 24) |
		(uint32(sum[offset+1]) << 16) |
		(uint32(sum[offset+2]) << 8) |
		uint32(sum[offset+3])
	return fmt.Sprintf("%06d", code%1000000)
}

func buildTestPasskeyAssertion(t *testing.T, priv ed25519.PrivateKey, challenge string, signCount uint32) (clientDataB64, authDataB64, sigB64 string) {
	t.Helper()
	clientJSON, err := json.Marshal(map[string]string{
		"type":      "webauthn.get",
		"challenge": challenge,
		"origin":    "https://localhost",
	})
	require.NoError(t, err)

	rpHash := sha256.Sum256([]byte("localhost"))
	authData := make([]byte, 37)
	copy(authData[:32], rpHash[:])
	authData[32] = 0x05 // UP | UV
	binary.BigEndian.PutUint32(authData[33:37], signCount)

	clientHash := sha256.Sum256(clientJSON)
	signedPayload := append(append([]byte{}, authData...), clientHash[:]...)
	sig := ed25519.Sign(priv, signedPayload)

	return base64.RawURLEncoding.EncodeToString(clientJSON),
		base64.RawURLEncoding.EncodeToString(authData),
		base64.RawURLEncoding.EncodeToString(sig)
}

func seedTestPasskey(t *testing.T, id, userID int64, credID string, pub ed25519.PublicKey, signCount int64) two_factor_models.PasskeyPayload {
	t.Helper()
	now := domain.NowMillis()
	pk := two_factor_models.PasskeyPayload{
		ID:              id,
		UserID:          userID,
		CredentialID:    credID,
		PublicKey:       append([]byte{2}, pub...),
		AttestationType: "none",
		SignCount:       signCount,
		DeviceName:      "MacBook Pro",
		Transports:      []string{"internal"},
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	require.NoError(t, object_cache_service.SetPasskeyInObjectCache(context.Background(), pk))
	require.NoError(t, redis.Passkeys.SetObject(context.Background(), fmt.Sprintf("user:%d", userID), []two_factor_models.PasskeyPayload{pk}))
	return pk
}
