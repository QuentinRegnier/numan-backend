package conversation_handlers_benchmark_test

import (
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/conversation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/gin-gonic/gin"
)

func BenchmarkGetUserConversationsHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedisTB(b)
	seedConvBench(b, 6302, 301, 302)
	_, cleanup := test.SetupMockDB(&testing.T{}, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"id"}, nil), nil
	}, nil)
	b.Cleanup(cleanup)

	r := gin.New()
	r.POST("/conversation/user/get", func(c *gin.Context) {
		c.Set("userID", int64(301))
		conversation_handlers.GetUserConversationsHandler(c)
	})
	payload, _ := json.Marshal(conversation_models.GetUserConversationsInput{Limit: 1, Offset: 0})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doConvBenchReq(b, r, http.MethodPost, "/conversation/user/get", payload)
	}
}
