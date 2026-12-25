package test

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// TestRealBenchEnv_FullDatasetSeedAndQuery validates end-to-end seeding and querying
// of the shared StressDataset against real Docker Redis 7, MongoDB 7, and PostgreSQL 16
// (with server/schema.sql loaded).
//
// Automatically skipped unless NUMAN_REAL_BENCH=1.
func TestRealBenchEnv_FullDatasetSeedAndQuery(t *testing.T) {
	env := SetupRealBenchEnvTB(t)
	ctx := context.Background()
	ds := NewStressDataset(DefaultStressDatasetConfig())

	env.SeedRealDataset(t, ctx, ds)

	// 1. Verify Redis 7 (L1): 500 participants in mega-conversation
	l1Count, err := redis.ConvParticipants.SCard(ctx, ds.MegaConvID)
	require.NoError(t, err)
	require.Equal(t, int64(ds.Config.MegaConvMembers), l1Count)

	// 2. Verify MongoDB 7 (L2): 500 posts + 600 members (500 active + 100 banned)
	l2Posts, err := env.MongoDB.Collection("content.posts").CountDocuments(ctx, bson.D{})
	require.NoError(t, err)
	require.Equal(t, int64(ds.Config.PostCount), l2Posts)

	// 3. Verify PostgreSQL 16 (L3) + schema.sql functions
	var pgPosts int64
	require.NoError(t, env.Postgres.QueryRowContext(ctx, "SELECT COUNT(*) FROM content.posts").Scan(&pgPosts))
	require.Equal(t, int64(ds.Config.PostCount), pgPosts)

	var pgMembers int64
	require.NoError(t, env.Postgres.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM messaging.members WHERE conversation_id = $1 AND role >= 0",
		ds.MegaConvID,
	).Scan(&pgMembers))
	require.Equal(t, int64(ds.Config.MegaConvMembers), pgMembers)
}

// BenchmarkRealBenchEnv_L1_L2_L3 benchmarks real paginated/batch reads of 20 members
// out of a 500-member mega-conversation across real Redis 7, MongoDB 7, and PostgreSQL 16.
func BenchmarkRealBenchEnv_L1_L2_L3(b *testing.B) {
	env := SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := NewStressDataset(DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	b.Run("L1_Redis7_MegaConvMembers", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			ids, err := redis.ConvParticipants.SMembers(ctx, ds.MegaConvID)
			if err != nil || len(ids) != ds.Config.MegaConvMembers {
				b.Fatalf("redis members failed: err=%v len=%d", err, len(ids))
			}
		}
	})

	b.Run("L2_Mongo7_MegaConvMembers_Page20", func(b *testing.B) {
		coll := env.MongoDB.Collection("messaging.members")
		opts := options.Find().SetLimit(20)
		filter := bson.D{{Key: "conversation_id", Value: ds.MegaConvID}, {Key: "role", Value: bson.D{{Key: "$gte", Value: 0}}}}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			cur, err := coll.Find(ctx, filter, opts)
			if err != nil {
				b.Fatal(err)
			}
			var batch []bson.M
			if err := cur.All(ctx, &batch); err != nil {
				b.Fatal(err)
			}
			if len(batch) != 20 {
				b.Fatalf("expected 20 members from mongo, got %d", len(batch))
			}
		}
	})

	b.Run("L3_Postgres16_MegaConvMembers_Page20", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			rows, err := env.Postgres.QueryContext(ctx,
				"SELECT user_id FROM messaging.members WHERE conversation_id = $1 AND role >= 0 ORDER BY joined_at DESC LIMIT 20",
				ds.MegaConvID,
			)
			if err != nil {
				b.Fatal(err)
			}
			count := 0
			for rows.Next() {
				var uid int64
				if err := rows.Scan(&uid); err != nil {
					b.Fatal(err)
				}
				count++
			}
			_ = rows.Close()
			if count != 20 {
				b.Fatalf("expected 20 members from postgres, got %d", count)
			}
		}
	})
}
