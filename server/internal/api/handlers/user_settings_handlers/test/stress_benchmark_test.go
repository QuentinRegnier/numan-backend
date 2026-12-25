package user_settings_handlers_benchmark_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/user_settings_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/cuckoo"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const stressUserSettingsCount = 100

func seedStressUserSettingsL1(b *testing.B, ctx context.Context, ds *test.StressDataset) {
	b.Helper()
	for i := 0; i < stressUserSettingsCount && i < len(ds.Users); i++ {
		uid := ds.Users[i].Lite.ID
		if err := object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{
			ID:        int64(i + 1),
			UserID:    uid,
			CreatedAt: ds.NowMs,
			UpdatedAt: ds.NowMs,
		}); err != nil {
			b.Fatalf("seed settings %d: %v", uid, err)
		}
	}
}

func setupStressSettingsEnv(b *testing.B, mode string) (*test.RealBenchEnv, *test.StressDataset) {
	b.Helper()
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	switch mode {
	case test.StressModeRedis:
		seedStressUserSettingsL1(b, ctx, ds)
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}
	return env, ds
}

// 1. POST /check-username
func runStressCheckUsername(b *testing.B, mode string, warmCuckoo bool) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	if warmCuckoo {
		cuckoo.RegisterFilter(redis.EntityUser, "username", 4096)
		b.Cleanup(func() {
			cuckoo.UnregisterFilter(redis.EntityUser, "username")
		})
	}
	_, _ = setupStressSettingsEnv(b, mode)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "stress-check-username-"+mode)
		c.Next()
	})
	r.POST("/check-username", user_settings_handlers.CheckUsernameHandler)

	body := []byte(`{"username":"stressuniqueuser999"}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPost, "/check-username", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

// 2. PUT /settings/display/update
func runStressUpdateDisplay(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	_, ds := setupStressSettingsEnv(b, mode)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "stress-update-display-"+mode)
		c.Set("userID", ds.PrimaryUserID)
		c.Next()
	})
	r.PUT("/settings/display/update", user_settings_handlers.UpdateDisplayHandler)

	body := []byte(`{"theme":1,"language":0}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPut, "/settings/display/update", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

// 3. PUT /settings/notifications/update
func runStressUpdateNotifications(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	_, ds := setupStressSettingsEnv(b, mode)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "stress-update-notifications-"+mode)
		c.Set("userID", ds.PrimaryUserID)
		c.Next()
	})
	r.PUT("/settings/notifications/update", user_settings_handlers.UpdateNotificationsHandler)

	body := []byte(`{"push_enabled":true,"email_enabled":false}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPut, "/settings/notifications/update", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

// 4. PUT /settings/privacy/update
func runStressUpdatePrivacy(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	_, ds := setupStressSettingsEnv(b, mode)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "stress-update-privacy-"+mode)
		c.Set("userID", ds.PrimaryUserID)
		c.Next()
	})
	r.PUT("/settings/privacy/update", user_settings_handlers.UpdatePrivacyHandler)

	body := []byte(`{"profile_visibility":1,"post_visibility_default":1}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPut, "/settings/privacy/update", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

// 5. PUT /settings/profile/update
func runStressUpdateProfile(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env, ds := setupStressSettingsEnv(b, mode)
	require.NoError(b, env.CleanMongo(context.Background()))

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "stress-update-profile-"+mode)
		c.Set("userID", ds.PrimaryUserID)
		c.Next()
	})
	r.PUT("/settings/profile/update", user_settings_handlers.UpdateProfileHandler)

	body := []byte(`{"username":"alicebench01","email":"` + ds.Users[0].Email + `","first_name":"Alice","last_name":"Dupont","bio":"Stress bio","location":"Lyon"}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPut, "/settings/profile/update", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func BenchmarkStressCheckUsername_Redis(b *testing.B) {
	runStressCheckUsername(b, test.StressModeRedis, false)
}
func BenchmarkStressCheckUsername_Mongo(b *testing.B) {
	runStressCheckUsername(b, test.StressModeMongo, false)
}
func BenchmarkStressCheckUsername_Postgres(b *testing.B) {
	runStressCheckUsername(b, test.StressModePostgres, false)
}

func BenchmarkStressCheckUsernameCuckooWarm_Redis(b *testing.B) {
	runStressCheckUsername(b, test.StressModeRedis, true)
}
func BenchmarkStressCheckUsernameCuckooWarm_Mongo(b *testing.B) {
	runStressCheckUsername(b, test.StressModeMongo, true)
}
func BenchmarkStressCheckUsernameCuckooWarm_Postgres(b *testing.B) {
	runStressCheckUsername(b, test.StressModePostgres, true)
}

func BenchmarkStressUpdateDisplay_Redis(b *testing.B) {
	runStressUpdateDisplay(b, test.StressModeRedis)
}
func BenchmarkStressUpdateDisplay_Mongo(b *testing.B) {
	runStressUpdateDisplay(b, test.StressModeMongo)
}
func BenchmarkStressUpdateDisplay_Postgres(b *testing.B) {
	runStressUpdateDisplay(b, test.StressModePostgres)
}

func BenchmarkStressUpdateNotifications_Redis(b *testing.B) {
	runStressUpdateNotifications(b, test.StressModeRedis)
}
func BenchmarkStressUpdateNotifications_Mongo(b *testing.B) {
	runStressUpdateNotifications(b, test.StressModeMongo)
}
func BenchmarkStressUpdateNotifications_Postgres(b *testing.B) {
	runStressUpdateNotifications(b, test.StressModePostgres)
}

func BenchmarkStressUpdatePrivacy_Redis(b *testing.B) {
	runStressUpdatePrivacy(b, test.StressModeRedis)
}
func BenchmarkStressUpdatePrivacy_Mongo(b *testing.B) {
	runStressUpdatePrivacy(b, test.StressModeMongo)
}
func BenchmarkStressUpdatePrivacy_Postgres(b *testing.B) {
	runStressUpdatePrivacy(b, test.StressModePostgres)
}

func BenchmarkStressUpdateProfile_Redis(b *testing.B) {
	runStressUpdateProfile(b, test.StressModeRedis)
}
func BenchmarkStressUpdateProfile_Mongo(b *testing.B) {
	runStressUpdateProfile(b, test.StressModeMongo)
}
func BenchmarkStressUpdateProfile_Postgres(b *testing.B) {
	runStressUpdateProfile(b, test.StressModePostgres)
}

func stressUserSettingsBenchmarks() []test.StressBenchEntry {
	vol := fmt.Sprintf("%d settings", stressUserSettingsCount)
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressCheckUsername_Redis", Route: "POST /check-username", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressCheckUsername_Redis},
		{Name: "BenchmarkStressCheckUsername_Mongo", Route: "POST /check-username", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressCheckUsername_Mongo},
		{Name: "BenchmarkStressCheckUsername_Postgres", Route: "POST /check-username", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressCheckUsername_Postgres},

		{Name: "BenchmarkStressCheckUsernameCuckooWarm_Redis", Route: "POST /check-username (cuckoo)", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressCheckUsernameCuckooWarm_Redis},
		{Name: "BenchmarkStressCheckUsernameCuckooWarm_Mongo", Route: "POST /check-username (cuckoo)", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressCheckUsernameCuckooWarm_Mongo},
		{Name: "BenchmarkStressCheckUsernameCuckooWarm_Postgres", Route: "POST /check-username (cuckoo)", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressCheckUsernameCuckooWarm_Postgres},

		{Name: "BenchmarkStressUpdateDisplay_Redis", Route: "PUT /settings/display/update", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressUpdateDisplay_Redis},
		{Name: "BenchmarkStressUpdateDisplay_Mongo", Route: "PUT /settings/display/update", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressUpdateDisplay_Mongo},
		{Name: "BenchmarkStressUpdateDisplay_Postgres", Route: "PUT /settings/display/update", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressUpdateDisplay_Postgres},

		{Name: "BenchmarkStressUpdateNotifications_Redis", Route: "PUT /settings/notifications/update", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressUpdateNotifications_Redis},
		{Name: "BenchmarkStressUpdateNotifications_Mongo", Route: "PUT /settings/notifications/update", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressUpdateNotifications_Mongo},
		{Name: "BenchmarkStressUpdateNotifications_Postgres", Route: "PUT /settings/notifications/update", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressUpdateNotifications_Postgres},

		{Name: "BenchmarkStressUpdatePrivacy_Redis", Route: "PUT /settings/privacy/update", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressUpdatePrivacy_Redis},
		{Name: "BenchmarkStressUpdatePrivacy_Mongo", Route: "PUT /settings/privacy/update", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressUpdatePrivacy_Mongo},
		{Name: "BenchmarkStressUpdatePrivacy_Postgres", Route: "PUT /settings/privacy/update", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressUpdatePrivacy_Postgres},

		{Name: "BenchmarkStressUpdateProfile_Redis", Route: "PUT /settings/profile/update", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressUpdateProfile_Redis},
		{Name: "BenchmarkStressUpdateProfile_Mongo", Route: "PUT /settings/profile/update", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressUpdateProfile_Mongo},
		{Name: "BenchmarkStressUpdateProfile_Postgres", Route: "PUT /settings/profile/update", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressUpdateProfile_Postgres},
	}
}
