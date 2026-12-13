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

func TestFuncClaimMediaForHardDelete(t *testing.T) {
	ctx := context.Background()

	t.Run("handles_uninitialized_database", func(t *testing.T) {
		orig := infradb.PostgresDB
		infradb.PostgresDB = nil
		defer func() { infradb.PostgresDB = orig }()

		results, err := FuncClaimMediaForHardDelete(ctx, 1000, 900, 1000, 800, 700, 500, 100)
		assert.Nil(t, results)
		test.AssertDatabaseError_Postgres(t, err)
	})

	cols := []string{"id", "blob_id", "storage_path"}

	t.Run("claims_eligible_media_with_dynamic_cutoffs", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			assert.Contains(t, query, "content.func_claim_media_for_hard_delete($1, $2, $3, $4, $5, $6, $7)")
			require.Len(t, args, 7)
			assert.Equal(t, int64(10000), args[0].Value)
			assert.Equal(t, int64(9000), args[1].Value)
			assert.Equal(t, int64(10000), args[2].Value)
			assert.Equal(t, int64(8000), args[3].Value)
			assert.Equal(t, int64(7000), args[4].Value)
			assert.Equal(t, int64(6000), args[5].Value)
			assert.Equal(t, int64(150), args[6].Value)
			return test.NewMockRows(cols, [][]driver.Value{
				{int64(10), int64(0), "users/1/orphan1.avif"},
				{int64(20), int64(501), "blobs/v1/aa/bb/hash.avif"},
			}), nil
		}, nil)

		results, err := FuncClaimMediaForHardDelete(ctx, 10000, 9000, 10000, 8000, 7000, 6000, 150)
		require.NoError(t, err)
		require.Len(t, results, 2)
		assert.Equal(t, int64(10), results[0].ID)
		assert.Equal(t, int64(0), results[0].BlobID)
		assert.Equal(t, "users/1/orphan1.avif", results[0].StoragePath)
		assert.Equal(t, int64(20), results[1].ID)
		assert.Equal(t, int64(501), results[1].BlobID)
	})

	t.Run("handles_empty_results", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(cols, [][]driver.Value{}), nil
		}, nil)

		results, err := FuncClaimMediaForHardDelete(ctx, 1000, 900, 1000, 800, 700, 500, 0)
		require.NoError(t, err)
		assert.NotNil(t, results)
		assert.Empty(t, results)
	})

	t.Run("handles_database_query_error", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New("db failure")
		}, nil)

		results, err := FuncClaimMediaForHardDelete(ctx, 1000, 900, 1000, 800, 700, 500, 50)
		assert.Nil(t, results)
		test.AssertDatabaseError_Postgres(t, err)
	})

	t.Run("handles_row_iteration_error", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRowsWithErr(cols, [][]driver.Value{{int64(10), int64(0), "users/1/orphan.avif"}}, numan_error.New("iter err")), nil
		}, nil)

		results, err := FuncClaimMediaForHardDelete(ctx, 1000, 900, 1000, 800, 700, 500, 50)
		assert.Nil(t, results)
		test.AssertDatabaseError_Postgres(t, err)
	})
}

func TestFuncConfirmMediaHardDelete(t *testing.T) {
	ctx := context.Background()

	t.Run("empty_ids_returns_zero_without_db_call", func(t *testing.T) {
		deleted, err := FuncConfirmMediaHardDelete(ctx, nil)
		require.NoError(t, err)
		assert.Equal(t, int64(0), deleted)
	})

	t.Run("handles_uninitialized_database", func(t *testing.T) {
		orig := infradb.PostgresDB
		infradb.PostgresDB = nil
		defer func() { infradb.PostgresDB = orig }()

		deleted, err := FuncConfirmMediaHardDelete(ctx, []int64{10, 20})
		assert.Equal(t, int64(0), deleted)
		test.AssertDatabaseError_Postgres(t, err)
	})

	t.Run("confirms_deleted_ids_successfully", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			assert.Contains(t, query, "content.func_confirm_media_hard_delete($1)")
			require.Len(t, args, 1)
			return test.NewMockRows([]string{"func_confirm_media_hard_delete"}, [][]driver.Value{{int64(2)}}), nil
		}, nil)

		deleted, err := FuncConfirmMediaHardDelete(ctx, []int64{10, 20})
		require.NoError(t, err)
		assert.Equal(t, int64(2), deleted)
	})

	t.Run("handles_database_error", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New("confirm failure")
		}, nil)

		deleted, err := FuncConfirmMediaHardDelete(ctx, []int64{10})
		assert.Equal(t, int64(0), deleted)
		test.AssertDatabaseError_Postgres(t, err)
	})
}
