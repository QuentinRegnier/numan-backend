package relation_service_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/relation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/relation_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertBadRequest(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	var appErr *numan_error.AppError
	require.ErrorAs(t, err, &appErr)
	assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
}

func TestRelationServices_InvalidPayloads_NoRedisSideEffects(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	initialKeys, err := repoRedis.ScanKeys(ctx, "*", 200)
	require.NoError(t, err)

	// ToggleFollow
	assertBadRequest(t, relation_service.ToggleFollow(ctx, 0, relation_models.RelationActionInput{TargetID: 2, Action: true}))
	assertBadRequest(t, relation_service.ToggleFollow(ctx, 1, relation_models.RelationActionInput{TargetID: 0, Action: true}))
	assertBadRequest(t, relation_service.ToggleFollow(ctx, 1, relation_models.RelationActionInput{TargetID: 1, Action: true}))

	// ToggleFriend
	assertBadRequest(t, relation_service.ToggleFriend(ctx, 0, relation_models.RelationActionInput{TargetID: 2, Action: true}))
	assertBadRequest(t, relation_service.ToggleFriend(ctx, 1, relation_models.RelationActionInput{TargetID: -1, Action: false}))
	assertBadRequest(t, relation_service.ToggleFriend(ctx, 1, relation_models.RelationActionInput{TargetID: 1, Action: true}))

	// ToggleBlock
	assertBadRequest(t, relation_service.ToggleBlock(ctx, 0, relation_models.RelationActionInput{TargetID: 2, Action: true}))
	assertBadRequest(t, relation_service.ToggleBlock(ctx, 1, relation_models.RelationActionInput{TargetID: 0, Action: false}))
	assertBadRequest(t, relation_service.ToggleBlock(ctx, 1, relation_models.RelationActionInput{TargetID: 1, Action: true}))

	// GetFollows
	_, err = relation_service.GetFollows(ctx, 0, relation_models.GetFollowersInput{TargetID: 2})
	assertBadRequest(t, err)
	_, err = relation_service.GetFollows(ctx, 1, relation_models.GetFollowersInput{TargetID: 0})
	assertBadRequest(t, err)
	_, err = relation_service.GetFollows(ctx, 1, relation_models.GetFollowersInput{TargetID: 2, Limit: 101})
	assertBadRequest(t, err)
	_, err = relation_service.GetFollows(ctx, 1, relation_models.GetFollowersInput{TargetID: 2, Offset: -1})
	assertBadRequest(t, err)

	// GetFriends
	_, err = relation_service.GetFriends(ctx, 0, relation_models.GetFriendsInput{TargetID: 2})
	assertBadRequest(t, err)
	_, err = relation_service.GetFriends(ctx, 1, relation_models.GetFriendsInput{TargetID: 0})
	assertBadRequest(t, err)
	_, err = relation_service.GetFriends(ctx, 1, relation_models.GetFriendsInput{TargetID: 2, Limit: -1})
	assertBadRequest(t, err)

	// GetBlockedUsers
	_, err = relation_service.GetBlockedUsers(ctx, 0, relation_models.GetBlockedInput{})
	assertBadRequest(t, err)
	_, err = relation_service.GetBlockedUsers(ctx, 1, relation_models.GetBlockedInput{Limit: 101})
	assertBadRequest(t, err)
	_, err = relation_service.GetBlockedUsers(ctx, 1, relation_models.GetBlockedInput{Offset: -1})
	assertBadRequest(t, err)

	finalKeys, err := repoRedis.ScanKeys(ctx, "*", 200)
	require.NoError(t, err)
	assert.ElementsMatch(t, initialKeys, finalKeys)

	queueKeys, err := repoRedis.ScanKeys(ctx, "request_cache:q:*", 200)
	require.NoError(t, err)
	assert.Empty(t, queueKeys)
}

func TestRelationServices_PropagateSemanticAppErrors(t *testing.T) {
	mr := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	// Private profile -> GetFollows and GetFriends must propagate 403 Forbidden (not wrap into 500).
	target := lite_models.UserLiteRequest{
		ID:              200,
		Username:        "private_user",
		HideConnections: variables.ConnectionsVisibilityPrivate,
	}
	require.NoError(t, repoRedis.UsersLite.SetObject(ctx, target.ID, target))

	_, err := relation_service.GetFollows(ctx, 100, relation_models.GetFollowersInput{TargetID: 200})
	appErr, ok := numan_error.AsAppError(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeForbidden, appErr.Code)

	_, err = relation_service.GetFriends(ctx, 100, relation_models.GetFriendsInput{TargetID: 200})
	appErr, ok = numan_error.AsAppError(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeForbidden, appErr.Code)

	// Missing profile -> GetBlockedUsers must propagate 404 NotFound.
	_, err = relation_service.GetBlockedUsers(ctx, 999, relation_models.GetBlockedInput{})
	appErr, ok = numan_error.AsAppError(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusNotFound, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeNotFound, appErr.Code)

	// Force HSET failure -> ToggleBlock/ToggleFollow/ToggleFriend propagate UpdateRelationState AppError without double-wrapping.
	mr.SetFailCmd("HSET", numan_error.New("redis hset unavailable"))

	for _, errCall := range []error{
		relation_service.ToggleBlock(ctx, 100, relation_models.RelationActionInput{TargetID: 200, Action: variables.ActionBlockUser}),
		relation_service.ToggleFollow(ctx, 100, relation_models.RelationActionInput{TargetID: 200, Action: variables.ActionSubcribeUser}),
		relation_service.ToggleFriend(ctx, 100, relation_models.RelationActionInput{TargetID: 200, Action: variables.ActionPromoteToFriend}),
	} {
		appErr, ok = numan_error.AsAppError(errCall)
		require.True(t, ok)
		assert.Equal(t, http.StatusInternalServerError, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeCacheError, appErr.Code)
		nestedErr, nested := numan_error.AsAppError(appErr.Unwrap())
		assert.False(t, nested, "cache_service AppError must not be double-wrapped")
		assert.Nil(t, nestedErr)
	}
}
