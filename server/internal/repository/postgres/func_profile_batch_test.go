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

func TestFuncCheckUserPostInteractionsBatch(t *testing.T) {
	ctx := context.Background()

	t.Run("empty input returns empty slices without DB hit", func(t *testing.T) {
		liked, saved, err := FuncCheckUserPostInteractionsBatch(ctx, 1001, nil)
		require.NoError(t, err)
		assert.Empty(t, liked)
		assert.Empty(t, saved)
	})

	t.Run("splits liked (kind=0) and saved (kind=1) post IDs in 1 query", func(t *testing.T) {
		_, cleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			assert.Contains(t, query, "content.func_check_user_post_interactions_batch")
			return test.NewMockRows(
				[]string{"kind", "post_id"},
				[][]driver.Value{
					{int64(0), int64(10)},
					{int64(0), int64(30)},
					{int64(1), int64(20)},
				},
			), nil
		}, nil)
		defer cleanup()

		liked, saved, err := FuncCheckUserPostInteractionsBatch(ctx, 1001, []int64{10, 20, 30})
		require.NoError(t, err)
		assert.Equal(t, []int64{10, 30}, liked)
		assert.Equal(t, []int64{20}, saved)
	})
}
