package telemetry_handlers_benchmark_test

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/telemetry_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/telemetry_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

// BenchmarkSyncTelemetryStress simule une charge concurrente multi-utilisateurs
// (L1 Redis rempli : 32 utilisateurs, 100 posts multi-langues, mix client_newer/server_newer,
// batches de 25 événements cognitifs + ghost scrolls).
func BenchmarkSyncTelemetryStress(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = pkg.InitSnowflake(1)
	test.SetupTestRedisTB(b)

	const (
		numUsers = 32
		numPosts = 100
	)
	now := domain.NowMillis()
	for u := int64(1); u <= numUsers; u++ {
		seedTelemetryUserL1(b, u, 0.72, now-1000)
	}
	postIDs := seedTelemetryPostsL1(b, numPosts)

	events := make([]map[string]any, 0, 25)
	for i := 0; i < 25; i++ {
		pid := postIDs[i]
		if i%4 == 0 {
			events = append(events, map[string]any{"post_id": pid, "dwell_time_ms": 180})
		} else {
			events = append(events, map[string]any{
				"post_id":       pid,
				"dwell_time_ms": 3200,
				"is_clicked":    i%2 == 0,
				"deep_scroll":   i%3 == 0,
			})
		}
	}

	bodyNewer := marshalTelemetryBody(b, now, 0.72, events)
	bodyOlder := marshalTelemetryBody(b, now-60000, 0.72, events[:10])

	r := gin.New()
	var counter atomic.Int64
	r.Use(func(c *gin.Context) {
		idx := counter.Add(1)
		c.Set("trace_id", "stress-sync-telemetry")
		c.Set("userID", int64((idx%numUsers)+1))
		c.Next()
	})
	r.PATCH("/sync/telemetry", telemetry_handlers.SyncTelemetryHandler)

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		var local int64
		for pb.Next() {
			local++
			body := bodyNewer
			if local%5 == 0 {
				body = bodyOlder
			}
			req := httptest.NewRequest(http.MethodPatch, "/sync/telemetry", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != http.StatusOK && w.Code != http.StatusAccepted {
				b.Fatalf("expected 200/202, got %d: %s", w.Code, w.Body.String())
			}
		}
	})
}

// TestStressTelemetryFullCascade exerce la cascade complète L1 Redis -> L2 MongoDB (mtest) -> L3 PostgreSQL (mock)
// avec des données réalistes (vecteur 224 floats, UserSettings, TrustScore serveur).
func TestStressTelemetryFullCascade(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))

	mt.Run("L2_mongo_hit_and_L3_postgres_hit", func(mt *mtest.T) {
		gin.SetMode(gin.TestMode)
		require.NoError(t, pkg.InitSnowflake(1))
		_ = test.SetupTestRedis(t)
		restore := test.ResetCollections()
		defer restore()

		const userID int64 = 777
		now := domain.NowMillis()
		vec := make([]float32, variables.VectorDimTotal)
		vec[0] = 0.65
		langWeights := user_settings_models.DefaultLangWeights(variables.LangFR)
		langWeightsBytes, err := json.Marshal(langWeights)
		require.NoError(t, err)
		privacyBytes := []byte(`{}`)
		notifBytes := []byte(`{}`)
		displayBytes, err := json.Marshal(user_settings_models.DisplayAndContentSettings{Language: variables.LangFR})
		require.NoError(t, err)

		// Mock L3 PostgreSQL : auth.func_load_user_settings
		_, cleanupDB := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(
				[]string{"id", "user_id", "privacy", "notifications", "display_and_content", "telemetry_vector", "telemetry_tags", "telemetry_timestamp", "telemetry_lang_weights"},
				[][]driver.Value{
					{
						int64(77701),
						userID,
						privacyBytes,
						notifBytes,
						displayBytes,
						pq.Array(vec),
						pq.Array([]string{"go", "systems"}),
						now - 5000,
						langWeightsBytes,
					},
				},
			), nil
		}, nil)
		defer cleanupDB()

		// Mock L2 MongoDB : collections UserSettings & Users
		mongo.UserSettings = test.NewMockCollection(mt, "user_settings", map[string]reflect.Kind{
			"id":      reflect.Int64,
			"user_id": reflect.Int64,
		})
		mongo.Users = test.NewMockCollection(mt, "users", map[string]reflect.Kind{
			"id": reflect.Int64,
		})

		// Réponses Mongo : 1er miss user -> retour vide, puis UserSettings valide pour la cascade
		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, "test.users", mtest.FirstBatch),
			mtest.CreateCursorResponse(0, "test.user_settings", mtest.FirstBatch),
			mtest.CreateCursorResponse(0, "test.users", mtest.FirstBatch),
			mtest.CreateCursorResponse(0, "test.user_settings", mtest.FirstBatch, bson.D{
				{Key: "id", Value: int64(77701)},
				{Key: "user_id", Value: userID},
				{Key: "display_and_content", Value: bson.D{{Key: "language", Value: variables.LangFR}}},
				{Key: "telemetry_vector", Value: vec},
				{Key: "telemetry_tags", Value: []string{"go", "systems"}},
				{Key: "telemetry_timestamp", Value: now - 5000},
				{Key: "telemetry_lang_weights", Value: bson.M{"1": 0.9}},
			}),
		)

		r := buildTelemetryRouter(userID)
		vec64 := make([]float64, variables.VectorDimTotal)
		vec64[0] = 0.7
		body, err := json.Marshal(map[string]any{
			"schema_version": 1,
			"vector": map[string]any{
				"dims":   variables.VectorDimTotal,
				"values": vec64,
			},
			"meta": map[string]any{
				"confidence_score":  0.75,
				"client_updated_at": now,
			},
			"top_tags": []string{"go", "systems"},
		})
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPatch, "/sync/telemetry", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.True(t, w.Code == http.StatusOK || w.Code == http.StatusAccepted, "got %d: %s", w.Code, w.Body.String())
		var out telemetry_models.SyncTelemetryOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		require.NotEmpty(t, out.Status)
	})
}
