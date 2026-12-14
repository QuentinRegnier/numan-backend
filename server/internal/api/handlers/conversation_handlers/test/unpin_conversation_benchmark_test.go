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

func BenchmarkUnpinConversationHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedisTB(b)
	seedConvBench(b, 6405, 301, 302)
	_, cleanup := test.SetupMockDB(&testing.T{}, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"pinned_index"}, nil), nil
	}, nil)
	b.Cleanup(cleanup)

	r := gin.New()
	r.POST("/conversation/pin", func(c *gin.Context) {
		c.Set("userID", int64(301))
		conversation_handlers.PinConversationHandler(c)
	})
	r.DELETE("/conversation/unpin", func(c *gin.Context) {
		c.Set("userID", int64(301))
		conversation_handlers.UnpinConversationHandler(c)
	})
	pinPayload, _ := json.Marshal(conversation_models.PinConversationInput{ConversationID: 6405})
	unpinPayload, _ := json.Marshal(conversation_models.UnpinConversationInput{ConversationID: 6405})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		doConvBenchReq(b, r, http.MethodPost, "/conversation/pin", pinPayload)
		b.StartTimer()
		doConvBenchReq(b, r, http.MethodDelete, "/conversation/unpin", unpinPayload)
	}
}
