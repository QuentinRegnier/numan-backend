package postgres

import (
	"context"
	"database/sql/driver"
	"testing"

	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFuncConversationContainsMedia(t *testing.T) {
	ctx := context.Background()

	t.Run("handles_uninitialized_database", func(t *testing.T) {
		orig := infradb.PostgresDB
		infradb.PostgresDB = nil
		defer func() { infradb.PostgresDB = orig }()

		ok, err := FuncConversationContainsMedia(ctx, 100, 500, 0)
		assert.False(t, ok)
		test.AssertDatabaseError_Postgres(t, err)
	})

	t.Run("returns_true_when_media_belongs_to_conversation", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			assert.Contains(t, query, "messaging.func_conversation_contains_media")
			require.Len(t, args, 3)
			assert.Equal(t, int64(100), args[0].Value)
			assert.Equal(t, int64(500), args[1].Value)
			assert.Equal(t, int64(0), args[2].Value)
			return test.NewMockRows([]string{"exists"}, [][]driver.Value{{true}}), nil
		}, nil)

		ok, err := FuncConversationContainsMedia(ctx, 100, 500, 0)
		require.NoError(t, err)
		assert.True(t, ok)
	})

	t.Run("returns_false_when_media_not_in_conversation", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			assert.Contains(t, query, "messaging.func_conversation_contains_media")
			require.Len(t, args, 3)
			assert.Equal(t, int64(100), args[0].Value)
			assert.Equal(t, int64(999), args[1].Value)
			assert.Equal(t, int64(42), args[2].Value)
			return test.NewMockRows([]string{"exists"}, [][]driver.Value{{false}}), nil
		}, nil)

		ok, err := FuncConversationContainsMedia(ctx, 100, 999, 42)
		require.NoError(t, err)
		assert.False(t, ok)
	})
}
