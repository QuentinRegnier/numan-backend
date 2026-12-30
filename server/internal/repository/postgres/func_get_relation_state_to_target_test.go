package postgres_test

import (
	"context"
	"database/sql/driver"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFuncGetRelationStatesToTargetBatch(t *testing.T) {
	ctx := context.Background()

	t.Run("empty_caller_ids", func(t *testing.T) {
		got, err := postgres.FuncGetRelationStatesToTargetBatch(ctx, nil, 99)
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("handles_uninitialized_database", func(t *testing.T) {
		orig := infradb.PostgresDB
		origRead := infradb.PostgresReadDB
		infradb.PostgresDB = nil
		infradb.PostgresReadDB = nil
		defer func() {
			infradb.PostgresDB = orig
			infradb.PostgresReadDB = origRead
		}()

		got, err := postgres.FuncGetRelationStatesToTargetBatch(ctx, []int64{10, 20}, 99)
		assert.Nil(t, got)
		test.AssertDatabaseError_Postgres(t, err)
	})

	t.Run("returns_states_map", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			assert.Contains(t, query, "r.secondary_id = $1")
			assert.Contains(t, query, "r.primary_id = ANY($2)")
			require.Len(t, args, 2)
			assert.Equal(t, int64(99), args[0].Value)
			return test.NewMockRows(
				[]string{"primary_id", "state"},
				[][]driver.Value{
					{int64(10), int64(2)},
					{int64(20), int64(-1)},
				},
			), nil
		}, nil)

		got, err := postgres.FuncGetRelationStatesToTargetBatch(ctx, []int64{10, 20, 30}, 99)
		require.NoError(t, err)
		assert.Equal(t, map[int64]int{10: 2, 20: -1}, got)
	})

	t.Run("returns_structured_error_on_query_failure", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New("connection reset")
		}, nil)

		got, err := postgres.FuncGetRelationStatesToTargetBatch(ctx, []int64{10, 20}, 99)
		assert.Nil(t, got)
		test.AssertDatabaseError_Postgres(t, err)
	})
}
