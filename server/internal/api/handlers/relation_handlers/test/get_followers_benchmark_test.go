package relation_handlers_benchmark_test

import (
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

func BenchmarkGetFollowersHandler(b *testing.B) {
	r := seedRelBench(b)
	seedPopulatedRelations(b, 2002, variables.RelationStateFollow, 20)

	payload := []byte(`{"target_id":2002,"limit":20,"offset":0}`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doRelBenchReq(b, r, http.MethodPost, "/follow/get", payload)
	}
}
