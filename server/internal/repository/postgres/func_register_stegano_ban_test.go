package postgres

import (
	"context"
	"database/sql/driver"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFuncRegisterSteganoBan(t *testing.T) {
	ctx := context.Background()

	t.Run("handles_uninitialized_database", func(t *testing.T) {
		orig := infradb.PostgresDB
		infradb.PostgresDB = nil
		defer func() { infradb.PostgresDB = orig }()

		err := FuncRegisterSteganoBan(ctx, 1, "A:1", "reason", 10, "ehash", "phash", 99999)
		test.AssertDatabaseError_Postgres(t, err)
	})

	t.Run("registers_stegano_ban_with_identity_hashes_and_expiry", func(t *testing.T) {
		test.SetupMockDB(t, nil, func(query string, args []driver.NamedValue) (driver.Result, error) {
			assert.Contains(t, query, "moderation.func_register_stegano_ban")
			require.Len(t, args, 7)
			assert.Equal(t, int64(77), args[0].Value)
			assert.Equal(t, "A:77", args[1].Value)
			assert.Equal(t, "Non-consenti", args[2].Value)
			assert.Equal(t, int64(500), args[3].Value)
			assert.Equal(t, "email-hmac-hex", args[4].Value)
			assert.Equal(t, "phone-hmac-hex", args[5].Value)
			assert.Equal(t, int64(1893456000000), args[6].Value)
			return driver.RowsAffected(1), nil
		})

		err := FuncRegisterSteganoBan(ctx, 77, "A:77", "Non-consenti", 500, "email-hmac-hex", "phone-hmac-hex", 1893456000000)
		require.NoError(t, err)
	})

	t.Run("registers_stegano_ban_without_optional_fields", func(t *testing.T) {
		test.SetupMockDB(t, nil, func(query string, args []driver.NamedValue) (driver.Result, error) {
			assert.Contains(t, query, "moderation.func_register_stegano_ban")
			require.Len(t, args, 7)
			assert.Equal(t, int64(88), args[0].Value)
			assert.Nil(t, args[3].Value)
			assert.Nil(t, args[4].Value)
			assert.Nil(t, args[5].Value)
			assert.Nil(t, args[6].Value)
			return driver.RowsAffected(1), nil
		})

		err := FuncRegisterSteganoBan(ctx, 88, "A:88", "Fuite de média", 0, "", "", 0)
		require.NoError(t, err)
	})

	t.Run("handles_database_exec_error", func(t *testing.T) {
		test.SetupMockDB(t, nil, func(query string, args []driver.NamedValue) (driver.Result, error) {
			return nil, numan_error.New("exec failed")
		})

		err := FuncRegisterSteganoBan(ctx, 77, "A:77", "Raison", 500, "e", "p", 12345)
		test.AssertDatabaseError_Postgres(t, err)
	})
}
