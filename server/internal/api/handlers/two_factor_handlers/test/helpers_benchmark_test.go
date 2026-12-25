package two_factor_handlers_benchmark_test

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

func seedBenchTwoFactorUser(b *testing.B, ctx context.Context, env *test.RealBenchEnv, userID int64, passwordHash, totpSecret string, twoFactorMethod int) {
	b.Helper()
	var totpVal any
	if totpSecret != "" {
		totpVal = totpSecret
	}
	_, err := env.Postgres.ExecContext(ctx, `
		UPDATE auth.users
		SET password_hash = $1, two_factor_enabled = $2, two_factor_method = $3, totp_secret = $4
		WHERE id = $5
	`, passwordHash, twoFactorMethod > 0, twoFactorMethod, totpVal, userID)
	require.NoError(b, err)

	_, err = env.MongoDB.Collection("auth.users").UpdateOne(ctx,
		bson.M{"id": userID},
		bson.M{"$set": bson.M{
			"password_hash":      passwordHash,
			"two_factor_enabled": twoFactorMethod > 0,
			"two_factor_method":  int32(twoFactorMethod),
			"totp_secret":        totpSecret,
		}},
	)
	require.NoError(b, err)
}

func seedBenchPasskeyDB(b *testing.B, ctx context.Context, env *test.RealBenchEnv, payloads []two_factor_models.PasskeyPayload) {
	b.Helper()
	if len(payloads) == 0 {
		return
	}
	mongoDocs := make([]any, 0, len(payloads))
	for _, pk := range payloads {
		_, err := env.Postgres.ExecContext(ctx, `
			INSERT INTO auth.user_passkeys (id, user_id, credential_id, public_key, attestation_type, sign_count, device_name, transports, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
			ON CONFLICT (id) DO NOTHING
		`, pk.ID, pk.UserID, pk.CredentialID, pk.PublicKey, pk.AttestationType, pk.SignCount, pk.DeviceName, pq.Array(pk.Transports), pk.CreatedAt, pk.UpdatedAt)
		require.NoError(b, err)

		mongoDocs = append(mongoDocs, bson.D{
			{Key: "id", Value: pk.ID},
			{Key: "user_id", Value: pk.UserID},
			{Key: "credential_id", Value: pk.CredentialID},
			{Key: "public_key", Value: pk.PublicKey},
			{Key: "attestation_type", Value: pk.AttestationType},
			{Key: "device_name", Value: pk.DeviceName},
			{Key: "sign_count", Value: pk.SignCount},
			{Key: "transports", Value: pk.Transports},
			{Key: "created_at", Value: pk.CreatedAt},
			{Key: "updated_at", Value: pk.UpdatedAt},
		})
	}
	_, err := env.MongoDB.Collection("auth.user_passkeys").InsertMany(ctx, mongoDocs)
	require.NoError(b, err)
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
