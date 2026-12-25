package auth_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/auth_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/cuckoo"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/gin-gonic/gin"
	cuckoolib "github.com/seiflotfy/cuckoofilter"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

const stressSessionsCount = 50

func seedStressSessionsL1(ctx context.Context, userID int64, count int, now, exp int64) {
	for i := 0; i < count; i++ {
		_ = cache_service.SetSessionInCache(ctx, auth_models.SessionsPayload{
			ID:                     int64(5500 + i),
			UserID:                 userID,
			MasterToken:            fmt.Sprintf("master-stress-%d", i),
			FirebaseInstallationID: fmt.Sprintf("fid-stress-%d", i),
			CreatedAt:              now - int64(i)*1000,
			ExpiresAt:              exp,
		})
	}
}

func seedStressSessionsMongo(b *testing.B, ctx context.Context, env *test.RealBenchEnv, userID int64, count int, now, exp int64) {
	b.Helper()
	docs := make([]any, 0, count)
	for i := 0; i < count; i++ {
		docs = append(docs, bson.D{
			{Key: "id", Value: int64(5500 + i)},
			{Key: "user_id", Value: userID},
			{Key: "master_token", Value: fmt.Sprintf("master-stress-%d", i)},
			{Key: "firebase_installation_id", Value: fmt.Sprintf("fid-stress-%d", i)},
			{Key: "device_info", Value: fmt.Sprintf(`{"os":"iOS","device":"iPhone-%d"}`, i)},
			{Key: "ip_history", Value: bson.A{fmt.Sprintf("192.0.2.%d", (i%250)+1)}},
			{Key: "created_at", Value: now - int64(i)*1000},
			{Key: "expires_at", Value: exp},
		})
	}
	if len(docs) > 0 {
		_, err := env.MongoDB.Collection("auth.sessions").InsertMany(ctx, docs)
		require.NoError(b, err)
	}
}

func seedStressSessionsPostgres(b *testing.B, ctx context.Context, env *test.RealBenchEnv, userID int64, count int, now, exp int64) {
	b.Helper()
	_, err := env.Postgres.ExecContext(ctx, `DELETE FROM auth.sessions WHERE user_id = $1`, userID)
	require.NoError(b, err)
	for i := 0; i < count; i++ {
		_, err = env.Postgres.ExecContext(ctx, `
			INSERT INTO auth.sessions (id, user_id, master_token, firebase_installation_id, device_info, ip_history, created_at, expires_at)
			VALUES ($1, $2, $3, $4, $5::jsonb, $6::inet[], $7, $8)
			ON CONFLICT (id) DO NOTHING
		`,
			int64(5500+i),
			userID,
			fmt.Sprintf("master-stress-%d", i),
			fmt.Sprintf("fid-stress-%d", i),
			fmt.Sprintf(`{"os":"iOS","device":"iPhone-%d"}`, i),
			fmt.Sprintf(`{192.0.2.%d}`, (i%250)+1),
			now-int64(i)*1000,
			exp,
		)
		require.NoError(b, err)
	}
}

// 1. POST /certification
func runStressAddCertification(b *testing.B, mode string) {
	b.Helper()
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
		_ = redis.UsersAuth.DeleteObject(ctx, userID)
		_ = redis.UsersLite.DeleteObject(ctx, userID)
		b.StartTimer()
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPost, "/certification", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200 in mode %s, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

// 2. DELETE /session/delete
func runStressDeleteSession(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	userID := ds.PrimaryUserID
	now := ds.NowMs
	exp := now + int64(24*time.Hour/time.Millisecond)
	targetSess := auth_models.SessionsPayload{
		ID:                     5500,
		UserID:                 userID,
		MasterToken:            "master-stress-0",
		FirebaseInstallationID: "fid-stress-0",
		CreatedAt:              now,
		ExpiresAt:              exp,
	}

	seedStressSessionsPostgres(b, ctx, env, userID, stressSessionsCount, now, exp)
	seedStressSessionsMongo(b, ctx, env, userID, stressSessionsCount, now, exp)

	switch mode {
	case test.StressModeRedis:
		seedStressSessionsL1(ctx, userID, stressSessionsCount, now, exp)
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	r.DELETE("/session/delete", func(c *gin.Context) {
		c.Set("userID", userID)
		auth_handlers.DeleteSessionHandler(c)
	})

	payload, _ := json.Marshal(auth_models.DeleteSessionInput{SessionID: targetSess.ID})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			require.NoError(b, cache_service.SetSessionInCache(ctx, targetSess))
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, nil)
		}
		req := httptest.NewRequest(http.MethodDelete, "/session/delete", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200 in mode %s, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

// 3. POST /login
func runStressLogin(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	require.NoError(b, pkg.InitSnowflake(1))
	b.Setenv("JWT_SECRET", "bench-jwt-secret-key")
	b.Setenv("NUMAN_IDENTITY_HMAC_SECRET", "bench-hmac-secret-key")

	primary := ds.Users[0]
	const pass = "SecretPass123"
	_, err := env.Postgres.ExecContext(ctx, `UPDATE auth.users SET password_hash = $1 WHERE id = $2`, pass, primary.Lite.ID)
	require.NoError(b, err)
	_, err = env.MongoDB.Collection("auth.users").UpdateOne(ctx,
		bson.M{"id": primary.Lite.ID},
		bson.M{"$set": bson.M{"password_hash": pass}},
	)
	require.NoError(b, err)

	if mode == test.StressModePostgres {
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	r.POST("/login", auth_handlers.LoginHandler)

	payload, _ := json.Marshal(auth_models.LoginInput{
		Email:                  primary.Email,
		PasswordHash:           pass,
		FirebaseInstallationID: "fb-login-stress",
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPost, "/login", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200 in mode %s, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

// 4. POST /logout
func runStressLogout(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	userID := ds.PrimaryUserID
	now := ds.NowMs
	exp := now + int64(24*time.Hour/time.Millisecond)
	targetSess := auth_models.SessionsPayload{
		ID:                     5500,
		UserID:                 userID,
		MasterToken:            "master-stress-0",
		FirebaseInstallationID: "fid-stress-0",
		CreatedAt:              now,
		ExpiresAt:              exp,
	}

	seedStressSessionsPostgres(b, ctx, env, userID, stressSessionsCount, now, exp)
	seedStressSessionsMongo(b, ctx, env, userID, stressSessionsCount, now, exp)

	switch mode {
	case test.StressModeRedis:
		seedStressSessionsL1(ctx, userID, stressSessionsCount, now, exp)
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	r.POST("/logout", func(c *gin.Context) {
		c.Set("userID", userID)
		c.Set("firebase_installation_id", targetSess.FirebaseInstallationID)
		auth_handlers.LogoutHandler(c)
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			require.NoError(b, cache_service.SetSessionInCache(ctx, targetSess))
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, nil)
		}
		req := httptest.NewRequest(http.MethodPost, "/logout", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200 in mode %s, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

// 5. GET /session/get
func runStressGetSessions(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	userID := ds.PrimaryUserID
	now := ds.NowMs
	exp := now + int64(24*time.Hour/time.Millisecond)

	seedStressSessionsPostgres(b, ctx, env, userID, stressSessionsCount, now, exp)
	seedStressSessionsMongo(b, ctx, env, userID, stressSessionsCount, now, exp)

	switch mode {
	case test.StressModeRedis:
		seedStressSessionsL1(ctx, userID, stressSessionsCount, now, exp)
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	r.GET("/session/get", func(c *gin.Context) {
		c.Set("userID", userID)
		auth_handlers.GetSessionsHandler(c)
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodGet, "/session/get", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200 in mode %s, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

// 6. POST /signup
func runStressSignUp(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	require.NoError(b, pkg.InitSnowflake(1))
	b.Setenv("JWT_SECRET", "bench-jwt-secret-key")
	b.Setenv("NUMAN_IDENTITY_HMAC_SECRET", "bench-hmac-secret-key")

	prevCuckoo := cuckoo.GlobalCuckoo
	filter := cuckoolib.NewFilter(100000)
	for _, u := range ds.Users {
		filter.Insert([]byte(strings.ToLower(u.Lite.Username)))
	}
	cuckoo.GlobalCuckoo = filter
	b.Cleanup(func() { cuckoo.GlobalCuckoo = prevCuckoo })

	if mode == test.StressModePostgres {
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	r.POST("/signup", auth_handlers.SignUpHandler)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		b.StopTimer()
		payload, _ := json.Marshal(auth_models.SignUpInput{
			Username:               fmt.Sprintf("StressUser%d", i),
			Email:                  fmt.Sprintf("stress.user.%d@numan.app", i),
			Phone:                  fmt.Sprintf("+33622%06d", i%1000000),
			PasswordHash:           "SuperSecretPass123",
			FirstName:              "Stress",
			LastName:               "User",
			Birthdate:              "15051995",
			Gender:                 1,
			FirebaseInstallationID: fmt.Sprintf("fb-stress-%d", i),
		})
		b.StartTimer()
		req := httptest.NewRequest(http.MethodPost, "/signup", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200 in mode %s, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func BenchmarkStressAddCertification_Redis(b *testing.B) {
	runStressAddCertification(b, test.StressModeRedis)
}
func BenchmarkStressAddCertification_Mongo(b *testing.B) {
	runStressAddCertification(b, test.StressModeMongo)
}
func BenchmarkStressAddCertification_Postgres(b *testing.B) {
	runStressAddCertification(b, test.StressModePostgres)
}

func BenchmarkStressDeleteSession_Redis(b *testing.B) {
	runStressDeleteSession(b, test.StressModeRedis)
}
func BenchmarkStressDeleteSession_Mongo(b *testing.B) {
	runStressDeleteSession(b, test.StressModeMongo)
}
func BenchmarkStressDeleteSession_Postgres(b *testing.B) {
	runStressDeleteSession(b, test.StressModePostgres)
}

func BenchmarkStressLogin_Redis(b *testing.B)    { runStressLogin(b, test.StressModeRedis) }
func BenchmarkStressLogin_Mongo(b *testing.B)    { runStressLogin(b, test.StressModeMongo) }
func BenchmarkStressLogin_Postgres(b *testing.B) { runStressLogin(b, test.StressModePostgres) }

func BenchmarkStressLogout_Redis(b *testing.B)    { runStressLogout(b, test.StressModeRedis) }
func BenchmarkStressLogout_Mongo(b *testing.B)    { runStressLogout(b, test.StressModeMongo) }
func BenchmarkStressLogout_Postgres(b *testing.B) { runStressLogout(b, test.StressModePostgres) }

func BenchmarkStressGetSessions_Redis(b *testing.B) {
	runStressGetSessions(b, test.StressModeRedis)
}
func BenchmarkStressGetSessions_Mongo(b *testing.B) {
	runStressGetSessions(b, test.StressModeMongo)
}
func BenchmarkStressGetSessions_Postgres(b *testing.B) {
	runStressGetSessions(b, test.StressModePostgres)
}

func BenchmarkStressSignUp_Redis(b *testing.B)    { runStressSignUp(b, test.StressModeRedis) }
func BenchmarkStressSignUp_Mongo(b *testing.B)    { runStressSignUp(b, test.StressModeMongo) }
func BenchmarkStressSignUp_Postgres(b *testing.B) { runStressSignUp(b, test.StressModePostgres) }

func stressAuthBenchmarks() []test.StressBenchEntry {
	sessVol := fmt.Sprintf("%d sessions", stressSessionsCount)
	userVol := "500 users"
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressAddCertification_Redis", Route: "POST /certification", Mode: test.StressModeRedis, Volume: userVol, Fn: BenchmarkStressAddCertification_Redis},
		{Name: "BenchmarkStressAddCertification_Mongo", Route: "POST /certification", Mode: test.StressModeMongo, Volume: userVol, Fn: BenchmarkStressAddCertification_Mongo},
		{Name: "BenchmarkStressAddCertification_Postgres", Route: "POST /certification", Mode: test.StressModePostgres, Volume: userVol, Fn: BenchmarkStressAddCertification_Postgres},

		{Name: "BenchmarkStressDeleteSession_Redis", Route: "DELETE /session/delete", Mode: test.StressModeRedis, Volume: sessVol, Fn: BenchmarkStressDeleteSession_Redis},
		{Name: "BenchmarkStressDeleteSession_Mongo", Route: "DELETE /session/delete", Mode: test.StressModeMongo, Volume: sessVol, Fn: BenchmarkStressDeleteSession_Mongo},
		{Name: "BenchmarkStressDeleteSession_Postgres", Route: "DELETE /session/delete", Mode: test.StressModePostgres, Volume: sessVol, Fn: BenchmarkStressDeleteSession_Postgres},

		{Name: "BenchmarkStressLogin_Redis", Route: "POST /login", Mode: test.StressModeRedis, Volume: userVol, Fn: BenchmarkStressLogin_Redis},
		{Name: "BenchmarkStressLogin_Mongo", Route: "POST /login", Mode: test.StressModeMongo, Volume: userVol, Fn: BenchmarkStressLogin_Mongo},
		{Name: "BenchmarkStressLogin_Postgres", Route: "POST /login", Mode: test.StressModePostgres, Volume: userVol, Fn: BenchmarkStressLogin_Postgres},

		{Name: "BenchmarkStressLogout_Redis", Route: "POST /logout", Mode: test.StressModeRedis, Volume: sessVol, Fn: BenchmarkStressLogout_Redis},
		{Name: "BenchmarkStressLogout_Mongo", Route: "POST /logout", Mode: test.StressModeMongo, Volume: sessVol, Fn: BenchmarkStressLogout_Mongo},
		{Name: "BenchmarkStressLogout_Postgres", Route: "POST /logout", Mode: test.StressModePostgres, Volume: sessVol, Fn: BenchmarkStressLogout_Postgres},

		{Name: "BenchmarkStressGetSessions_Redis", Route: "GET /session/get", Mode: test.StressModeRedis, Volume: sessVol, Fn: BenchmarkStressGetSessions_Redis},
		{Name: "BenchmarkStressGetSessions_Mongo", Route: "GET /session/get", Mode: test.StressModeMongo, Volume: sessVol, Fn: BenchmarkStressGetSessions_Mongo},
		{Name: "BenchmarkStressGetSessions_Postgres", Route: "GET /session/get", Mode: test.StressModePostgres, Volume: sessVol, Fn: BenchmarkStressGetSessions_Postgres},

		{Name: "BenchmarkStressSignUp_Redis", Route: "POST /signup", Mode: test.StressModeRedis, Volume: userVol, Fn: BenchmarkStressSignUp_Redis},
		{Name: "BenchmarkStressSignUp_Mongo", Route: "POST /signup", Mode: test.StressModeMongo, Volume: userVol, Fn: BenchmarkStressSignUp_Mongo},
		{Name: "BenchmarkStressSignUp_Postgres", Route: "POST /signup", Mode: test.StressModePostgres, Volume: userVol, Fn: BenchmarkStressSignUp_Postgres},
	}
}
