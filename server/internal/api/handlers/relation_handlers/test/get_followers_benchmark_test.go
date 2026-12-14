package relation_handlers_benchmark_test

import (
	"database/sql/driver"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func BenchmarkGetFollowersHandler(b *testing.B) {
	r := seedRelBench(b)
	_, cleanup := test.SetupMockDB(&testing.T{}, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"id"}, nil), nil
	}, nil)
	b.Cleanup(cleanup)

	payload := []byte(`{"target_id":2002,"limit":20,"offset":0}`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doRelBenchReq(b, r, http.MethodPost, "/follow/get", payload)
	}
}
