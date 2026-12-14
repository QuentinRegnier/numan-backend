package relation_handlers_benchmark_test

import (
	"net/http"
	"testing"
)

func BenchmarkFriendHandler(b *testing.B) {
	r := seedRelBench(b)
	payload := []byte(`{"target_id":2002}`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doRelBenchReq(b, r, http.MethodPost, "/friend/set", payload)
	}
}

func BenchmarkUnFriendHandler(b *testing.B) {
	r := seedRelBench(b)
	payload := []byte(`{"target_id":2002}`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		doRelBenchReq(b, r, http.MethodPost, "/friend/set", payload)
		b.StartTimer()
		doRelBenchReq(b, r, http.MethodDelete, "/friend/delete", payload)
	}
}
