package search_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseSearchBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkAutocompleteTagHandler", Route: "POST /search/autocomplete/tags", Fn: BenchmarkAutocompleteTagHandler},
		{Name: "BenchmarkAutocompleteTextHandler", Route: "POST /search/autocomplete/text", Fn: BenchmarkAutocompleteTextHandler},
		{Name: "BenchmarkSearchPostHandler", Route: "POST /search/post", Fn: BenchmarkSearchPostHandler},
	}
}
