package two_factor_handlers_benchmark_test

import (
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
	"strings"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
)

func mockBenchTwoFactorDBQuery(userID int64, username, email, passwordHash, totpSecret string, twoFactorMethod int) func(string, []driver.NamedValue) (driver.Rows, error) {
	now := domain.NowTime().UTC()
	var totpVal any
	if totpSecret != "" {
		totpVal = totpSecret
	}
	return func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "func_load_sessions") {
			return test.NewMockRows(
				[]string{"id", "user_id", "master_token", "firebase_installation_id", "device_info", "ip_history", "created_at", "expires_at"},
				nil,
			), nil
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
		), nil
	}
}

func generateBenchTOTPCode(b *testing.B, base32Secret string, now time.Time) string {
	b.Helper()
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(base32Secret)
	if err != nil {
		b.Fatalf("decode totp secret: %v", err)
	}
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

func buildBenchPasskeyAssertion(b *testing.B, priv ed25519.PrivateKey, challenge string, signCount uint32) (clientDataB64, authDataB64, sigB64 string) {
	b.Helper()
	clientJSON, err := json.Marshal(map[string]string{
		"type":      "webauthn.get",
		"challenge": challenge,
		"origin":    "https://localhost",
	})
	if err != nil {
		b.Fatalf("marshal clientData: %v", err)
	}
	rpHash := sha256.Sum256([]byte("localhost"))
	authData := make([]byte, 37)
	copy(authData[:32], rpHash[:])
	authData[32] = 0x05
	binary.BigEndian.PutUint32(authData[33:37], signCount)

	clientHash := sha256.Sum256(clientJSON)
	signedPayload := append(append([]byte{}, authData...), clientHash[:]...)
	sig := ed25519.Sign(priv, signedPayload)

	return base64.RawURLEncoding.EncodeToString(clientJSON),
		base64.RawURLEncoding.EncodeToString(authData),
		base64.RawURLEncoding.EncodeToString(sig)
}

func seedBenchPasskey(b *testing.B, id, userID int64, credID string, pub ed25519.PublicKey, signCount int64) {
	b.Helper()
	ctx := context.Background()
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
	if err := object_cache_service.SetPasskeyInObjectCache(ctx, pk); err != nil {
		b.Fatalf("seed passkey: %v", err)
	}
	if err := redis.Passkeys.SetObject(ctx, fmt.Sprintf("user:%d", userID), []two_factor_models.PasskeyPayload{pk}); err != nil {
		b.Fatalf("seed passkey list: %v", err)
	}
}
