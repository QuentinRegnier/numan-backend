package profile_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/profile_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/profile_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const (
	stressProfilePostPool  = 100
	stressProfilePostLimit = 20
)

func stressProfileBenchmarks() []test.StressBenchEntry {
	vol := fmt.Sprintf("%d/%d posts", stressProfilePostLimit, stressProfilePostPool)
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressGetProfile_Redis", Route: "POST /profile/get", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressGetProfile_Redis},
		{Name: "BenchmarkStressGetProfile_Mongo", Route: "POST /profile/get", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressGetProfile_Mongo},
		{Name: "BenchmarkStressGetProfile_Postgres", Route: "POST /profile/get", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressGetProfile_Postgres},
	}
}

func runStressGetProfile(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)

	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	userID := ds.PrimaryUserID
	now := ds.NowTime
	nowMs := ds.NowMs

	posts := make([]post_models.PostPayload, stressProfilePostPool)
	for i := 0; i < stressProfilePostPool; i++ {
		p := ds.Posts[i]
		p.UserID = userID
		p.CommentCount = 1
		posts[i] = p
	}

	switch mode {
	case test.StressModeRedis:
		ds.SeedUsersL1(b, ctx, 50)
		require.NoError(b, object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{ID: userID, UserID: userID, CreatedAt: nowMs, UpdatedAt: nowMs}))
		for i, p := range posts {
			cid := int64(650000 + i)
			require.NoError(b, object_cache_service.SetPostInObjectCache(ctx, p))
			require.NoError(b, object_cache_service.SetCommentInObjectCache(ctx, comment_models.CommentPayload{
				ID: cid, PostID: p.ID, UserID: userID, Content: fmt.Sprintf("Stress comment #%d", i),
				CreatedAt: now.UTC().Format(time.RFC3339), UpdatedAt: now.UTC().Format(time.RFC3339),
			}))
			require.NoError(b, redis.PostComments.ZAdd(ctx, p.ID, float64(p.CreatedAt), strconv.FormatInt(cid, 10)))
			require.NoError(b, redis.UserTimeline.ZAdd(ctx, userID, float64(p.CreatedAt), strconv.FormatInt(p.ID, 10)))
		}
		require.NoError(b, redis.UserRepostsIndex.ZAdd(ctx, userID, 0, variables.UserRepostsEmptyMarker))
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	r.POST("/profile/get", func(c *gin.Context) {
		c.Set("userID", userID)
		profile_handlers.GetProfileHandler(c)
	})
	payload, _ := json.Marshal(profile_models.GetProfileInput{TargetID: userID, Limit: stressProfilePostLimit})

	restorePrereqs := func() {
		if mode == test.StressModeMongo {
			for _, p := range posts {
				_ = redis.UserTimeline.ZAdd(ctx, userID, float64(p.CreatedAt), strconv.FormatInt(p.ID, 10))
			}
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, restorePrereqs)

		req := httptest.NewRequest(http.MethodPost, "/profile/get", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func BenchmarkStressGetProfile_Redis(b *testing.B) { runStressGetProfile(b, test.StressModeRedis) }
func BenchmarkStressGetProfile_Mongo(b *testing.B) { runStressGetProfile(b, test.StressModeMongo) }
func BenchmarkStressGetProfile_Postgres(b *testing.B) {
	runStressGetProfile(b, test.StressModePostgres)
}
