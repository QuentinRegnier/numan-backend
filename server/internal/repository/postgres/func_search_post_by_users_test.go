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

func TestFuncSearchPostIDsByUsers(t *testing.T) {
	ctx := context.Background()

	t.Run("returns_empty_slice_when_user_ids_is_empty", func(t *testing.T) {
		ids, err := FuncSearchPostIDsByUsers(ctx, []int64{}, 0, 0, 10)
		require.NoError(t, err)
		assert.NotNil(t, ids)
		assert.Empty(t, ids)
	})

	t.Run("handles_uninitialized_database", func(t *testing.T) {
		orig := infradb.PostgresDB
		infradb.PostgresDB = nil
		defer func() { infradb.PostgresDB = orig }()

		ids, err := FuncSearchPostIDsByUsers(ctx, []int64{1, 2}, 0, 0, 10)
		assert.Nil(t, ids)
		test.AssertDatabaseError_Postgres(t, err)
	})

	cols := []string{"id"}

	t.Run("returns_search_ids_by_users_successfully", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			assert.Contains(t, query, "content.func_search_post_ids_by_users")
			require.Len(t, args, 4)
			assert.Equal(t, int64(1), args[1].Value)
			assert.Equal(t, int64(0), args[2].Value)
			assert.Equal(t, int64(10), args[3].Value)
			return test.NewMockRows(cols, [][]driver.Value{
				{int64(801)},
				{int64(802)},
			}), nil
		}, nil)

		ids, err := FuncSearchPostIDsByUsers(ctx, []int64{10, 20}, 1, 0, 10)
		require.NoError(t, err)
		assert.Equal(t, []int64{801, 802}, ids)
	})

	t.Run("handles_empty_search_results", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(cols, [][]driver.Value{}), nil
		}, nil)

		ids, err := FuncSearchPostIDsByUsers(ctx, []int64{10}, 0, 0, 10)
		require.NoError(t, err)
		assert.NotNil(t, ids)
		assert.Empty(t, ids)
	})

	t.Run("handles_database_query_error", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New("db query error")
		}, nil)

		ids, err := FuncSearchPostIDsByUsers(ctx, []int64{10}, 0, 0, 10)
		assert.Nil(t, ids)
		test.AssertDatabaseError_Postgres(t, err)
	})

	t.Run("handles_row_iteration_error", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRowsWithErr(cols, [][]driver.Value{{int64(801)}}, numan_error.New("iter err")), nil
		}, nil)

		ids, err := FuncSearchPostIDsByUsers(ctx, []int64{10}, 0, 0, 10)
		assert.Nil(t, ids)
		test.AssertDatabaseError_Postgres(t, err)
	})
}
