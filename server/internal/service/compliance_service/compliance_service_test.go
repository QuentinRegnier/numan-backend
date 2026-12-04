package compliance_service_test

import (
	"context"
	"database/sql/driver"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVaultCryptoRoundTripTamperAndDeterministicHash(t *testing.T) {
	hexKey := "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
	vc, err := compliance_service.NewVaultCrypto(hexKey, "super-secret-pepper", 2)
	require.NoError(t, err)
	assert.Equal(t, int16(2), vc.KeyVersion())

	civil := compliance_models.CivilIdentityVaultPayload{
		UserID:    42,
		FirstName: "Alice",
		LastName:  "Dupont",
		Email:     "Alice.Dupont@Example.com",
		Phone:     "+33601020304",
	}

	enc1, kv1, err := vc.EncryptJSON(civil)
	require.NoError(t, err)
	assert.Equal(t, int16(2), kv1)

	enc2, _, err := vc.EncryptJSON(civil)
	require.NoError(t, err)
	assert.NotEqual(t, enc1, enc2, "AES-256-GCM must use a fresh random 12-byte nonce per encryption")

	var decoded compliance_models.CivilIdentityVaultPayload
	require.NoError(t, vc.DecryptJSON(enc1, &decoded))
	assert.Equal(t, civil, decoded)

	// Tampered ciphertext must fail GCM authentication
	tampered := append([]byte(nil), enc1...)
	tampered[len(tampered)-1] ^= 0xff
	assert.Error(t, vc.DecryptJSON(tampered, &decoded))

	// Wrong key must fail decryption
	otherVC, err := compliance_service.NewVaultCrypto("ffeeddccbbaa99887766554433221100ffeeddccbbaa99887766554433221100", "super-secret-pepper", 1)
	require.NoError(t, err)
	assert.Error(t, otherVC.DecryptJSON(enc1, &decoded))

	// Deterministic HMAC-SHA256 email hashing (normalized case + whitespace)
	h1 := vc.HashEmailDeterministic("  ALICE.Dupont@example.COM ")
	h2 := vc.HashEmailDeterministic("alice.dupont@example.com")
	assert.Len(t, h1, 64)
	assert.Equal(t, h1, h2)
	assert.NotEqual(t, h1, vc.HashEmailDeterministic("bob@example.com"))
}

func TestLoadVaultCryptoFromEnvStrictInRelease(t *testing.T) {
	t.Setenv("COMPLIANCE_VAULT_ENCRYPTION_KEY", "")
	t.Setenv("COMPLIANCE_HASH_PEPPER", "")
	t.Setenv("GIN_MODE", "release")

	_, err := compliance_service.LoadVaultCryptoFromEnv(context.Background())
	require.Error(t, err, "release mode must fail closed when compliance vault secrets are absent")

	t.Setenv("GIN_MODE", "test")
	vc, err := compliance_service.LoadVaultCryptoFromEnv(context.Background())
	require.NoError(t, err)
	require.NotNil(t, vc)
}

func TestRecordLCENEventEnqueuesPostgresOnly(t *testing.T) {
	test.SetupTestRedis(t)
	ctx := compliance_models.WithClientMeta(context.Background(), compliance_models.ClientMeta{
		IP:            "198.51.100.88",
		SourcePort:    55123,
		UserAgentHash: compliance_models.HashUserAgent("NumanTest/1.0"),
	})

	compliance_service.RecordLCENEvent(ctx, 1234, 5678, compliance_models.LCENActionCreate, compliance_models.LCENEntityPost, 9999)

	allShards := make([]int, redis.QueueShards)
	for i := range allShards {
		allShards[i] = i
	}
	events, err := redis.PopSmartBatchBlockingMulti(ctx, allShards, 10)
	require.NoError(t, err)
	require.Len(t, events, 1, "LCEN event should be enqueued on the Redis Write-Behind queue")

	evt := events[0]
	assert.Equal(t, redis.EntityLCENLog, evt.Type)
	assert.Equal(t, redis.ActionCreate, evt.Action)
	assert.Equal(t, redis.TargetPostgres, evt.Targets, "STRICT CNIL/COST RULE: LCEN logs must target PostgreSQL ONLY")
	assert.Zero(t, evt.Targets&redis.TargetMongo, "LCEN logs must NEVER target MongoDB L2")
}

func TestRecordVaultAccessAuditPersistsToPostgres(t *testing.T) {
	var capturedQuery string
	var capturedArgs []driver.NamedValue
	test.SetupMockDB(t, nil, func(query string, args []driver.NamedValue) (driver.Result, error) {
		capturedQuery = query
		capturedArgs = args
		return driver.RowsAffected(1), nil
	})
	ctx := compliance_models.WithClientMeta(context.Background(), compliance_models.ClientMeta{
		IP:         "10.200.0.2",
		SourcePort: 443,
	})

	err := compliance_service.RecordVaultAccessAudit(
		ctx,
		777,
		compliance_models.AuditActionExportRequisition,
		compliance_models.LCENEntityUser,
		42,
		"REQ-2026-01",
	)
	require.NoError(t, err)
	assert.True(t, strings.Contains(capturedQuery, "INSERT INTO compliance.vault_access_audit"))
	require.Len(t, capturedArgs, 8)
	assert.Equal(t, int64(777), capturedArgs[1].Value)
	assert.Equal(t, "10.200.0.2", capturedArgs[2].Value)
	assert.Equal(t, compliance_models.AuditActionExportRequisition, capturedArgs[3].Value)
	assert.Equal(t, "REQ-2026-01", capturedArgs[6].Value)
}
