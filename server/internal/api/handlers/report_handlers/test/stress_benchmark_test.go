package report_handlers_benchmark_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/stretchr/testify/require"
)

const (
	stressReportPoolSize  = 200
	stressReportBatchSize = 20
)

func stressReportBenchmarks() []test.StressBenchEntry {
	vol := fmt.Sprintf("%d/%d targets", stressReportBatchSize, stressReportPoolSize)
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressCreateReportBatch20_Redis", Route: "POST /report", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressCreateReportBatch20_Redis},
		{Name: "BenchmarkStressCreateReportBatch20_Mongo", Route: "POST /report", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressCreateReportBatch20_Mongo},
		{Name: "BenchmarkStressCreateReportBatch20_Postgres", Route: "POST /report", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressCreateReportBatch20_Postgres},
	}
}

func benchStressCreateReportBatch(b *testing.B, mode string) {
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	ids := make([]string, 0, stressReportBatchSize)
	for i := 0; i < stressReportBatchSize; i++ {
		ids = append(ids, fmt.Sprintf("%d", ds.Posts[i].ID))
	}
	payload := []byte(fmt.Sprintf(`{"target_type":0,"target_ids":[%s],"category":1,"reason":"spam wave"}`, strings.Join(ids, ",")))

	if mode == test.StressModePostgres {
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := setupReportRouter(ds.PrimaryUserID)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)

		req := httptest.NewRequest(http.MethodPost, "/report", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code < 200 || w.Code >= 300 {
			b.Fatalf("mode=%s expected 2xx, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func BenchmarkStressCreateReportBatch20_Redis(b *testing.B) {
	benchStressCreateReportBatch(b, test.StressModeRedis)
}
func BenchmarkStressCreateReportBatch20_Mongo(b *testing.B) {
	benchStressCreateReportBatch(b, test.StressModeMongo)
}
func BenchmarkStressCreateReportBatch20_Postgres(b *testing.B) {
	benchStressCreateReportBatch(b, test.StressModePostgres)
}
