package repost_handlers_benchmark_test

import "testing"

func BenchmarkDeleteRepostHandler(b *testing.B) {
	r := setupRepostBench(b, 5402)
	payload := []byte(`{"post_id":5402}`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		doRepostBenchReq(b, r, "/repost/set", payload)
		b.StartTimer()
		doRepostBenchReq(b, r, "/repost/delete", payload)
	}
}
