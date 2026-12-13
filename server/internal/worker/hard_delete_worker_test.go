package worker

import (
	"context"
	"database/sql/driver"
	"strings"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	mongoDriver "go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestPurifyBatch_AllowsActionHardDeleteOnSoftDeletedPost(t *testing.T) {
	ctx := context.Background()
	test.SetupTestRedis(t)

	// Seed a soft-deleted post (visibility == -1) in L1
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID:         1001,
		UserID:     42,
		Visibility: variables.PostVisibilityDeleted,
	}))

	events := []redis.AsyncEvent{
		{
			ID:     2001,
			Type:   redis.EntityComment,
			Action: redis.ActionCreate,
			Payload: map[string]any{
				"post_id": int64(1001),
				"user_id": int64(99),
			},
		},
		{
			ID:     2002,
			Type:   redis.EntityComment,
			Action: redis.ActionHardDelete,
			Payload: map[string]any{
				"post_id": int64(1001),
				"user_id": int64(99),
			},
		},
	}

	valid := purifyBatch(ctx, events)
	require.Len(t, valid, 1, "ActionCreate on soft-deleted post must be dropped, ActionHardDelete must pass unconditionally")
	assert.Equal(t, int64(2002), valid[0].ID)
	assert.Equal(t, redis.ActionHardDelete, valid[0].Action)
}

func TestBulkHardDeletePostgres_RoutesToAtomicSQLFunctions(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		entity   redis.EntityType
		expected string
	}{
		{redis.EntityPost, "content.func_bulk_hard_delete_posts($1)"},
		{redis.EntityComment, "content.func_bulk_hard_delete_comments($1)"},
		{redis.EntityMessage, "messaging.func_bulk_hard_delete_messages($1)"},
		{redis.EntityPOI, "content.func_bulk_hard_delete_pois($1)"},
		{redis.EntityPOIReview, "content.func_bulk_hard_delete_poi_reviews($1)"},
		{redis.EntityArticle, "content.func_bulk_hard_delete_articles($1)"},
		{redis.EntityMedia, "content.func_mark_media_pending_hard_delete($1)"},
	}

	for _, tc := range cases {
		t.Run(string(tc.entity), func(t *testing.T) {
			var capturedQuery string
			test.SetupMockDB(t, nil, func(query string, args []driver.NamedValue) (driver.Result, error) {
				capturedQuery = query
				return driver.RowsAffected(1), nil
			})

			persisted := processEntityEvents(ctx, tc.entity, []redis.AsyncEvent{
				{ID: 777, Type: tc.entity, Action: redis.ActionHardDelete},
			})
			require.Len(t, persisted, 1)
			assert.Contains(t, capturedQuery, tc.expected)
		})
	}
}

func TestFlushMongo_ActionHardDeletePhysicalCascadesAndNoCounterIncrement(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))

	mt.Run("post hard delete physically deletes post and children", func(mt *mtest.T) {
		origPosts := mongo.Posts
		origComments := mongo.Comments
		origLikes := mongo.Likes
		origSaved := mongo.Saved
		origMedia := mongo.Media
		defer func() {
			mongo.Posts = origPosts
			mongo.Comments = origComments
			mongo.Likes = origLikes
			mongo.Saved = origSaved
			mongo.Media = origMedia
		}()

		mongo.Posts = &mongo.Collection{Name: "content.posts", DB: mt.DB}
		mongo.Comments = &mongo.Collection{Name: "content.comments", DB: mt.DB}
		mongo.Likes = &mongo.Collection{Name: "content.likes", DB: mt.DB}
		mongo.Saved = &mongo.Collection{Name: "content.saved", DB: mt.DB}
		mongo.Media = &mongo.Collection{Name: "content.media", DB: mt.DB}

		// 4 cascade DeleteMany + 1 BulkWrite DeleteOne on content.posts
		mt.AddMockResponses(
			bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 1}},
			bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 1}},
			bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 1}},
			bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 1}},
			bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 1}},
		)

		flushMongo(context.Background(), []redis.AsyncEvent{
			{
				ID:     555,
				Type:   redis.EntityPost,
				Action: redis.ActionHardDelete,
				Payload: post_models.PostPayload{
					ID:       555,
					MediaIDs: []int64{901, 902},
				},
			},
		})

		deletedTargets := make(map[string]bool)
		for _, evt := range mt.GetAllStartedEvents() {
			if evt.CommandName == "delete" {
				deletedTargets[evt.Command.Lookup("delete").StringValue()] = true
			}
			// Must NEVER issue an update on content.posts for ActionHardDelete
			assert.NotEqual(mt, "update", evt.CommandName, "ActionHardDelete must physically delete, never soft-update or bump counters")
		}
		assert.True(mt, deletedTargets["content.posts"])
		assert.True(mt, deletedTargets["content.comments"])
		assert.True(mt, deletedTargets["content.likes"])
		assert.True(mt, deletedTargets["content.saved"])
		assert.True(mt, deletedTargets["content.media"])
	})

	mt.Run("article hard delete emits DeleteOneModel", func(mt *mtest.T) {
		models := buildArticleMongoWriteModels([]redis.AsyncEvent{
			{ID: 88, Type: redis.EntityArticle, Action: redis.ActionCreate, Timestamp: 100},
			{ID: 88, Type: redis.EntityArticle, Action: redis.ActionHardDelete, Timestamp: 200},
		}, time.Now())
		require.Len(mt, models, 1)
		_, isDelete := models[0].(*mongoDriver.DeleteOneModel)
		assert.True(mt, isDelete, "expected DeleteOneModel for irreversible article hard delete")
		// Run through BulkWrite to confirm delete command
		origArticles := mongo.Articles
		defer func() { mongo.Articles = origArticles }()
		mongo.Articles = &mongo.Collection{Name: "content.articles", DB: mt.DB}
		mt.AddMockResponses(bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 1}})
		flushMongo(context.Background(), []redis.AsyncEvent{
			{ID: 88, Type: redis.EntityArticle, Action: redis.ActionHardDelete},
		})
		started := mt.GetStartedEvent()
		require.NotNil(mt, started)
		assert.Equal(mt, "delete", started.CommandName)
	})
}

func TestProcessMediaCleanup_TwoPhaseAntiOrphanAndPartialS3Failure(t *testing.T) {
	ctx := context.Background()
	test.SetupTestRedis(t)
	pools := test.SetupTestMinioPools(t)

	bucket := variables.DefaultPrivateBucketName
	pools.Hot.SeedObject(bucket, "users/7/ok.avif", []byte("ok-data"))
	pools.Hot.SeedObject(bucket, "users/7/fail.avif", []byte("fail-data"))
	pools.Hot.SeedObject(bucket, "maps/protected.pmtiles", []byte("map-data"))

	// Simulate S3 failure on media 202 (e.g. transient network/crash before confirm)
	pools.Hot.SetFailKey("users/7/fail.avif", true)

	// Seed L1 Object Cache for all 3
	require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{ID: 101, StoragePath: "users/7/ok.avif"}))
	require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{ID: 202, StoragePath: "users/7/fail.avif"}))
	require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{ID: 303, StoragePath: "maps/protected.pmtiles"}))

	var confirmedArg string
	claimCalled := false
	confirmCalled := false

	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "content.func_claim_media_for_hard_delete") {
			claimCalled = true
			return test.NewMockRows([]string{"id", "blob_id", "storage_path"}, [][]driver.Value{
				{int64(101), int64(0), "users/7/ok.avif"},
				{int64(202), int64(0), "users/7/fail.avif"},
				{int64(303), int64(0), "maps/protected.pmtiles"},
			}), nil
		}
		if strings.Contains(query, "content.func_confirm_media_hard_delete") {
			confirmCalled = true
			if len(args) == 1 {
				if s, ok := args[0].Value.(string); ok {
					confirmedArg = s
				}
			}
			return test.NewMockRows([]string{"func_confirm_media_hard_delete"}, [][]driver.Value{{int64(1)}}), nil
		}
		return test.NewMockRows([]string{"ok"}, nil), nil
	}, nil)

	// Mock MongoDB L2 media collection
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("2-phase confirms only S3-deleted media", func(mt *mtest.T) {
		origMedia := mongo.Media
		defer func() { mongo.Media = origMedia }()
		mongo.Media = &mongo.Collection{Name: "content.media", DB: mt.DB}
		mt.AddMockResponses(bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 1}})

		processMediaCleanup(ctx)

		assert.True(mt, claimCalled, "Phase 1 SQL claim must be called")
		assert.True(mt, confirmCalled, "Phase 2 SQL confirm must be called for succeeded S3 deletions")
		assert.Equal(mt, "{101}", confirmedArg, "ONLY media 101 (confirmed S3 deleted) may be deleted from PostgreSQL — NOT 202 (S3 failed) and NOT 303 (maps/ protected)")

		// Verify physical S3 state
		assert.False(mt, pools.Hot.HasObject(bucket, "users/7/ok.avif"), "media 101 must be removed from S3")
		assert.True(mt, pools.Hot.HasObject(bucket, "users/7/fail.avif"), "media 202 remains in S3 for lease retry")
		assert.True(mt, pools.Hot.HasObject(bucket, "maps/protected.pmtiles"), "maps/ asset must NEVER be deleted")

		// Verify L1 cache state: 101 evicted, 202 & 303 still untouched
		_, err101 := object_cache_service.GetMediaFromObjectCache(ctx, 101)
		assert.Error(mt, err101, "media 101 must be evicted from L1")
		_, err202 := object_cache_service.GetMediaFromObjectCache(ctx, 202)
		assert.NoError(mt, err202, "media 202 failed S3 so must stay intact until retried")
	})
}

func TestLCENLogMapperAndComplianceMongoIsolation(t *testing.T) {
	mapper := getMapper(redis.EntityLCENLog)
	require.NotNil(t, mapper, "EntityLCENLog must have a registered Postgres CopyIn mapper")
	assert.Equal(t, "compliance.lcen_activity_logs", mapper.TableName())
	assert.Equal(t, []string{
		"id", "user_id", "session_id", "ip_addr", "source_port",
		"action_type", "entity_type", "entity_id", "user_agent_hash", "occurred_at",
	}, mapper.Columns())

	row, err := mapper.ToRow(map[string]any{
		"id":              int64(9001),
		"user_id":         int64(42),
		"session_id":      int64(77),
		"ip_addr":         "198.51.100.12:51234",
		"source_port":     51234,
		"action_type":     int16(3),
		"entity_type":     int16(3),
		"entity_id":       int64(1234),
		"user_agent_hash": "abc123",
		"occurred_at":     int64(1700000000000),
	})
	require.NoError(t, err)
	require.Len(t, row, 10)
	assert.Equal(t, int64(9001), row[0])
	assert.Equal(t, int64(42), row[1])
	assert.Equal(t, int64(77), row[2])
	assert.Equal(t, "198.51.100.12", row[3])
	assert.Equal(t, 51234, row[4])

	// Compliance events passed to flushMongo must be silently ignored (never written to MongoDB L2)
	flushMongo(context.Background(), []redis.AsyncEvent{
		{ID: 1, Type: redis.EntityLCENLog, Action: redis.ActionCreate, Targets: redis.TargetMongo},
		{ID: 2, Type: redis.EntityLegalHold, Action: redis.ActionCreate, Targets: redis.TargetMongo},
		{ID: 3, Type: redis.EntityErasureRequest, Action: redis.ActionCreate, Targets: redis.TargetMongo},
	})
}
