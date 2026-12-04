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

func TestFuncLoadUserSessionsView(t *testing.T) {
	ctx := context.Background()

	t.Run("handles_uninitialized_database", func(t *testing.T) {
		orig := infradb.PostgresDB
		infradb.PostgresDB = nil
		defer func() { infradb.PostgresDB = orig }()

		sessions, err := FuncLoadUserSessionsView(ctx, 10)
		assert.Nil(t, sessions)
		test.AssertDatabaseError_Postgres(t, err)
	})

	cols := []string{"id", "device_info", "ip_history", "created_at", "expires_at"}
	now := domain.NowMillis()
	future := now + 3600000

	t.Run("returns_session_views_successfully", func(t *testing.T) {
		devJSON := `{"browser":"Chrome"}`
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			assert.Contains(t, query, "auth.func_get_active_sessions_view")
			require.Len(t, args, 1)
			assert.Equal(t, int64(10), args[0].Value)
			return test.NewMockRows(cols, [][]driver.Value{
				{int64(1), []byte(devJSON), "{192.168.1.1}", now, future},
			}), nil
		}, nil)

		sessions, err := FuncLoadUserSessionsView(ctx, 10)
		require.NoError(t, err)
		require.Len(t, sessions, 1)
		assert.Equal(t, int64(1), sessions[0].ID)
		assert.Equal(t, "Chrome", sessions[0].DeviceInfo["browser"])
		assert.Equal(t, []string{"192.168.1.1"}, sessions[0].IPHistory)
	})

	t.Run("handles_invalid_device_info_json", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(cols, [][]driver.Value{
				{int64(1), []byte("corrupt-json"), "{}", now, now},
			}), nil
		}, nil)

		sessions, err := FuncLoadUserSessionsView(ctx, 10)
		assert.Nil(t, sessions)
		test.AssertDatabaseError_Postgres(t, err)
	})

	t.Run("handles_empty_sessions", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(cols, [][]driver.Value{}), nil
		}, nil)

		sessions, err := FuncLoadUserSessionsView(ctx, 10)
		require.NoError(t, err)
		assert.NotNil(t, sessions)
		assert.Empty(t, sessions)
	})

	t.Run("handles_database_query_error", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New("query failed")
		}, nil)

		sessions, err := FuncLoadUserSessionsView(ctx, 10)
		assert.Nil(t, sessions)
		test.AssertDatabaseError_Postgres(t, err)
	})

	t.Run("handles_row_iteration_error", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRowsWithErr(cols, [][]driver.Value{
				{int64(1), nil, "{}", now, now},
			}, numan_error.New("iter err")), nil
		}, nil)

		sessions, err := FuncLoadUserSessionsView(ctx, 10)
		assert.Nil(t, sessions)
		test.AssertDatabaseError_Postgres(t, err)
	})
}
