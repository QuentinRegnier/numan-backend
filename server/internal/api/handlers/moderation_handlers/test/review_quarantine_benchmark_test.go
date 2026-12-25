package moderation_handlers_benchmark_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/moderation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkReviewQuarantineHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	require.NoError(b, pkg.InitSnowflake(1))
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupModStressInfra(b, test.StressModeRedis, ds)

	r := gin.New()
	r.POST("/moderation/quarantine/review", func(c *gin.Context) {
		c.Set("userID", int64(3001))
		c.Set("user_grade", variables.UserGradeAdmin)
		moderation_handlers.ReviewQuarantineHandler(c)
	})

	payload, _ := json.Marshal(moderation_models.ReviewQuarantineInput{
		MediaID:  70,
		PostID:   ds.HotPostID,
		Decision: "approve",
		Reason:   "Image conforme",
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doModBenchReq(b, r, http.MethodPost, "/moderation/quarantine/review", payload)
	}
}
