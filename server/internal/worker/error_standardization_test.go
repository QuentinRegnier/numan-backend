package worker

import (
	"context"
	"database/sql/driver"
	"net/http"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/article_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func assertNotDoubleWrapped(t *testing.T, appErr *numan_error.AppError) {
	t.Helper()
	nestedErr, nested := numan_error.AsAppError(appErr.Err)
	assert.False(t, nested, "AppError must not be double-wrapped")
	assert.Nil(t, nestedErr)
}

func TestPostgresBatch_RollbackTxAndSendToDLQ_ErrorPaths(t *testing.T) {
	ctx := context.Background()
	test.SetupMockDB(t, nil, func(query string, args []driver.NamedValue) (driver.Result, error) {
		return driver.RowsAffected(1), nil
	})

	// 1. rollbackTx on already-committed tx (sql.ErrTxDone) should be a clean no-op
	txCommitted, err := postgres.WriteDB().BeginTx(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, txCommitted.Commit())
	rollbackTx(ctx, txCommitted, "TestCommittedTx")

	// 2. rollbackTx on active tx should roll back cleanly
	txActive, err := postgres.WriteDB().BeginTx(ctx, nil)
	require.NoError(t, err)
	rollbackTx(ctx, txActive, "TestActiveTx")

	// 3. sendToDLQ with unmarshalable payload should not panic or push corrupted JSON
	mr := test.SetupTestRedis(t)
	unmarshalableEvt := redis.AsyncEvent{
		ID:      777,
		Type:    redis.EntityPost,
		Action:  redis.ActionCreate,
		Payload: make(chan int),
	}
	sendToDLQ(ctx, redis.EntityPost, redis.ActionCreate, unmarshalableEvt, numan_error.New("poison error"))
	dlqLen, err := redis.DLQ.LLen(ctx, postgresDLQQueue)
	require.NoError(t, err)
	assert.Equal(t, int64(0), dlqLen)

	// 4. sendToDLQ with valid event pushes to DLQ; then with injected LPUSH error fails gracefully without panic
	validEvt := redis.AsyncEvent{
		ID:      888,
		Type:    redis.EntityPost,
		Action:  redis.ActionCreate,
		Payload: map[string]any{"id": 888},
	}
	sendToDLQ(ctx, redis.EntityPost, redis.ActionCreate, validEvt, numan_error.New("db constraint violation"))
	dlqLen, err = redis.DLQ.LLen(ctx, postgresDLQQueue)
	require.NoError(t, err)
	assert.Equal(t, int64(1), dlqLen)

	mr.SetFailCmd("LPUSH", numan_error.New("simulated redis lpush failure"))
	sendToDLQ(ctx, redis.EntityPost, redis.ActionCreate, validEvt, numan_error.New("redis unavailable"))
}

func TestPostgresBatch_UnknownEntityAndInvalidPayloads_ReturnTypedAppErrors(t *testing.T) {
	ctx := context.Background()
	test.SetupMockDB(t, nil, func(query string, args []driver.NamedValue) (driver.Result, error) {
		return driver.RowsAffected(1), nil
	})

	unknownEntity := redis.EntityType("nonexistent_entity")

	for _, tc := range []struct {
		name string
		fn   func() error
	}{
		{
			name: "bulkInsertPostgres unknown entity",
			fn:   func() error { return bulkInsertPostgres(ctx, unknownEntity, []redis.AsyncEvent{{ID: 1}}) },
		},
		{
			name: "bulkUpdatePostgres unknown entity",
			fn:   func() error { return bulkUpdatePostgres(ctx, unknownEntity, []redis.AsyncEvent{{ID: 1}}) },
		},
		{
			name: "bulkDeletePostgres unknown entity",
			fn:   func() error { return bulkDeletePostgres(ctx, unknownEntity, []redis.AsyncEvent{{ID: 1}}) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.fn()
			require.Error(t, err)
			appErr, ok := numan_error.AsAppError(err)
			require.True(t, ok)
			assert.Equal(t, http.StatusNotFound, appErr.HTTPStatus)
			assert.Equal(t, numan_error.CodeNotFound, appErr.Code)
			assertNotDoubleWrapped(t, appErr)
		})
	}

	// Malformed / unmarshalable payloads on composite delete paths & message reaction upsert
	unmarshalable := []redis.AsyncEvent{{ID: 10, Payload: make(chan int)}}
	wrongType := []redis.AsyncEvent{{ID: 11, Payload: "not-a-json-object"}}

	for _, tc := range []struct {
		name   string
		entity redis.EntityType
		events []redis.AsyncEvent
		action func(context.Context, redis.EntityType, []redis.AsyncEvent) error
	}{
		{"MessageReaction upsert unmarshalable", redis.EntityMessageReaction, unmarshalable, bulkInsertPostgres},
		{"MessageReaction upsert wrong type", redis.EntityMessageReaction, wrongType, bulkInsertPostgres},
		{"Like delete unmarshalable", redis.EntityLike, unmarshalable, bulkDeletePostgres},
		{"Like delete wrong type", redis.EntityLike, wrongType, bulkDeletePostgres},
		{"Relation delete unmarshalable", redis.EntityRelation, unmarshalable, bulkDeletePostgres},
		{"Relation delete wrong type", redis.EntityRelation, wrongType, bulkDeletePostgres},
		{"MessageReaction delete unmarshalable", redis.EntityMessageReaction, unmarshalable, bulkDeletePostgres},
		{"MessageReaction delete wrong type", redis.EntityMessageReaction, wrongType, bulkDeletePostgres},
		{"Saved delete unmarshalable", redis.EntitySaved, unmarshalable, bulkDeletePostgres},
		{"Saved delete wrong type", redis.EntitySaved, wrongType, bulkDeletePostgres},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.action(ctx, tc.entity, tc.events)
			require.Error(t, err)
			appErr, ok := numan_error.AsAppError(err)
			require.True(t, ok)
			assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
			assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
			assertNotDoubleWrapped(t, appErr)
		})
	}

	// Valid composite delete payloads using typed structs succeed cleanly
	t.Run("Composite deletes with valid payloads succeed", func(t *testing.T) {
		require.NoError(t, bulkDeletePostgres(ctx, redis.EntityLike, []redis.AsyncEvent{
			{ID: 1, Type: redis.EntityLike, Action: redis.ActionDelete, Payload: map[string]any{"user_id": 10, "target_type": 1, "target_id": 99}},
		}))
		require.NoError(t, bulkDeletePostgres(ctx, redis.EntityRelation, []redis.AsyncEvent{
			{ID: 2, Type: redis.EntityRelation, Action: redis.ActionDelete, Payload: map[string]any{"user_id": 10, "target_user_id": 20}},
		}))
		require.NoError(t, bulkDeletePostgres(ctx, redis.EntitySaved, []redis.AsyncEvent{
			{ID: 3, Type: redis.EntitySaved, Action: redis.ActionDelete, Payload: map[string]any{"user_id": 10, "post_id": 55}},
		}))
	})
}

func TestPostgresBatch_FlushPostgres_PoisonEventRoutedToDLQ(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()
	test.SetupMockDB(t, nil, func(query string, args []driver.NamedValue) (driver.Result, error) {
		return driver.RowsAffected(1), nil
	})

	// Event with invalid payload for EntityLike delete triggers slowPathDichotomy -> DLQ
	poisonEvents := []redis.AsyncEvent{
		{
			ID:      4242,
			Type:    redis.EntityLike,
			Action:  redis.ActionDelete,
			Payload: "corrupted-payload",
		},
	}

	flushPostgres(ctx, poisonEvents)

	dlqLen, err := redis.DLQ.LLen(ctx, postgresDLQQueue)
	require.NoError(t, err)
	assert.Equal(t, int64(1), dlqLen, "poison event must be isolated in DLQ")
}

func TestMappers_InvalidPayload_ReturnsAppErrorWithoutDoubleWrap(t *testing.T) {
	badPayload := make(chan int)

	mappers := []struct {
		name   string
		mapper entityMapper
	}{
		{"userMapper", &userMapper{}},
		{"userSettingsMapper", &userSettingsMapper{}},
		{"sessionMapper", &sessionMapper{}},
		{"messageMapper", &messageMapper{}},
		{"conversationMapper", &conversationMapper{}},
		{"memberMapper", &memberMapper{}},
	}

	for _, tc := range mappers {
		t.Run(tc.name, func(t *testing.T) {
			row, err := tc.mapper.ToRow(badPayload)
			assert.Nil(t, row)
			require.Error(t, err)
			appErr, ok := numan_error.AsAppError(err)
			require.True(t, ok)
			assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
			assertNotDoubleWrapped(t, appErr)
		})
	}
}

func TestMongoBatch_InvalidPayloadsHandledGracefully(t *testing.T) {
	ctx := context.Background()
	now := domain.NowTime()

	// 1. buildArticleMongoWriteModels skips invalid payloads while preserving valid ones
	validArticle := article_models.ArticlePayload{
		ID:        901,
		Title:     "Valid Article",
		CreatedAt: 1700000001000,
		UpdatedAt: 1700000002000,
	}
	evts := []redis.AsyncEvent{
		{ID: 900, Type: redis.EntityArticle, Action: redis.ActionCreate, Payload: make(chan int)},
		{ID: 901, Type: redis.EntityArticle, Action: redis.ActionCreate, Payload: validArticle},
	}
	models := buildArticleMongoWriteModels(evts, now)
	require.Len(t, models, 1)

	// 2. flushMongo safely handles unmarshalable payloads across create/update/delete
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	defer test.ResetCollections()()
	mt.Run("flushMongo skips corrupted events without panic", func(mt *mtest.T) {
		mongo.Likes = test.NewMockCollection(mt, "social.likes", nil)
		mt.AddMockResponses(mtest.CreateSuccessResponse())
		flushMongo(ctx, []redis.AsyncEvent{
			{ID: 1, Type: redis.EntityLike, Action: redis.ActionCreate, Payload: make(chan int)},
			{ID: 2, Type: redis.EntityLike, Action: redis.ActionUpdate, Payload: make(chan int)},
			{ID: 3, Type: redis.EntityLike, Action: redis.ActionDelete, Payload: make(chan int)},
		})
	})
}

func TestModerationAndHashtagWorkers_RedisFailurePropagation(t *testing.T) {
	mr := test.SetupTestRedis(t)
	ctx := context.Background()

	mr.SetFailCmd("ZREVRANGE", numan_error.New("simulated redis zrevrange error"))
	mr.SetFailCmd("ZRANGEBYSCORE", numan_error.New("simulated redis zrangebyscore error"))
	mr.SetFailCmd("ZUNIONSTORE", numan_error.New("simulated redis zunionstore error"))
	mr.SetFailCmd("DEL", numan_error.New("simulated redis del error"))
	mr.SetFailCmd("SREM", numan_error.New("simulated redis srem error"))

	// Moderation workers propagate *AppError from cache_service without double-wrapping
	_, errAging := ProcessModerationAgingBatch(ctx, time.Now())
	require.Error(t, errAging)
	if appErr, ok := numan_error.AsAppError(errAging); ok {
		assertNotDoubleWrapped(t, appErr)
	}

	_, errLocks := ProcessModerationLockExpirations(ctx, time.Now())
	require.Error(t, errLocks)
	if appErr, ok := numan_error.AsAppError(errLocks); ok {
		assertNotDoubleWrapped(t, appErr)
	}

	_, errWaiting := ProcessModerationWaitingInfoExpirations(ctx, time.Now())
	require.Error(t, errWaiting)
	if appErr, ok := numan_error.AsAppError(errWaiting); ok {
		assertNotDoubleWrapped(t, appErr)
	}

	// mergeAliasTagZSETs handles injected Redis errors cleanly without panicking
	mergeAliasTagZSETs(ctx, variables.DefaultContentLanguage, "golang", "go", "20261127", "2026-W48")
}
