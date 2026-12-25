package postgres

import (
	"context"
	"database/sql/driver"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFuncCheckUserLikesBatch(t *testing.T) {
	ctx := context.Background()

	t.Run("empty input returns empty slice without DB hit", func(t *testing.T) {
		got, err := FuncCheckUserLikesBatch(ctx, 0, 1001, nil)
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("returns matching liked target IDs", func(t *testing.T) {
		_, cleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			assert.Contains(t, query, "content.func_check_user_likes_batch")
			return test.NewMockRows(
				[]string{"target_id"},
				[][]driver.Value{{int64(10)}, {int64(30)}},
			), nil
		}, nil)
		defer cleanup()

		got, err := FuncCheckUserLikesBatch(ctx, 0, 1001, []int64{10, 20, 30})
		require.NoError(t, err)
		assert.Equal(t, []int64{10, 30}, got)
	})
}

func TestFuncCheckSavedPostsBatch(t *testing.T) {
	ctx := context.Background()

	t.Run("empty input returns empty slice without DB hit", func(t *testing.T) {
		got, err := FuncCheckSavedPostsBatch(ctx, 1001, nil)
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("returns matching saved post IDs", func(t *testing.T) {
		_, cleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			assert.Contains(t, query, "content.func_check_saved_posts_batch")
			return test.NewMockRows(
				[]string{"post_id"},
				[][]driver.Value{{int64(20)}},
			), nil
		}, nil)
		defer cleanup()

		got, err := FuncCheckSavedPostsBatch(ctx, 1001, []int64{10, 20, 30})
		require.NoError(t, err)
		assert.Equal(t, []int64{20}, got)
	})
}
