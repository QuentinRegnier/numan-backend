package moderation_handlers_benchmark_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

func doModBenchReq(b *testing.B, r *gin.Engine, method, path string, payload []byte) {
	b.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code < 200 || w.Code >= 300 {
		b.Fatalf("expected 2xx for %s %s, got %d: %s", method, path, w.Code, w.Body.String())
	}
}

func seedModExtraData(b *testing.B, ctx context.Context, env *test.RealBenchEnv, ds *test.StressDataset) {
	b.Helper()
	now := ds.NowMs

	// Ensure moderator/admin/reporter users exist in Postgres & MongoDB.
	modUsers := []struct {
		id       int64
		username string
		grade    int
		trust    float64
	}{
		{3001, "admin_1", variables.UserGradeAdmin, 1.0},
		{3002, "mod_2", variables.UserGradeModerator, 0.9},
		{3003, "mod_3", variables.UserGradeModerator, 0.95},
		{8001, "reporter_1", variables.UserGradeUser, 0.6},
	}
	userDocs := make([]any, 0, len(modUsers))
	for _, u := range modUsers {
		_, err := env.Postgres.ExecContext(ctx, `
			INSERT INTO auth.users (
				id, username, email, password_hash, first_name, last_name,
				bio, profile_picture_id, grade, trust_score, created_at, updated_at
			) VALUES ($1, $2, $3, '$2a$10$benchhashplaceholder', 'Bench', 'Mod', '', NULL, $4, $5, $6, $6)
			ON CONFLICT (id) DO NOTHING
		`, u.id, u.username, fmt.Sprintf("%s@numan.bench.local", u.username), u.grade, u.trust, now)
		require.NoError(b, err)
		userDocs = append(userDocs, bson.D{
			{Key: "id", Value: u.id},
			{Key: "username", Value: u.username},
			{Key: "email", Value: fmt.Sprintf("%s@numan.bench.local", u.username)},
			{Key: "first_name", Value: "Bench"},
			{Key: "last_name", Value: "Mod"},
			{Key: "grade", Value: u.grade},
			{Key: "trust_score", Value: u.trust},
			{Key: "created_at", Value: now},
			{Key: "updated_at", Value: now},
		})
	}
	_, err := env.MongoDB.Collection("auth.users").InsertMany(ctx, userDocs)
	require.NoError(b, err)

	// Seed quarantined media item id=70 and a batch for moderation queue.
	_, err = env.Postgres.ExecContext(ctx, `
		INSERT INTO content.media (id, owner_id, storage_path, visibility, created_at, updated_at)
		VALUES (70, $1, 'uploads/stress.avif', 2, $2, $2)
		ON CONFLICT (id) DO NOTHING
	`, ds.PrimaryUserID, now)
	require.NoError(b, err)
	_, err = env.MongoDB.Collection("content.media").InsertOne(ctx, bson.D{
		{Key: "id", Value: int64(70)},
		{Key: "owner_id", Value: ds.PrimaryUserID},
		{Key: "storage_path", Value: "uploads/stress.avif"},
		{Key: "visibility", Value: int32(2)},
		{Key: "created_at", Value: now},
		{Key: "updated_at", Value: now},
	})
	require.NoError(b, err)

	_, err = env.Postgres.ExecContext(ctx, `DELETE FROM moderation.reports`)
	require.NoError(b, err)
	for i := int64(1); i <= stressModQueueSize; i++ {
		_, err = env.Postgres.ExecContext(ctx, `
			INSERT INTO content.media (id, owner_id, storage_path, visibility, created_at, updated_at)
			VALUES ($1, $2, $3, 2, $4, $4)
			ON CONFLICT (id) DO NOTHING
		`, 8000+i, ds.PrimaryUserID, fmt.Sprintf("quarantine/media_%d.avif", i), now)
		require.NoError(b, err)
		_, err = env.Postgres.ExecContext(ctx, `
			INSERT INTO moderation.reports (
				id, reporter_id, report_origin, target_type, target_ids, target_owner_id,
				author_trust_score, ia_score_max, accumulated_report_score, report_count,
				category, reason, rationale, state, importance, created_at, updated_at
			) VALUES ($1, $2, 0, 0, $3, $4, 0.5, 0.8, 1.2, 2, 1, 'Spam', '', 0, 0.9, $5, $5)
		`, 7000+i, 8001, pq.Array([]int64{ds.HotPostID}), ds.PrimaryUserID, now)
		require.NoError(b, err)
	}
}

func seedModUsersL1(b *testing.B, ctx context.Context, ds *test.StressDataset) {
	b.Helper()
	ds.SeedUsersL1(b, ctx, 200)
	ds.SeedPostsL1(b, ctx, 100)
	require.NoError(b, redis.UsersLite.SetObject(ctx, int64(3001), lite_models.UserLiteRequest{
		ID: 3001, Username: "admin_1", Grade: variables.UserGradeAdmin, TrustScore: 1.0,
	}))
	require.NoError(b, redis.UsersLite.SetObject(ctx, int64(3002), lite_models.UserLiteRequest{
		ID: 3002, Username: "mod_2", Grade: variables.UserGradeModerator, TrustScore: 0.9,
	}))
	require.NoError(b, redis.UsersLite.SetObject(ctx, int64(3003), lite_models.UserLiteRequest{
		ID: 3003, Username: "mod_3", Grade: variables.UserGradeModerator, TrustScore: 0.95,
	}))
	for i := int64(1); i <= stressModQueueSize; i++ {
		require.NoError(b, redis.UsersLite.SetObject(ctx, 2000+i, lite_models.UserLiteRequest{
			ID: 2000 + i, Username: fmt.Sprintf("author_%d", i), Grade: variables.UserGradeUser, TrustScore: 0.5,
		}))
	}
}

func setupModStressInfra(b *testing.B, mode string, ds *test.StressDataset) *test.RealBenchEnv {
	b.Helper()
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	env.SeedRealDataset(b, ctx, ds)
	seedModExtraData(b, ctx, env, ds)

	switch mode {
	case test.StressModeRedis:
		seedModUsersL1(b, ctx, ds)
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}
	return env
}
