package article_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseAdminArticleBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkCreateArticleHandler", Route: "POST /admin/articles/create", Fn: BenchmarkCreateArticleHandler},
		{Name: "BenchmarkCreateArticleHandler_Alias", Route: "POST /admin/articles/set", Fn: BenchmarkCreateArticleHandler_Alias},
		{Name: "BenchmarkUpdateArticleHandler", Route: "PUT /admin/articles/update", Fn: BenchmarkUpdateArticleHandler},
		{Name: "BenchmarkDeleteArticleHandler", Route: "DELETE /admin/articles/delete", Fn: BenchmarkDeleteArticleHandler},
		{Name: "BenchmarkUploadArticleAssetHandler", Route: "POST /admin/articles/media/upload", Fn: BenchmarkUploadArticleAssetHandler},
		{Name: "BenchmarkUploadArticleAssetHandler_Alias", Route: "POST /admin/articles/upload", Fn: BenchmarkUploadArticleAssetHandler_Alias},
	}
}
