package cache_service_test

import (
	"context"
	"database/sql/driver"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetUsersTrustAndGradeSlice_CascadeL1LiteL1AuthL3PG(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	// User 1 in L1 UsersLite
	require.NoError(t, repoRedis.UsersLite.SetObjectInt64(ctx, 1, lite_models.UserLiteRequest{
		ID: 1, Username: "u1", TrustScore: 0.91, Grade: 2,
	}))
	// User 2 in L1 UsersAuth only
	require.NoError(t, repoRedis.UsersAuth.SetObjectInt64(ctx, 2, auth_models.UserPayload{
		ID: 2, Username: "u2", TrustScore: 0.64, Grade: 1,
	}))
	// User 3 in L3 Postgres only
	_, cleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows(
			[]string{"id", "trust_score", "grade", "banned"},
			[][]driver.Value{
				{int64(3), float64(0.35), int64(0), false},
			},
		), nil
	}, nil)
	defer cleanup()

	users, okFlags := cache_service.GetUsersTrustAndGradeSlice(ctx, []int64{1, 2, 3, 4})
	require.Len(t, users, 4)
	require.Equal(t, []bool{true, true, true, false}, okFlags)

	assert.InDelta(t, 0.91, users[0].TrustScore, 1e-9)
	assert.Equal(t, 2, users[0].Grade)
	assert.InDelta(t, 0.64, users[1].TrustScore, 1e-9)
	assert.Equal(t, 1, users[1].Grade)
	assert.InDelta(t, 0.35, users[2].TrustScore, 1e-9)
	assert.Equal(t, 0, users[2].Grade)
}
