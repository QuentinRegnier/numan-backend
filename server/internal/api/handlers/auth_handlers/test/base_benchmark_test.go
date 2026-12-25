package auth_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseAuthBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkAddCertificationHandler", Route: "POST /certification", Fn: BenchmarkAddCertificationHandler},
		{Name: "BenchmarkDeleteSessionHandler", Route: "DELETE /session/delete", Fn: BenchmarkDeleteSessionHandler},
		{Name: "BenchmarkLoginHandler", Route: "POST /login", Fn: BenchmarkLoginHandler},
		{Name: "BenchmarkLogoutHandler", Route: "POST /logout", Fn: BenchmarkLogoutHandler},
		{Name: "BenchmarkGetSessionsHandler", Route: "GET /session/get", Fn: BenchmarkGetSessionsHandler},
		{Name: "BenchmarkSignUpHandler", Route: "POST /signup", Fn: BenchmarkSignUpHandler},
	}
}
