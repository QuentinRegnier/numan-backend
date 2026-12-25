package article_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseArticleBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkGetArticleHandler", Route: "POST /articles/get", Fn: BenchmarkGetArticleHandler},
		{Name: "BenchmarkListArticlesHandler", Route: "POST /articles/list", Fn: BenchmarkListArticlesHandler},
	}
}
