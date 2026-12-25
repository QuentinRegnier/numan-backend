package media_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/media_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

const stressMediaPoolSize = 50

func newMediaStressRouter(b *testing.B, uid int64) *gin.Engine {
	b.Helper()
	gin.SetMode(gin.TestMode)
	b.Setenv("WATERMARK_HMAC_SECRET", "bench-watermark-hmac-secret-32-bytes!")
	b.Setenv("WATERMARK_SERVICE_URL", "https://media.numan.app")

	r := gin.New()
	r.POST("/media/sign", func(c *gin.Context) {
		c.Set("userID", uid)
		media_handlers.SignMediaHandler(c)
	})
	return r
}

func stressMediaBenchmarks() []test.StressBenchEntry {
	vol := fmt.Sprintf("10/%d media", stressMediaPoolSize)
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressSignMedia_Redis", Route: "POST /media/sign", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressSignMedia_Redis},
		{Name: "BenchmarkStressSignMedia_Mongo", Route: "POST /media/sign", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressSignMedia_Mongo},
		{Name: "BenchmarkStressSignMedia_Postgres", Route: "POST /media/sign", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressSignMedia_Postgres},
	}
}

func runStressSignMedia(b *testing.B, mode string) {
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())

	mediaIDs := make([]int64, 0, 10)
	medias := make([]media_models.MediaPayload, 0, stressMediaPoolSize)
	for i := 0; i < stressMediaPoolSize; i++ {
		mid := int64(500000 + i)
		m := media_models.MediaPayload{
			ID:          mid,
			OwnerID:     ds.PrimaryUserID,
			StoragePath: fmt.Sprintf("posts/%d.avif", mid),
			Visibility:  variables.MediaVisibilityPublic,
			CreatedAt:   ds.NowMs,
			UpdatedAt:   ds.NowMs,
		}
		medias = append(medias, m)
		if i < 10 {
			mediaIDs = append(mediaIDs, mid)
		}
	}

	ds.Posts[0].MediaIDs = mediaIDs
	ds.Posts[0].HasMedia = true
	hotPost := ds.Posts[0]
	env.SeedRealDataset(b, ctx, ds)
	_, err := env.MongoDB.Collection("content.posts").UpdateOne(ctx, bson.M{"id": hotPost.ID}, bson.M{"$set": bson.M{"media_ids": mediaIDs, "has_media": true}})
	require.NoError(b, err)

	switch mode {
	case test.StressModeRedis:
		ds.SeedPostsL1(b, ctx, 50)
		for _, m := range medias {
			require.NoError(b, object_cache_service.SetMediaInObjectCache(ctx, m))
		}
		require.NoError(b, object_cache_service.SetPostInObjectCache(ctx, hotPost))
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := newMediaStressRouter(b, ds.PrimaryUserID)
	payload, _ := json.Marshal(media_models.SignMediaInput{
		MediaID: medias[0].ID,
		PostID:  hotPost.ID,
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)

		req := httptest.NewRequest(http.MethodPost, "/media/sign", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func BenchmarkStressSignMedia_Redis(b *testing.B)    { runStressSignMedia(b, test.StressModeRedis) }
func BenchmarkStressSignMedia_Mongo(b *testing.B)    { runStressSignMedia(b, test.StressModeMongo) }
func BenchmarkStressSignMedia_Postgres(b *testing.B) { runStressSignMedia(b, test.StressModePostgres) }
