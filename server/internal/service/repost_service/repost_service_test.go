package repost_service

import (
	"context"
	"database/sql/driver"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/repost_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func seedPublicPostInL1(t *testing.T, ctx context.Context, postID, authorID int64, visibility int) post_models.PostPayload {
	t.Helper()
	p := post_models.PostPayload{
		ID:         postID,
		UserID:     authorID,
		Content:    "Original post content",
		Visibility: visibility,
		Lang:       variables.DefaultContentLanguage,
		CreatedAt:  domain.NowMillis(),
		UpdatedAt:  domain.NowMillis(),
	}
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, p))
	// Seed author lite for post_service.GetPosts hydration
	_ = redis.UsersLite.SetObject(ctx, authorID, lite_models.UserLiteRequest{
		ID:       authorID,
		Username: "author_user",
	})
	return p
}

func TestCreateAndDeleteRepost_IdempotencyAndCounterClamp(t *testing.T) {
	srv := test.SetupTestRedis(t)
	ctx := context.Background()

	const (
		authorID int64 = 1001
		actorID  int64 = 2002
		postID   int64 = 3003
	)
	seedPublicPostInL1(t, ctx, postID, authorID, variables.PostVisibilityAll)

	// 1. Premier repost -> succès
	out, err := CreateRepost(ctx, actorID, repost_models.CreateRepostInput{PostID: postID})
	require.NoError(t, err)
	assert.Greater(t, out.RepostID, int64(0))
	assert.Equal(t, postID, out.OriginalPostID)
	assert.Greater(t, out.CreatedAt, int64(0))

	// Vérifier compteur repost_count == 1 en L1
	postAfterCreate, err := object_cache_service.GetPostFromObjectCache(ctx, postID)
	require.NoError(t, err)
	assert.Equal(t, 1, postAfterCreate.RepostCount)
	assert.True(t, cache_service.HasUserReposted(ctx, postID, actorID))

	// 2. Deuxième repost identique -> 409 CodeAlreadyReposted, compteur inchangé
	_, errDup := CreateRepost(ctx, actorID, repost_models.CreateRepostInput{PostID: postID})
	require.Error(t, errDup)
	appErr, ok := numan_error.AsAppError(errDup)
	require.True(t, ok)
	assert.Equal(t, 409, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeAlreadyReposted, appErr.Code)

	postAfterDup, err := object_cache_service.GetPostFromObjectCache(ctx, postID)
	require.NoError(t, err)
	assert.Equal(t, 1, postAfterDup.RepostCount)

	// Vérifier qu'un seul événement Write-Behind ADD a été enfilé
	events := test.ReadWriteBehindEvents(t, srv)
	require.Len(t, events, 1)
	assert.Equal(t, redis.EntityRepost, events[0].Type)
	assert.Equal(t, redis.ActionCreate, events[0].Action)

	// 3. Suppression du repost -> compteur passe à 0
	require.NoError(t, DeleteRepost(ctx, actorID, repost_models.DeleteRepostInput{PostID: postID}))
	postAfterDel, err := object_cache_service.GetPostFromObjectCache(ctx, postID)
	require.NoError(t, err)
	assert.Equal(t, 0, postAfterDel.RepostCount)
	assert.False(t, cache_service.HasUserReposted(ctx, postID, actorID))

	// 4. Deuxième suppression (idempotente) -> aucun décrément négatif
	require.NoError(t, DeleteRepost(ctx, actorID, repost_models.DeleteRepostInput{PostID: postID}))
	postAfterSecondDel, err := object_cache_service.GetPostFromObjectCache(ctx, postID)
	require.NoError(t, err)
	assert.Equal(t, 0, postAfterSecondDel.RepostCount)
}

func TestCreateRepost_AntiChainResolvesRootPost(t *testing.T) {
	test.SetupTestRedis(t)
	ctx := context.Background()

	const (
		authorA int64 = 101
		userB   int64 = 202
		userC   int64 = 303
		postA   int64 = 404
	)
	seedPublicPostInL1(t, ctx, postA, authorA, variables.PostVisibilityAll)

	// B republie A
	repostB, err := CreateRepost(ctx, userB, repost_models.CreateRepostInput{PostID: postA})
	require.NoError(t, err)
	assert.Equal(t, postA, repostB.OriginalPostID)

	// C tente de republier la republication de B (en passant repostB.RepostID)
	// -> Doit être résolu sur le post racine A (aucune chaîne C -> B -> A)
	repostC, err := CreateRepost(ctx, userC, repost_models.CreateRepostInput{PostID: repostB.RepostID})
	require.NoError(t, err)
	assert.Equal(t, postA, repostC.OriginalPostID)
	assert.NotEqual(t, repostB.RepostID, repostC.RepostID)

	postAfter, err := object_cache_service.GetPostFromObjectCache(ctx, postA)
	require.NoError(t, err)
	assert.Equal(t, 2, postAfter.RepostCount)
}

func TestCreateRepost_PrivacyAndBlockGuards(t *testing.T) {
	test.SetupTestRedis(t)
	ctx := context.Background()

	const (
		authorID int64 = 500
		actorID  int64 = 501
	)
	seedPublicPostInL1(t, ctx, 601, authorID, variables.PostVisibilityFriend)
	seedPublicPostInL1(t, ctx, 602, authorID, variables.PostVisibilityDeleted)
	seedPublicPostInL1(t, ctx, 603, authorID, variables.PostVisibilityAll)

	// Post privé -> 403 Forbidden
	_, errPriv := CreateRepost(ctx, actorID, repost_models.CreateRepostInput{PostID: 601})
	require.Error(t, errPriv)
	appErr, ok := numan_error.AsAppError(errPriv)
	require.True(t, ok)
	assert.Equal(t, 403, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeForbidden, appErr.Code)

	// Post supprimé -> 404 NotFound
	_, errDel := CreateRepost(ctx, actorID, repost_models.CreateRepostInput{PostID: 602})
	require.Error(t, errDel)
	appErr, ok = numan_error.AsAppError(errDel)
	require.True(t, ok)
	assert.Equal(t, 404, appErr.HTTPStatus)

	// Auteur bloque actorID -> 404 NotFound
	require.NoError(t, cache_service.UpdateRelationState(ctx, authorID, actorID, variables.RelationStateBlocked, domain.NowMillis()))
	_, errBlocked := CreateRepost(ctx, actorID, repost_models.CreateRepostInput{PostID: 603})
	require.Error(t, errBlocked)
	appErr, ok = numan_error.AsAppError(errBlocked)
	require.True(t, ok)
	assert.Equal(t, 404, appErr.HTTPStatus)
}

func TestGetUserReposts_ReadTimeFiltering(t *testing.T) {
	test.SetupTestRedis(t)
	// Mock Postgres pour les éventuels fallbacks de commentaires / relations
	_, cleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"id"}, [][]driver.Value{}), nil
	}, nil)
	defer cleanup()

	ctx := context.Background()
	const (
		profileOwner  int64 = 700
		viewerC       int64 = 701
		authorVisible int64 = 710
		authorBlocked int64 = 711
	)

	// 1. Post public visible
	seedPublicPostInL1(t, ctx, 801, authorVisible, variables.PostVisibilityAll)
	// 2. Post supprimé
	seedPublicPostInL1(t, ctx, 802, authorVisible, variables.PostVisibilityDeleted)
	// 3. Post passé en privé
	seedPublicPostInL1(t, ctx, 803, authorVisible, variables.PostVisibilityFriend)
	// 4. Post dont l'auteur a bloqué le lecteur viewerC
	seedPublicPostInL1(t, ctx, 804, authorBlocked, variables.PostVisibilityAll)
	require.NoError(t, cache_service.UpdateRelationState(ctx, authorBlocked, viewerC, variables.RelationStateBlocked, domain.NowMillis()))

	now := domain.NowMillis()
	require.NoError(t, cache_service.AddRepostToUserIndex(ctx, profileOwner, 9001, 801, now+1))
	require.NoError(t, cache_service.AddRepostToUserIndex(ctx, profileOwner, 9002, 802, now+2))
	require.NoError(t, cache_service.AddRepostToUserIndex(ctx, profileOwner, 9003, 803, now+3))
	require.NoError(t, cache_service.AddRepostToUserIndex(ctx, profileOwner, 9004, 804, now+4))

	out, err := GetUserReposts(ctx, viewerC, repost_models.GetUserRepostsInput{
		TargetUserID: profileOwner,
		Limit:        20,
		Offset:       0,
	})
	require.NoError(t, err)
	// Seul le post 801 doit survivre au filtrage à la lecture (802 supprimé, 803 privé, 804 bloqué)
	require.Len(t, out.Items, 1)
	assert.Equal(t, int64(801), out.Items[0].OriginalPostID)
	assert.Equal(t, int64(9001), out.Items[0].RepostID)
}
