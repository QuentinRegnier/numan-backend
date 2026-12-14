package moderation_handlers_benchmark_test

import (
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/moderation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
)

func BenchmarkTakedownContentHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedisTB(b)
	_, cleanup := test.SetupMockDB(&testing.T{}, nil, func(query string, args []driver.NamedValue) (driver.Result, error) {
		return driver.RowsAffected(1), nil
	})
	b.Cleanup(cleanup)

	r := gin.New()
	r.POST("/moderation/content/takedown", func(c *gin.Context) {
		c.Set("userID", int64(9001))
		moderation_handlers.TakedownContentHandler(c)
	})
	payload, _ := json.Marshal(moderation_models.TakedownContentInput{TargetType: variables.ReportTargetPost, TargetID: 12345, Reason: "Contenu illicite vérifié"})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doModBenchReq(b, r, http.MethodPost, "/moderation/content/takedown", payload)
	}
}
