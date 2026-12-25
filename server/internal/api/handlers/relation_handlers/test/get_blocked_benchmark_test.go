package relation_handlers_benchmark_test

import (
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

func BenchmarkGetBlockedUsersHandler(b *testing.B) {
	r := seedRelBench(b)
	seedPopulatedRelations(b, 1001, variables.RelationStateBlocked, 20)

	payload := []byte(`{"limit":20,"offset":0}`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doRelBenchReq(b, r, http.MethodPost, "/block/get", payload)
	}
}
