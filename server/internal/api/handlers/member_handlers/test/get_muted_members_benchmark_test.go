package member_handlers_benchmark_test

import (
	"database/sql/driver"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/member_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
)

func BenchmarkGetMutedMembersHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedisTB(b)
	seedMemberBenchL1(b, 7107, 1001, 1002, variables.MemberRoleNormal)
	_, cleanup := test.SetupMockDB(&testing.T{}, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"id"}, nil), nil
	}, nil)
	b.Cleanup(cleanup)

	r := gin.New()
	r.POST("/conversations/members/muted", func(c *gin.Context) {
		c.Set("userID", int64(1001))
		member_handlers.GetMutedMembersHandler(c)
	})
	payload := []byte(`{"conversation_id":7107,"limit":20,"offset":0}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doMemberBenchReq(b, r, http.MethodPost, "/conversations/members/muted", payload)
	}
}
