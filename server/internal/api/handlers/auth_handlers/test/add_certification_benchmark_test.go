package auth_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/auth_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

func BenchmarkAddCertificationHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	require.NoError(b, env.CleanMongo(ctx))
	require.NoError(b, pkg.InitSnowflake(1))

	userID := ds.PrimaryUserID
	r := gin.New()
	r.POST("/certification", func(c *gin.Context) {
		c.Set("userID", userID)
		auth_handlers.AddCertificationHandler(c)
	})

	payload, _ := json.Marshal(auth_models.AddCertificationInput{
		Prestataire:     "federation_francaise",
		CertificationID: "LIC-98765",
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		_, _ = env.Postgres.ExecContext(ctx, `UPDATE auth.users SET badges = '{}'::jsonb WHERE id = $1`, userID)
		_, _ = env.MongoDB.Collection("auth.users").UpdateOne(ctx, bson.M{"id": userID}, bson.M{"$set": bson.M{"badges": bson.M{}}})
		_ = redis.UsersAuth.DeleteObject(ctx, userID)
		_ = redis.UsersLite.DeleteObject(ctx, userID)
		b.StartTimer()
		req := httptest.NewRequest(http.MethodPost, "/certification", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
