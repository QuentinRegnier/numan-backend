package variables_handlers_benchmark_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers/variables_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

func setupVariablesStressInfra(b *testing.B, env *test.RealBenchEnv, mode string, ds *test.StressDataset) {
	b.Helper()
	ctx := context.Background()
	env.SeedRealDataset(b, ctx, ds)

	_, err := env.Postgres.ExecContext(ctx, `
		INSERT INTO auth.users (id, username, email, password_hash, first_name, last_name, bio, grade, trust_score, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (id) DO NOTHING
	`, int64(4001), "admin_bench", "admin@numan.test", "pw-hash-ok", "Admin", "Bench", "", int64(variables.UserGradeAdmin), float64(1.0), ds.NowMs, ds.NowMs)
	require.NoError(b, err)

	_, err = env.MongoDB.Collection("auth.users").InsertOne(ctx, bson.D{
		{Key: "id", Value: int64(4001)},
		{Key: "username", Value: "admin_bench"},
		{Key: "email", Value: "admin@numan.test"},
		{Key: "grade", Value: int32(variables.UserGradeAdmin)},
		{Key: "created_at", Value: ds.NowMs},
		{Key: "updated_at", Value: ds.NowMs},
	})
	require.NoError(b, err)

	if mode == test.StressModeRedis {
		require.NoError(b, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
			ID:       4001,
			Username: "admin_bench",
			Grade:    variables.UserGradeAdmin,
		}))
	}
	if mode == test.StressModePostgres {
		require.NoError(b, env.CleanMongo(ctx))
	}
}

func makeVariablesFullRouter() *gin.Engine {
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("userID", int64(4001))
		c.Set("user_grade", variables.UserGradeAdmin)
		c.Next()
	})
	r.GET("/admin/variables/get", variables_handlers.GetVariablesHandler)
	r.PATCH("/admin/variables/update", variables_handlers.UpdateVariablesHandler)
	return r
}

func runStressGetVariables(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupVariablesStressInfra(b, env, mode, ds)
	r := makeVariablesFullRouter()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doBenchJSONRequest(b, r, http.MethodGet, "/admin/variables/get", nil)
	}
}

func runStressUpdateVariables(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupVariablesStressInfra(b, env, mode, ds)

	origFeedPageSize := variables.FeedPageSize
	b.Cleanup(func() { variables.FeedPageSize = origFeedPageSize })

	r := makeVariablesFullRouter()
	payload := []byte(`{"FeedPageSize": 60}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doBenchJSONRequest(b, r, http.MethodPatch, "/admin/variables/update", payload)
	}
}

func BenchmarkStressGetVariables_Redis(b *testing.B) {
	runStressGetVariables(b, test.StressModeRedis)
}
func BenchmarkStressGetVariables_Mongo(b *testing.B) {
	runStressGetVariables(b, test.StressModeMongo)
}
func BenchmarkStressGetVariables_Postgres(b *testing.B) {
	runStressGetVariables(b, test.StressModePostgres)
}

func BenchmarkStressUpdateVariables_Redis(b *testing.B) {
	runStressUpdateVariables(b, test.StressModeRedis)
}
func BenchmarkStressUpdateVariables_Mongo(b *testing.B) {
	runStressUpdateVariables(b, test.StressModeMongo)
}
func BenchmarkStressUpdateVariables_Postgres(b *testing.B) {
	runStressUpdateVariables(b, test.StressModePostgres)
}

func stressVariablesBenchmarks() []test.StressBenchEntry {
	const vol = "200 users"
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressGetVariables_Redis", Route: "GET /admin/variables/get", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressGetVariables_Redis},
		{Name: "BenchmarkStressGetVariables_Mongo", Route: "GET /admin/variables/get", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressGetVariables_Mongo},
		{Name: "BenchmarkStressGetVariables_Postgres", Route: "GET /admin/variables/get", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressGetVariables_Postgres},

		{Name: "BenchmarkStressUpdateVariables_Redis", Route: "PATCH /admin/variables/update", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressUpdateVariables_Redis},
		{Name: "BenchmarkStressUpdateVariables_Mongo", Route: "PATCH /admin/variables/update", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressUpdateVariables_Mongo},
		{Name: "BenchmarkStressUpdateVariables_Postgres", Route: "PATCH /admin/variables/update", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressUpdateVariables_Postgres},
	}
}
