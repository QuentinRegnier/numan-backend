package admin_map_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers/map_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/map_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

const stressPOICount = 50

func setupAdminMapStressInfra(b *testing.B, env *test.RealBenchEnv, mode string, ds *test.StressDataset) {
	b.Helper()
	ctx := context.Background()
	now := ds.NowMs
	env.SeedRealDataset(b, ctx, ds)

	poiDocs := make([]any, 0, stressPOICount)
	for i := 0; i < stressPOICount && i < len(ds.POIs); i++ {
		p := ds.POIs[i]
		_, err := env.Postgres.ExecContext(ctx, `
			INSERT INTO content.pois (id, type, title, description, latitude, longitude, address, rating, visibility, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 0, $9, $9)
			ON CONFLICT (id) DO NOTHING
		`, p.ID, int16(p.Type), p.Title, p.Description, p.Latitude, p.Longitude, p.Address, float64(4.5), now)
		require.NoError(b, err)

		poiDocs = append(poiDocs, bson.D{
			{Key: "id", Value: p.ID},
			{Key: "type", Value: int32(p.Type)},
			{Key: "title", Value: p.Title},
			{Key: "description", Value: p.Description},
			{Key: "latitude", Value: p.Latitude},
			{Key: "longitude", Value: p.Longitude},
			{Key: "address", Value: p.Address},
			{Key: "created_at", Value: now},
			{Key: "updated_at", Value: now},
		})
	}
	if len(poiDocs) > 0 {
		_, err := env.MongoDB.Collection("content.pois").InsertMany(ctx, poiDocs)
		require.NoError(b, err)
	}

	if mode == test.StressModeRedis {
		for i := 0; i < stressPOICount && i < len(ds.POIs); i++ {
			require.NoError(b, object_cache_service.SetPOIInObjectCache(ctx, ds.POIs[i]))
		}
	}
	if mode == test.StressModePostgres {
		require.NoError(b, env.CleanMongo(ctx))
	}
}

func makeMapFullStressRouter() *gin.Engine {
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("userID", int64(4001))
		c.Set("user_grade", variables.UserGradeAdmin)
		c.Next()
	})
	r.POST("/admin/map/poi/set", map_handlers.SetPOIHandler)
	r.PUT("/admin/map/poi/update", map_handlers.UpdatePOIHandler)
	r.DELETE("/admin/map/poi/delete", map_handlers.DeletePOIHandler)
	r.POST("/admin/map/poi/import", map_handlers.ImportPOIsHandler)
	return r
}

func runStressSetPOI(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))

	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupAdminMapStressInfra(b, env, mode, ds)
	r := makeMapFullStressRouter()

	payload, _ := json.Marshal(map_models.SetPOIInput{
		ID: ds.HotPOIID, Type: 2, Title: "Les Deux Magots", Description: "Café littéraire",
		Latitude: 48.8540, Longitude: 2.3331, Address: "Paris", Rating: 4.5,
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPost, "/admin/map/poi/set", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func runStressUpdatePOI(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))

	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupAdminMapStressInfra(b, env, mode, ds)
	r := makeMapFullStressRouter()

	title := "Updated Stress POI"
	payload, _ := json.Marshal(map_models.UpdatePOIInput{ID: ds.HotPOIID, Title: &title})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPut, "/admin/map/poi/update", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func runStressDeletePOI(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))

	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupAdminMapStressInfra(b, env, mode, ds)
	r := makeMapFullStressRouter()
	ctx := context.Background()

	payload, _ := json.Marshal(map_models.DeletePOIInput{POIIDs: []int64{ds.HotPOIID}})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			require.NoError(b, object_cache_service.SetPOIInObjectCache(ctx, ds.POIs[0]))
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, nil)
		}
		req := httptest.NewRequest(http.MethodDelete, "/admin/map/poi/delete", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func runStressImportPOIs(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))

	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupAdminMapStressInfra(b, env, mode, ds)
	r := makeMapFullStressRouter()

	pois := make([]map_models.CreatePOIItemInput, 0, stressPOICount)
	for i := 0; i < stressPOICount && i < len(ds.POIs); i++ {
		p := ds.POIs[i]
		pois = append(pois, map_models.CreatePOIItemInput{
			ID:          p.ID,
			Type:        p.Type,
			Title:       p.Title,
			Description: p.Description,
			Latitude:    p.Latitude,
			Longitude:   p.Longitude,
			Address:     p.Address,
			Rating:      4.5,
		})
	}
	payload, err := json.Marshal(map_models.ImportPOIsInput{POIs: pois})
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPost, "/admin/map/poi/import", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func BenchmarkStressSetPOI_Redis(b *testing.B)    { runStressSetPOI(b, test.StressModeRedis) }
func BenchmarkStressSetPOI_Mongo(b *testing.B)    { runStressSetPOI(b, test.StressModeMongo) }
func BenchmarkStressSetPOI_Postgres(b *testing.B) { runStressSetPOI(b, test.StressModePostgres) }

func BenchmarkStressUpdatePOI_Redis(b *testing.B)    { runStressUpdatePOI(b, test.StressModeRedis) }
func BenchmarkStressUpdatePOI_Mongo(b *testing.B)    { runStressUpdatePOI(b, test.StressModeMongo) }
func BenchmarkStressUpdatePOI_Postgres(b *testing.B) { runStressUpdatePOI(b, test.StressModePostgres) }

func BenchmarkStressDeletePOI_Redis(b *testing.B)    { runStressDeletePOI(b, test.StressModeRedis) }
func BenchmarkStressDeletePOI_Mongo(b *testing.B)    { runStressDeletePOI(b, test.StressModeMongo) }
func BenchmarkStressDeletePOI_Postgres(b *testing.B) { runStressDeletePOI(b, test.StressModePostgres) }

func BenchmarkStressImportPOIs_Redis(b *testing.B) { runStressImportPOIs(b, test.StressModeRedis) }
func BenchmarkStressImportPOIs_Mongo(b *testing.B) { runStressImportPOIs(b, test.StressModeMongo) }
func BenchmarkStressImportPOIs_Postgres(b *testing.B) {
	runStressImportPOIs(b, test.StressModePostgres)
}

func stressAdminMapBenchmarks() []test.StressBenchEntry {
	vol := fmt.Sprintf("%d POIs", stressPOICount)
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressSetPOI_Redis", Route: "POST /admin/map/poi/set", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressSetPOI_Redis},
		{Name: "BenchmarkStressSetPOI_Mongo", Route: "POST /admin/map/poi/set", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressSetPOI_Mongo},
		{Name: "BenchmarkStressSetPOI_Postgres", Route: "POST /admin/map/poi/set", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressSetPOI_Postgres},

		{Name: "BenchmarkStressUpdatePOI_Redis", Route: "PUT /admin/map/poi/update", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressUpdatePOI_Redis},
		{Name: "BenchmarkStressUpdatePOI_Mongo", Route: "PUT /admin/map/poi/update", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressUpdatePOI_Mongo},
		{Name: "BenchmarkStressUpdatePOI_Postgres", Route: "PUT /admin/map/poi/update", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressUpdatePOI_Postgres},

		{Name: "BenchmarkStressDeletePOI_Redis", Route: "DELETE /admin/map/poi/delete", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressDeletePOI_Redis},
		{Name: "BenchmarkStressDeletePOI_Mongo", Route: "DELETE /admin/map/poi/delete", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressDeletePOI_Mongo},
		{Name: "BenchmarkStressDeletePOI_Postgres", Route: "DELETE /admin/map/poi/delete", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressDeletePOI_Postgres},

		{Name: "BenchmarkStressImportPOIs_Redis", Route: "POST /admin/map/poi/import", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressImportPOIs_Redis},
		{Name: "BenchmarkStressImportPOIs_Mongo", Route: "POST /admin/map/poi/import", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressImportPOIs_Mongo},
		{Name: "BenchmarkStressImportPOIs_Postgres", Route: "POST /admin/map/poi/import", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressImportPOIs_Postgres},
	}
}
