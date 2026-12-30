package mongo_test

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestMongoLoadUserPasskeys(t *testing.T) {
	defer test.ResetCollections()

	ctx := context.Background()

	// 1. mongo.Passkeys is nil
	mongo.Passkeys = nil
	passkeys, err := mongo.MongoLoadUserPasskeys(ctx, 42)
	assert.Nil(t, passkeys)
	test.AssertDatabaseError_Mongo(t, err)

	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))

	// 2. DB error
	mt.Run("DB error", func(mt *mtest.T) {
		mongo.Passkeys = test.NewMockCollection(mt, "passkeys", nil)
		mt.AddMockResponses(mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 96, Message: "failed"}))

		passkeys, err := mongo.MongoLoadUserPasskeys(ctx, 42)
		assert.Nil(mt, passkeys)
		test.AssertDatabaseError_Mongo(mt, err)
	})

	// 3. Empty result
	mt.Run("Empty result", func(mt *mtest.T) {
		mongo.Passkeys = test.NewMockCollection(mt, "passkeys", nil)
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.passkeys", mtest.FirstBatch))

		passkeys, err := mongo.MongoLoadUserPasskeys(ctx, 42)
		require.NoError(mt, err)
		assert.NotNil(mt, passkeys)
		assert.Empty(mt, passkeys)
	})

	// 4. Deserialization error
	mt.Run("Deserialization error", func(mt *mtest.T) {
		mongo.Passkeys = test.NewMockCollection(mt, "passkeys", nil)
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.passkeys", mtest.FirstBatch, bson.D{
			{Key: "id", Value: "invalid_id_not_int64"},
		}))

		passkeys, err := mongo.MongoLoadUserPasskeys(ctx, 42)
		assert.Nil(mt, passkeys)
		test.AssertDatabaseError_Mongo(mt, err)
	})

	// 5. Success (single + multi-passkey full field parity & arena isolation)
	mt.Run("Success", func(mt *mtest.T) {
		mongo.Passkeys = test.NewMockCollection(mt, "passkeys", nil)
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.passkeys", mtest.FirstBatch,
			bson.D{
				{Key: "id", Value: int64(1)},
				{Key: "user_id", Value: int64(42)},
				{Key: "credential_id", Value: "cred-xyz"},
				{Key: "public_key", Value: []byte{2, 1, 2, 3}},
				{Key: "attestation_type", Value: "none"},
				{Key: "aaguid", Value: []byte{9, 9}},
				{Key: "sign_count", Value: int64(5)},
				{Key: "device_name", Value: "MacBook Pro"},
				{Key: "transports", Value: []string{"internal", "hybrid"}},
				{Key: "created_at", Value: int64(1700000002000)},
				{Key: "updated_at", Value: int64(1700000002000)},
			},
			bson.D{
				{Key: "id", Value: int64(2)},
				{Key: "user_id", Value: int64(42)},
				{Key: "credential_id", Value: "cred-abc"},
				{Key: "public_key", Value: []byte{2, 4, 5, 6}},
				{Key: "attestation_type", Value: "packed"},
				{Key: "sign_count", Value: int64(1)},
				{Key: "device_name", Value: "YubiKey"},
				{Key: "transports", Value: []string{"usb", "nfc"}},
				{Key: "created_at", Value: int64(1700000001000)},
				{Key: "updated_at", Value: int64(1700000001000)},
			},
		))

		passkeys, err := mongo.MongoLoadUserPasskeys(ctx, 42)
		require.NoError(mt, err)
		require.Len(mt, passkeys, 2)
		assert.Equal(mt, int64(1), passkeys[0].ID)
		assert.Equal(mt, "cred-xyz", passkeys[0].CredentialID)
		assert.Equal(mt, []byte{2, 1, 2, 3}, passkeys[0].PublicKey)
		assert.Equal(mt, "none", passkeys[0].AttestationType)
		assert.Equal(mt, []byte{9, 9}, passkeys[0].AAGUID)
		assert.Equal(mt, []string{"internal", "hybrid"}, passkeys[0].Transports)

		assert.Equal(mt, int64(2), passkeys[1].ID)
		assert.Equal(mt, "cred-abc", passkeys[1].CredentialID)
		assert.Equal(mt, []byte{2, 4, 5, 6}, passkeys[1].PublicKey)
		assert.Equal(mt, "packed", passkeys[1].AttestationType)
		assert.Nil(mt, passkeys[1].AAGUID)
		assert.Equal(mt, []string{"usb", "nfc"}, passkeys[1].Transports)
	})
}
