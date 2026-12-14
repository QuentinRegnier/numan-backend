package repost_handlers_benchmark_test

import "testing"

func BenchmarkGetUserRepostsHandler(b *testing.B) {
	r := setupRepostBench(b, 5403)
	doRepostBenchReq(b, r, "/repost/set", []byte(`{"post_id":5403}`))
	payload := []byte(`{"user_id":2002,"limit":1,"offset":0}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doRepostBenchReq(b, r, "/repost/user/get", payload)
	}
}
