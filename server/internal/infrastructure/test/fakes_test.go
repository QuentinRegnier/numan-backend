package test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	infraRedis "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	"github.com/minio/minio-go/v7"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFakeMinioServer_PutGetDeleteAndNotFound(t *testing.T) {
	ctx := context.Background()
	fakeS3, client := SetupTestMinio(t)

	payload := []byte("hello-fake-s3")
	_, err := client.PutObject(ctx, "media", "img/test.bin", bytes.NewReader(payload), int64(len(payload)), minio.PutObjectOptions{})
	require.NoError(t, err)

	obj, err := client.GetObject(ctx, "media", "img/test.bin", minio.GetObjectOptions{})
	require.NoError(t, err)
	t.Cleanup(func() {
		if closeErr := obj.Close(); closeErr != nil {
			t.Errorf("failed to close minio object: %v", closeErr)
		}
	})

	got, err := io.ReadAll(obj)
	require.NoError(t, err)
	assert.Equal(t, payload, got)

	// Non-existent object returns an error from S3 XML response
	missingObj, err := client.GetObject(ctx, "media", "img/missing.bin", minio.GetObjectOptions{})
	require.NoError(t, err)
	t.Cleanup(func() {
		if closeErr := missingObj.Close(); closeErr != nil {
			t.Errorf("failed to close missing minio object: %v", closeErr)
		}
	})
	_, err = io.ReadAll(missingObj)
	assert.Error(t, err)

	require.NoError(t, client.RemoveObject(ctx, "media", "img/test.bin", minio.RemoveObjectOptions{}))
	fakeS3.mu.RLock()
	_, exists := fakeS3.Buckets["media"]["img/test.bin"]
	fakeS3.mu.RUnlock()
	assert.False(t, exists)
}

func TestFakeRedisServer_NumericAndErrorParsing(t *testing.T) {
	ctx := context.Background()
	srv := SetupTestRedis(t)
	require.NotNil(t, srv)

	// INCR on non-existent key initializes from 0 -> 1
	val, err := infraRedis.Rdb.Incr(ctx, "counter:new").Result()
	require.NoError(t, err)
	assert.Equal(t, int64(1), val)

	// INCR on non-integer string returns RESP error
	require.NoError(t, infraRedis.Rdb.Set(ctx, "counter:bad", "not-an-int", 0).Err())
	_, err = infraRedis.Rdb.Incr(ctx, "counter:bad").Result()
	assert.Error(t, err)

	// HINCRBY on non-existent field initializes from 0
	hval, err := infraRedis.Rdb.HIncrBy(ctx, "hash:1", "views", 5).Result()
	require.NoError(t, err)
	assert.Equal(t, int64(5), hval)

	// SET with EX and EXPIRE
	require.NoError(t, infraRedis.Rdb.Set(ctx, "ttl:key", "v", 10*time.Second).Err())
	assert.Equal(t, 10*time.Second, srv.KeyTTL("ttl:key"))

	// ZADD / ZRANGE / ZINCRBY
	require.NoError(t, infraRedis.Rdb.Do(ctx, "ZADD", "z:1", "10.5", "alice", "20", "bob").Err())
	members, err := infraRedis.Rdb.ZRange(ctx, "z:1", 0, -1).Result()
	require.NoError(t, err)
	assert.Equal(t, []string{"alice", "bob"}, members)

	// Invalid float in ZADD returns RESP error
	assert.Error(t, infraRedis.Rdb.Do(ctx, "ZADD", "z:1", "not-float", "charlie").Err())

	// Cluster setup + CollectTierTelemetry / CollectTierEvictedKeys on real FakeRedisServer cluster
	clusterSrv := SetupTestRedisCluster(t)
	clusterSrv.InfoEvictedKeys = 42
	evicted, ok := infraRedis.CollectTierEvictedKeys(ctx, infraRedis.CoreClient())
	assert.True(t, ok)
	assert.Equal(t, int64(42), evicted)

	snap := infraRedis.CollectTierTelemetry(ctx, "core", infraRedis.CoreClient(), false)
	assert.Equal(t, infraRedis.TopologyModeCluster, snap.Mode)
	assert.Len(t, snap.Shards, 1)
	assert.Equal(t, int64(42), snap.TotalEvictedKeys)
}

func TestMongoAndPostgresFakeHelpers(t *testing.T) {
	dbErr := numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "db fail", numan_error.New("boom"))
	AssertDatabaseError_Mongo(t, dbErr)

	notFoundErr := numan_error.NewNotFound(numan_error.CodeNotFound, "missing", numan_error.New("no docs"))
	AssertNotFoundError_Mongo(t, notFoundErr, numan_error.CodeNotFound)

	conn, err := (&mockDriver{}).Open("ignored")
	assert.Nil(t, conn)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "open not implemented in mock")
}
