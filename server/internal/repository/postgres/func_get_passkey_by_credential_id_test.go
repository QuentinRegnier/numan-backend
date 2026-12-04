package postgres

import (
	"context"
	"database/sql/driver"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFuncGetPasskeyByCredentialID(t *testing.T) {
	ctx := context.Background()

	t.Run("handles_uninitialized_database", func(t *testing.T) {
		orig := infradb.PostgresDB
		infradb.PostgresDB = nil
		defer func() { infradb.PostgresDB = orig }()

		p, err := FuncGetPasskeyByCredentialID(ctx, "cred123")
		assert.Empty(t, p.ID)
		test.AssertDatabaseError_Postgres(t, err)
	})

	cols := []string{
		"id", "user_id", "credential_id", "public_key", "attestation_type",
		"aaguid", "sign_count", "device_name", "transports", "created_at", "updated_at",
	}
	now := domain.NowMillis()

	t.Run("returns_passkey_successfully", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			assert.Contains(t, query, "auth.func_get_passkey_by_credential_id")
			require.Len(t, args, 1)
			assert.Equal(t, "cred123", args[0].Value)
			return test.NewMockRows(cols, [][]driver.Value{
				{int64(1), int64(10), "cred123", []byte("pubkey"), "none", []byte("aaguid"), int64(5), "MacBook", "{usb,ble}", now, now},
			}), nil
		}, nil)

		p, err := FuncGetPasskeyByCredentialID(ctx, "cred123")
		require.NoError(t, err)
		assert.Equal(t, int64(1), p.ID)
		assert.Equal(t, int64(10), p.UserID)
		assert.Equal(t, "cred123", p.CredentialID)
		assert.Equal(t, []byte("pubkey"), p.PublicKey)
		assert.Equal(t, int64(5), p.SignCount)
		assert.Equal(t, "MacBook", p.DeviceName)
		assert.Equal(t, []string{"usb", "ble"}, p.Transports)
	})

	t.Run("handles_no_rows_returning_empty_payload_and_nil_error", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(cols, [][]driver.Value{}), nil
		}, nil)

		p, err := FuncGetPasskeyByCredentialID(ctx, "unknown")
		require.NoError(t, err)
		assert.Empty(t, p.ID)
	})

	t.Run("handles_database_query_error", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New("query error")
		}, nil)

		p, err := FuncGetPasskeyByCredentialID(ctx, "cred123")
		assert.Empty(t, p.ID)
		test.AssertDatabaseError_Postgres(t, err)
	})
}
