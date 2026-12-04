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

func TestFuncLoadPosts(t *testing.T) {
	ctx := context.Background()

	t.Run("handles_uninitialized_database", func(t *testing.T) {
		orig := infradb.PostgresDB
		infradb.PostgresDB = nil
		defer func() { infradb.PostgresDB = orig }()

		posts, err := FuncLoadPosts(ctx, []int64{1, 2}, 10, 0)
		assert.Nil(t, posts)
		test.AssertDatabaseError_Postgres(t, err)
	})

	cols := []string{
		"id", "user_id", "content", "hashtags", "indirect_hashtags", "identifiers",
		"media_ids", "visibility", "priority_level", "location", "created_at",
		"updated_at", "like_count", "comment_count", "view_count", "report_count",
		"has_media", "vector", "vector_version", "telemetry_dwell_sum", "telemetry_dwell_sq", "telemetry_clicks",
	}
	now := domain.NowMillis()

	t.Run("returns_posts_successfully", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			assert.Contains(t, query, "content.func_load_posts")
			require.Len(t, args, 3)
			assert.Equal(t, int64(10), args[1].Value)
			assert.Equal(t, int64(0), args[2].Value)
			return test.NewMockRows(cols, [][]driver.Value{
				{
					int64(101), int64(202), "Loaded post", "{tag}", "{}", "{}",
					"{}", 1, 0, nil, now,
					now, 2, 0, 10, 0,
					false, "{}", 1, float64(0), float64(0), 0,
				},
			}), nil
		}, nil)

		posts, err := FuncLoadPosts(ctx, []int64{101}, 10, 0)
		require.NoError(t, err)
		require.Len(t, posts, 1)
		assert.Equal(t, int64(101), posts[0].ID)
		assert.Equal(t, "Loaded post", posts[0].Content)
	})

	t.Run("passes_nil_when_post_ids_slice_is_empty", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			require.Len(t, args, 3)
			assert.Nil(t, args[0].Value)
			return test.NewMockRows(cols, [][]driver.Value{}), nil
		}, nil)

		posts, err := FuncLoadPosts(ctx, []int64{}, 10, 0)
		require.NoError(t, err)
		assert.NotNil(t, posts)
		assert.Empty(t, posts)
	})

	t.Run("handles_database_query_error", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New("db failure")
		}, nil)

		posts, err := FuncLoadPosts(ctx, []int64{101}, 10, 0)
		assert.Nil(t, posts)
		test.AssertDatabaseError_Postgres(t, err)
	})
}
