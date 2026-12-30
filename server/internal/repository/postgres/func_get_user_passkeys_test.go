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

func TestFuncGetUserPasskeys(t *testing.T) {
	ctx := context.Background()

	t.Run("handles_uninitialized_database", func(t *testing.T) {
		orig := infradb.PostgresDB
		infradb.PostgresDB = nil
		defer func() { infradb.PostgresDB = orig }()

		passkeys, err := FuncGetUserPasskeys(ctx, 10)
		assert.Nil(t, passkeys)
		test.AssertDatabaseError_Postgres(t, err)
	})

	cols := []string{
		"id", "user_id", "credential_id", "public_key", "attestation_type",
		"aaguid", "sign_count", "device_name", "transports", "created_at", "updated_at",
	}
	now := domain.NowMillis()

	t.Run("returns_user_passkeys_successfully", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			assert.Contains(t, query, "auth.func_get_user_passkeys")
			require.Len(t, args, 1)
			assert.Equal(t, int64(10), args[0].Value)
			return test.NewMockRows(cols, [][]driver.Value{
				{int64(1), int64(10), "cred1", []byte("pub1"), "none", []byte("aaguid1"), int64(3), "iPhone", "{internal}", now, now},
				{int64(2), int64(10), "cred2", []byte("pub2"), "none", []byte("aaguid2"), int64(8), "YubiKey", "{usb,nfc}", now, now},
			}), nil
		}, nil)

		passkeys, err := FuncGetUserPasskeys(ctx, 10)
		require.NoError(t, err)
		require.Len(t, passkeys, 2)
		assert.Equal(t, "cred1", passkeys[0].CredentialID)
		assert.Equal(t, "iPhone", passkeys[0].DeviceName)
		assert.Equal(t, []string{"internal"}, passkeys[0].Transports)
		assert.Equal(t, "cred2", passkeys[1].CredentialID)
	})

	t.Run("handles_byte_wire_format_nulls_empty_and_quoted_transports", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(cols, [][]driver.Value{
				{int64(10), int64(10), "cred-wire", []byte("pub10"), []byte("packed"), nil, int64(1), "Key1", []byte("{internal,hybrid}"), now, now},
				{int64(11), int64(10), "cred-empty", []byte("pub11"), []byte("none"), []byte{}, int64(2), "Key2", []byte("{}"), now, now},
				{int64(12), int64(10), "cred-quoted", []byte("pub12"), "direct", []byte("aa"), int64(3), "Key3", []byte(`{"custom,transport","usb"}`), now, now},
				{int64(13), int64(10), "cred-null", []byte("pub13"), "none", nil, int64(4), "Key4", nil, now, now},
			}), nil
		}, nil)

		passkeys, err := FuncGetUserPasskeys(ctx, 10)
		require.NoError(t, err)
		require.Len(t, passkeys, 4)

		assert.Equal(t, []byte("pub10"), passkeys[0].PublicKey)
		assert.Equal(t, "packed", passkeys[0].AttestationType)
		assert.Nil(t, passkeys[0].AAGUID)
		assert.Equal(t, []string{"internal", "hybrid"}, passkeys[0].Transports)

		assert.Equal(t, []byte{}, passkeys[1].AAGUID)
		assert.Empty(t, passkeys[1].Transports)
		assert.NotNil(t, passkeys[1].Transports)

		assert.Equal(t, []string{"custom,transport", "usb"}, passkeys[2].Transports)
		assert.Nil(t, passkeys[3].Transports)
	})

	t.Run("handles_empty_passkeys", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(cols, [][]driver.Value{}), nil
		}, nil)

		passkeys, err := FuncGetUserPasskeys(ctx, 10)
		require.NoError(t, err)
		assert.NotNil(t, passkeys)
		assert.Empty(t, passkeys)
	})

	t.Run("handles_database_query_error", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New("db error")
		}, nil)

		passkeys, err := FuncGetUserPasskeys(ctx, 10)
		assert.Nil(t, passkeys)
		test.AssertDatabaseError_Postgres(t, err)
	})

	t.Run("handles_row_iteration_error", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRowsWithErr(cols, [][]driver.Value{
				{int64(1), int64(10), "cred1", []byte("pub1"), "none", []byte("aaguid1"), int64(3), "iPhone", "{internal}", now, now},
			}, numan_error.New("iter err")), nil
		}, nil)

		passkeys, err := FuncGetUserPasskeys(ctx, 10)
		assert.Nil(t, passkeys)
		test.AssertDatabaseError_Postgres(t, err)
	})
}
