package postgres_test

import (
	"context"
	"database/sql/driver"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoPg "github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFuncLoadUsersTrustAndGradeByIDs(t *testing.T) {
	ctx := context.Background()

	t.Run("empty slice returns empty map without hitting DB", func(t *testing.T) {
		res, err := repoPg.FuncLoadUsersTrustAndGradeByIDs(ctx, nil)
		require.NoError(t, err)
		assert.Empty(t, res)
	})

	t.Run("scans id, trust_score, grade, banned accurately", func(t *testing.T) {
		_, cleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			assert.Contains(t, query, "SELECT id, trust_score, grade, banned FROM auth.users")
			return test.NewMockRows(
				[]string{"id", "trust_score", "grade", "banned"},
				[][]driver.Value{
					{int64(101), float64(0.92), int64(2), false},
					{int64(102), float64(0.0), int64(0), true},
				},
			), nil
		}, nil)
		defer cleanup()

		res, err := repoPg.FuncLoadUsersTrustAndGradeByIDs(ctx, []int64{101, 102, 999})
		require.NoError(t, err)
		require.Len(t, res, 2)

		assert.Equal(t, repoPg.UserTrustAndGradeRow{ID: 101, TrustScore: 0.92, Grade: 2, Banned: false}, res[101])
		assert.Equal(t, repoPg.UserTrustAndGradeRow{ID: 102, TrustScore: 0.0, Grade: 0, Banned: true}, res[102])
	})
}
