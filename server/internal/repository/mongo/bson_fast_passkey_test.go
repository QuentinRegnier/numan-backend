package mongo

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

func TestDecodePasskeyPayloadFast_ParityAndErrors(t *testing.T) {
	t.Run("full_document_matches_bson_unmarshal", func(t *testing.T) {
		doc := bson.D{
			{Key: "_id", Value: "ignored-oid"},
			{Key: "id", Value: int64(5001)},
			{Key: "user_id", Value: int64(42)},
			{Key: "credential_id", Value: "cred-abc-123"},
			{Key: "public_key", Value: []byte{2, 10, 20, 30, 40}},
			{Key: "attestation_type", Value: "none"},
			{Key: "aaguid", Value: []byte{1, 2, 3, 4}},
			{Key: "sign_count", Value: int64(7)},
			{Key: "device_name", Value: "MacBook Pro"},
			{Key: "transports", Value: []string{"internal", "hybrid", "custom-transport"}},
			{Key: "created_at", Value: int64(1700000001000)},
			{Key: "updated_at", Value: int64(1700000002000)},
			{Key: "last_use", Value: int64(1700000003000)},
		}
		raw, err := bson.Marshal(doc)
		require.NoError(t, err)

		var want two_factor_models.PasskeyPayload
		require.NoError(t, bson.Unmarshal(raw, &want))

		byteArena := make([]byte, 0, 128)
		strArena := make([]string, 0, 8)
		var got two_factor_models.PasskeyPayload
		require.NoError(t, decodePasskeyPayloadFast(raw, &got, &byteArena, &strArena))

		assert.Equal(t, want, got)

		// Verify full-slice cap isolation: appending to got.PublicKey or got.Transports must not mutate arena neighbors.
		assert.Equal(t, len(got.PublicKey), cap(got.PublicKey))
		assert.Equal(t, len(got.AAGUID), cap(got.AAGUID))
		assert.Equal(t, len(got.Transports), cap(got.Transports))
	})

	t.Run("null_and_empty_fields_match_bson_unmarshal", func(t *testing.T) {
		doc := bson.D{
			{Key: "id", Value: int32(9)},
			{Key: "user_id", Value: int64(100)},
			{Key: "credential_id", Value: "cred-null"},
			{Key: "public_key", Value: []byte{}},
			{Key: "attestation_type", Value: "custom-attest"},
			{Key: "aaguid", Value: nil},
			{Key: "transports", Value: []string{}},
		}
		raw, err := bson.Marshal(doc)
		require.NoError(t, err)

		var want two_factor_models.PasskeyPayload
		require.NoError(t, bson.Unmarshal(raw, &want))

		var got two_factor_models.PasskeyPayload
		require.NoError(t, decodePasskeyPayloadFast(raw, &got, nil, nil))
		assert.Equal(t, want, got)
	})

	t.Run("invalid_field_type_falls_back_and_returns_error", func(t *testing.T) {
		raw, err := bson.Marshal(bson.D{
			{Key: "id", Value: "not-an-int64"},
		})
		require.NoError(t, err)

		var got two_factor_models.PasskeyPayload
		err = decodePasskeyPayloadFast(raw, &got, nil, nil)
		assert.Error(t, err)
	})
}
