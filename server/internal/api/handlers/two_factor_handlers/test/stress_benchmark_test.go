package two_factor_handlers_benchmark_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/two_factor_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const stressPasskeysCount = 20

func buildStressPasskeyPayloads(userID int64, pub ed25519.PublicKey, now time.Time) []two_factor_models.PasskeyPayload {
	pubWithPrefix := append([]byte{2}, pub...)
	payloads := make([]two_factor_models.PasskeyPayload, 0, stressPasskeysCount)
	for i := 0; i < stressPasskeysCount; i++ {
		id := int64(5000 + i)
		credID := fmt.Sprintf("cred-stress-%d", i)
		deviceName := fmt.Sprintf("MacBook-%d", i)
		ts := now.Add(-time.Duration(i) * time.Minute)
		tsMs := domain.TimeToMillis(ts)
		payloads = append(payloads, two_factor_models.PasskeyPayload{
			ID:              id,
			UserID:          userID,
			CredentialID:    credID,
			PublicKey:       pubWithPrefix,
			AttestationType: "none",
			SignCount:       int64(i + 1),
			DeviceName:      deviceName,
			Transports:      []string{"internal"},
			CreatedAt:       tsMs,
			UpdatedAt:       tsMs,
		})
	}
	return payloads
}

func seedAllPasskeysL1(b *testing.B, ctx context.Context, userID int64, payloads []two_factor_models.PasskeyPayload) {
	b.Helper()
	for _, pk := range payloads {
		if err := object_cache_service.SetPasskeyInObjectCache(ctx, pk); err != nil {
			b.Fatalf("seed passkey: %v", err)
		}
	}
	if err := redis.Passkeys.SetObject(ctx, fmt.Sprintf("user:%d", userID), payloads); err != nil {
		b.Fatalf("seed passkey list: %v", err)
	}
}

func setupStress2FAEnv(b *testing.B, mode, passHash, totpSecret string, method int) (*test.RealBenchEnv, *test.StressDataset) {
	b.Helper()
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	seedBenchTwoFactorUser(b, ctx, env, ds.PrimaryUserID, passHash, totpSecret, method)
	if mode == test.StressModePostgres {
		require.NoError(b, env.CleanMongo(ctx))
	}
	return env, ds
}

// 1. POST /auth/2fa/confirm
func runStressConfirmTwoFactorSetup(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	_, ds := setupStress2FAEnv(b, mode, "$2a$10$hash", "", 0)
	userID := ds.PrimaryUserID

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "stress-2fa-confirm-"+mode)
		c.Set("userID", userID)
		c.Next()
	})
	r.POST("/auth/2fa/confirm", two_factor_handlers.ConfirmTwoFactorSetupHandler)

	ctx := context.Background()
	sess := auth_models.PreAuthSession{
		Token:     "stress-setup-confirm-1",
		Flow:      "setup",
		UserID:    userID,
		Method:    variables.TwoFactorMethodEmail,
		CodeHash:  security.HashEmailOTP("654321"),
		CreatedAt: ds.NowMs,
	}
	body := []byte(`{"setup_token":"stress-setup-confirm-1","code":"654321"}`)
	restorePrereqs := func() {
		if err := cache_service.SavePreAuthSession(ctx, sess); err != nil {
			b.Fatalf("re-seed preauth: %v", err)
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			restorePrereqs()
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, restorePrereqs)
		}
		req := httptest.NewRequest(http.MethodPost, "/auth/2fa/confirm", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

// 2. DELETE /auth/passkeys
func runStressDeletePasskey(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	userID := ds.PrimaryUserID
	seedBenchTwoFactorUser(b, ctx, env, userID, "$2a$10$hash", "", variables.TwoFactorBitPasskey)

	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		b.Fatalf("generate ed25519 key: %v", err)
	}
	payloads := buildStressPasskeyPayloads(userID, pub, ds.NowTime)
	seedBenchPasskeyDB(b, ctx, env, payloads)
	if mode == test.StressModePostgres {
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "stress-2fa-delete-pk-"+mode)
		c.Set("userID", userID)
		c.Next()
	})
	r.DELETE("/auth/passkeys", two_factor_handlers.DeletePasskeyHandler)

	body := []byte(`{"passkey_id":5000}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			seedAllPasskeysL1(b, ctx, userID, payloads)
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, nil)
		}
		req := httptest.NewRequest(http.MethodDelete, "/auth/passkeys", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

// 3. POST /auth/2fa/disable
func runStressDisableTwoFactor(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	_, ds := setupStress2FAEnv(b, mode, "bench-pw-hash", "", variables.TwoFactorBitEmail)
	userID := ds.PrimaryUserID

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "stress-2fa-disable-"+mode)
		c.Set("userID", userID)
		c.Next()
	})
	r.POST("/auth/2fa/disable", two_factor_handlers.DisableTwoFactorHandler)

	body := []byte(`{"password_hash":"bench-pw-hash","method":0}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPost, "/auth/2fa/disable", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

// 4. GET /auth/passkeys
func runStressGetPasskeys(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	userID := ds.PrimaryUserID

	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		b.Fatalf("generate ed25519 key: %v", err)
	}
	payloads := buildStressPasskeyPayloads(userID, pub, ds.NowTime)
	seedBenchPasskeyDB(b, ctx, env, payloads)

	switch mode {
	case test.StressModeRedis:
		seedAllPasskeysL1(b, ctx, userID, payloads)
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "stress-2fa-get-pk-"+mode)
		c.Set("userID", userID)
		c.Next()
	})
	r.GET("/auth/passkeys", two_factor_handlers.GetPasskeysHandler)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodGet, "/auth/passkeys", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

// 5. POST /verify-2fa/email/send
func runStressSendTwoFactorEmailCode(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	_, ds := setupStress2FAEnv(b, mode, "$2a$10$hash", "", variables.TwoFactorBitEmail)
	userID := ds.PrimaryUserID

	ctx := context.Background()
	sess := auth_models.PreAuthSession{
		Token:            "stress-send-email-1",
		Flow:             "login",
		UserID:           userID,
		Method:           variables.TwoFactorMethodEmail,
		AvailableMethods: []int{variables.TwoFactorMethodEmail},
		CreatedAt:        ds.NowMs,
	}
	restorePrereqs := func() {
		if err := cache_service.SavePreAuthSession(ctx, sess); err != nil {
			b.Fatalf("seed preauth: %v", err)
		}
	}
	restorePrereqs()

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "stress-2fa-send-email-"+mode)
		c.Next()
	})
	r.POST("/verify-2fa/email/send", two_factor_handlers.SendTwoFactorEmailCodeHandler)

	body := []byte(`{"pre_auth_token":"stress-send-email-1"}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, restorePrereqs)
		req := httptest.NewRequest(http.MethodPost, "/verify-2fa/email/send", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

// 6. POST /auth/2fa/setup
func runStressSetupTwoFactor(b *testing.B, mode string) {
	b.Helper()
	b.Setenv("JWT_SECRET", "bench-jwt-secret-2fa-setup")
	gin.SetMode(gin.TestMode)
	_, ds := setupStress2FAEnv(b, mode, "$2a$10$hash", "", 0)
	userID := ds.PrimaryUserID

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "stress-2fa-setup-"+mode)
		c.Set("userID", userID)
		c.Next()
	})
	r.POST("/auth/2fa/setup", two_factor_handlers.SetupTwoFactorHandler)

	body := []byte(`{"method":2}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPost, "/auth/2fa/setup", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

// 7. POST /verify-2fa/totp
func runStressVerifyTwoFactorTOTP(b *testing.B, mode string) {
	b.Helper()
	b.Setenv("JWT_SECRET", "bench-jwt-secret-2fa-totp")
	gin.SetMode(gin.TestMode)
	_ = pkg.InitSnowflake(1)

	secret, err := security.GenerateTOTPSecret()
	if err != nil {
		b.Fatalf("generate totp secret: %v", err)
	}
	code := generateBenchTOTPCode(b, secret, domain.NowTime())
	env, ds := setupStress2FAEnv(b, mode, "$2a$10$hash", secret, variables.TwoFactorBitTOTP)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "stress-2fa-verify-totp-"+mode)
		c.Next()
	})
	r.POST("/verify-2fa/totp", two_factor_handlers.VerifyTwoFactorTOTPHandler)

	ctx := context.Background()
	sess := auth_models.PreAuthSession{
		Token:            "stress-totp-1",
		Flow:             "login",
		UserID:           ds.PrimaryUserID,
		Method:           variables.TwoFactorMethodTOTP,
		AvailableMethods: []int{variables.TwoFactorMethodTOTP},
		TempTOTPSecret:   secret,
		LoginData:        auth_models.LoginInput{FirebaseInstallationID: "fid-stress-totp"},
		IPAddresses:      []string{"127.0.0.1"},
		CreatedAt:        ds.NowMs,
	}
	body := []byte(fmt.Sprintf(`{"pre_auth_token":"stress-totp-1","code":"%s"}`, code))
	restorePrereqs := func() {
		_ = env.FlushRedis(ctx)
		if err := cache_service.SavePreAuthSession(ctx, sess); err != nil {
			b.Fatalf("re-seed preauth: %v", err)
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			restorePrereqs()
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, restorePrereqs)
		}

		req := httptest.NewRequest(http.MethodPost, "/verify-2fa/totp", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

// 8. POST /verify-2fa/email
func runStressVerifyTwoFactorEmail(b *testing.B, mode string) {
	b.Helper()
	b.Setenv("JWT_SECRET", "bench-jwt-secret-2fa-email")
	gin.SetMode(gin.TestMode)
	_ = pkg.InitSnowflake(1)
	_, ds := setupStress2FAEnv(b, mode, "$2a$10$hash", "", variables.TwoFactorBitEmail)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "stress-2fa-verify-email-"+mode)
		c.Next()
	})
	r.POST("/verify-2fa/email", two_factor_handlers.VerifyTwoFactorEmailHandler)

	ctx := context.Background()
	sess := auth_models.PreAuthSession{
		Token:            "stress-email-1",
		Flow:             "login",
		UserID:           ds.PrimaryUserID,
		Method:           variables.TwoFactorMethodEmail,
		AvailableMethods: []int{variables.TwoFactorMethodEmail},
		CodeHash:         security.HashEmailOTP("123456"),
		LoginData:        auth_models.LoginInput{FirebaseInstallationID: "fid-stress-email"},
		IPAddresses:      []string{"127.0.0.1"},
		CreatedAt:        ds.NowMs,
	}
	body := []byte(`{"pre_auth_token":"stress-email-1","code":"123456"}`)
	restorePrereqs := func() {
		if err := cache_service.SavePreAuthSession(ctx, sess); err != nil {
			b.Fatalf("re-seed preauth: %v", err)
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			restorePrereqs()
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, restorePrereqs)
		}

		req := httptest.NewRequest(http.MethodPost, "/verify-2fa/email", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

// 9. POST /verify-2fa/passkey
func runStressVerifyTwoFactorPasskey(b *testing.B, mode string) {
	b.Helper()
	b.Setenv("JWT_SECRET", "bench-jwt-secret-2fa-passkey")
	gin.SetMode(gin.TestMode)
	_ = pkg.InitSnowflake(1)

	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	userID := ds.PrimaryUserID
	seedBenchTwoFactorUser(b, ctx, env, userID, "$2a$10$hash", "", variables.TwoFactorBitPasskey)

	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		b.Fatalf("generate ed25519 key: %v", err)
	}
	payloads := buildStressPasskeyPayloads(userID, pub, ds.NowTime)
	seedBenchPasskeyDB(b, ctx, env, payloads)
	if mode == test.StressModePostgres {
		require.NoError(b, env.CleanMongo(ctx))
	}

	challenge, err := security.GenerateWebAuthnChallenge()
	if err != nil {
		b.Fatalf("generate challenge: %v", err)
	}
	clientData, authData, sig := buildBenchPasskeyAssertion(b, priv, challenge, 100)
	body, err := json.Marshal(map[string]any{
		"pre_auth_token": "stress-pk-1",
		"passkey_assertion": map[string]any{
			"credential_id":      "cred-stress-0",
			"client_data_json":   clientData,
			"authenticator_data": authData,
			"signature":          sig,
		},
	})
	if err != nil {
		b.Fatalf("marshal payload: %v", err)
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "stress-2fa-verify-pk-"+mode)
		c.Next()
	})
	r.POST("/verify-2fa/passkey", two_factor_handlers.VerifyTwoFactorPasskeyHandler)

	sess := auth_models.PreAuthSession{
		Token:             "stress-pk-1",
		Flow:              "login",
		UserID:            userID,
		Method:            variables.TwoFactorMethodPasskey,
		AvailableMethods:  []int{variables.TwoFactorMethodPasskey},
		WebAuthnChallenge: challenge,
		LoginData:         auth_models.LoginInput{FirebaseInstallationID: "fid-stress-pk"},
		IPAddresses:       []string{"127.0.0.1"},
		CreatedAt:         ds.NowMs,
	}
	restorePrereqs := func() {
		_ = env.FlushRedis(ctx)
		if err := cache_service.SavePreAuthSession(ctx, sess); err != nil {
			b.Fatalf("re-seed preauth: %v", err)
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			seedAllPasskeysL1(b, ctx, userID, payloads)
			restorePrereqs()
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, restorePrereqs)
		}

		req := httptest.NewRequest(http.MethodPost, "/verify-2fa/passkey", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func BenchmarkStressConfirmTwoFactorSetup_Redis(b *testing.B) {
	runStressConfirmTwoFactorSetup(b, test.StressModeRedis)
}
func BenchmarkStressConfirmTwoFactorSetup_Mongo(b *testing.B) {
	runStressConfirmTwoFactorSetup(b, test.StressModeMongo)
}
func BenchmarkStressConfirmTwoFactorSetup_Postgres(b *testing.B) {
	runStressConfirmTwoFactorSetup(b, test.StressModePostgres)
}

func BenchmarkStressDeletePasskey_Redis(b *testing.B) {
	runStressDeletePasskey(b, test.StressModeRedis)
}
func BenchmarkStressDeletePasskey_Mongo(b *testing.B) {
	runStressDeletePasskey(b, test.StressModeMongo)
}
func BenchmarkStressDeletePasskey_Postgres(b *testing.B) {
	runStressDeletePasskey(b, test.StressModePostgres)
}

func BenchmarkStressDisableTwoFactor_Redis(b *testing.B) {
	runStressDisableTwoFactor(b, test.StressModeRedis)
}
func BenchmarkStressDisableTwoFactor_Mongo(b *testing.B) {
	runStressDisableTwoFactor(b, test.StressModeMongo)
}
func BenchmarkStressDisableTwoFactor_Postgres(b *testing.B) {
	runStressDisableTwoFactor(b, test.StressModePostgres)
}

func BenchmarkStressGetPasskeys_Redis(b *testing.B) {
	runStressGetPasskeys(b, test.StressModeRedis)
}
func BenchmarkStressGetPasskeys_Mongo(b *testing.B) {
	runStressGetPasskeys(b, test.StressModeMongo)
}
func BenchmarkStressGetPasskeys_Postgres(b *testing.B) {
	runStressGetPasskeys(b, test.StressModePostgres)
}

func BenchmarkStressSendTwoFactorEmailCode_Redis(b *testing.B) {
	runStressSendTwoFactorEmailCode(b, test.StressModeRedis)
}
func BenchmarkStressSendTwoFactorEmailCode_Mongo(b *testing.B) {
	runStressSendTwoFactorEmailCode(b, test.StressModeMongo)
}
func BenchmarkStressSendTwoFactorEmailCode_Postgres(b *testing.B) {
	runStressSendTwoFactorEmailCode(b, test.StressModePostgres)
}

func BenchmarkStressSetupTwoFactor_Redis(b *testing.B) {
	runStressSetupTwoFactor(b, test.StressModeRedis)
}
func BenchmarkStressSetupTwoFactor_Mongo(b *testing.B) {
	runStressSetupTwoFactor(b, test.StressModeMongo)
}
func BenchmarkStressSetupTwoFactor_Postgres(b *testing.B) {
	runStressSetupTwoFactor(b, test.StressModePostgres)
}

func BenchmarkStressVerifyTwoFactorTOTP_Redis(b *testing.B) {
	runStressVerifyTwoFactorTOTP(b, test.StressModeRedis)
}
func BenchmarkStressVerifyTwoFactorTOTP_Mongo(b *testing.B) {
	runStressVerifyTwoFactorTOTP(b, test.StressModeMongo)
}
func BenchmarkStressVerifyTwoFactorTOTP_Postgres(b *testing.B) {
	runStressVerifyTwoFactorTOTP(b, test.StressModePostgres)
}

func BenchmarkStressVerifyTwoFactorEmail_Redis(b *testing.B) {
	runStressVerifyTwoFactorEmail(b, test.StressModeRedis)
}
func BenchmarkStressVerifyTwoFactorEmail_Mongo(b *testing.B) {
	runStressVerifyTwoFactorEmail(b, test.StressModeMongo)
}
func BenchmarkStressVerifyTwoFactorEmail_Postgres(b *testing.B) {
	runStressVerifyTwoFactorEmail(b, test.StressModePostgres)
}

func BenchmarkStressVerifyTwoFactorPasskey_Redis(b *testing.B) {
	runStressVerifyTwoFactorPasskey(b, test.StressModeRedis)
}
func BenchmarkStressVerifyTwoFactorPasskey_Mongo(b *testing.B) {
	runStressVerifyTwoFactorPasskey(b, test.StressModeMongo)
}
func BenchmarkStressVerifyTwoFactorPasskey_Postgres(b *testing.B) {
	runStressVerifyTwoFactorPasskey(b, test.StressModePostgres)
}

func stressTwoFactorBenchmarks() []test.StressBenchEntry {
	pkVol := fmt.Sprintf("%d passkeys", stressPasskeysCount)
	userVol := "500 users"
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressConfirmTwoFactorSetup_Redis", Route: "POST /auth/2fa/confirm", Mode: test.StressModeRedis, Volume: userVol, Fn: BenchmarkStressConfirmTwoFactorSetup_Redis},
		{Name: "BenchmarkStressConfirmTwoFactorSetup_Mongo", Route: "POST /auth/2fa/confirm", Mode: test.StressModeMongo, Volume: userVol, Fn: BenchmarkStressConfirmTwoFactorSetup_Mongo},
		{Name: "BenchmarkStressConfirmTwoFactorSetup_Postgres", Route: "POST /auth/2fa/confirm", Mode: test.StressModePostgres, Volume: userVol, Fn: BenchmarkStressConfirmTwoFactorSetup_Postgres},

		{Name: "BenchmarkStressDeletePasskey_Redis", Route: "DELETE /auth/passkeys", Mode: test.StressModeRedis, Volume: pkVol, Fn: BenchmarkStressDeletePasskey_Redis},
		{Name: "BenchmarkStressDeletePasskey_Mongo", Route: "DELETE /auth/passkeys", Mode: test.StressModeMongo, Volume: pkVol, Fn: BenchmarkStressDeletePasskey_Mongo},
		{Name: "BenchmarkStressDeletePasskey_Postgres", Route: "DELETE /auth/passkeys", Mode: test.StressModePostgres, Volume: pkVol, Fn: BenchmarkStressDeletePasskey_Postgres},

		{Name: "BenchmarkStressDisableTwoFactor_Redis", Route: "POST /auth/2fa/disable", Mode: test.StressModeRedis, Volume: userVol, Fn: BenchmarkStressDisableTwoFactor_Redis},
		{Name: "BenchmarkStressDisableTwoFactor_Mongo", Route: "POST /auth/2fa/disable", Mode: test.StressModeMongo, Volume: userVol, Fn: BenchmarkStressDisableTwoFactor_Mongo},
		{Name: "BenchmarkStressDisableTwoFactor_Postgres", Route: "POST /auth/2fa/disable", Mode: test.StressModePostgres, Volume: userVol, Fn: BenchmarkStressDisableTwoFactor_Postgres},

		{Name: "BenchmarkStressGetPasskeys_Redis", Route: "GET /auth/passkeys", Mode: test.StressModeRedis, Volume: pkVol, Fn: BenchmarkStressGetPasskeys_Redis},
		{Name: "BenchmarkStressGetPasskeys_Mongo", Route: "GET /auth/passkeys", Mode: test.StressModeMongo, Volume: pkVol, Fn: BenchmarkStressGetPasskeys_Mongo},
		{Name: "BenchmarkStressGetPasskeys_Postgres", Route: "GET /auth/passkeys", Mode: test.StressModePostgres, Volume: pkVol, Fn: BenchmarkStressGetPasskeys_Postgres},

		{Name: "BenchmarkStressSendTwoFactorEmailCode_Redis", Route: "POST /verify-2fa/email/send", Mode: test.StressModeRedis, Volume: userVol, Fn: BenchmarkStressSendTwoFactorEmailCode_Redis},
		{Name: "BenchmarkStressSendTwoFactorEmailCode_Mongo", Route: "POST /verify-2fa/email/send", Mode: test.StressModeMongo, Volume: userVol, Fn: BenchmarkStressSendTwoFactorEmailCode_Mongo},
		{Name: "BenchmarkStressSendTwoFactorEmailCode_Postgres", Route: "POST /verify-2fa/email/send", Mode: test.StressModePostgres, Volume: userVol, Fn: BenchmarkStressSendTwoFactorEmailCode_Postgres},

		{Name: "BenchmarkStressSetupTwoFactor_Redis", Route: "POST /auth/2fa/setup", Mode: test.StressModeRedis, Volume: userVol, Fn: BenchmarkStressSetupTwoFactor_Redis},
		{Name: "BenchmarkStressSetupTwoFactor_Mongo", Route: "POST /auth/2fa/setup", Mode: test.StressModeMongo, Volume: userVol, Fn: BenchmarkStressSetupTwoFactor_Mongo},
		{Name: "BenchmarkStressSetupTwoFactor_Postgres", Route: "POST /auth/2fa/setup", Mode: test.StressModePostgres, Volume: userVol, Fn: BenchmarkStressSetupTwoFactor_Postgres},

		{Name: "BenchmarkStressVerifyTwoFactorTOTP_Redis", Route: "POST /verify-2fa/totp", Mode: test.StressModeRedis, Volume: userVol, Fn: BenchmarkStressVerifyTwoFactorTOTP_Redis},
		{Name: "BenchmarkStressVerifyTwoFactorTOTP_Mongo", Route: "POST /verify-2fa/totp", Mode: test.StressModeMongo, Volume: userVol, Fn: BenchmarkStressVerifyTwoFactorTOTP_Mongo},
		{Name: "BenchmarkStressVerifyTwoFactorTOTP_Postgres", Route: "POST /verify-2fa/totp", Mode: test.StressModePostgres, Volume: userVol, Fn: BenchmarkStressVerifyTwoFactorTOTP_Postgres},

		{Name: "BenchmarkStressVerifyTwoFactorEmail_Redis", Route: "POST /verify-2fa/email", Mode: test.StressModeRedis, Volume: userVol, Fn: BenchmarkStressVerifyTwoFactorEmail_Redis},
		{Name: "BenchmarkStressVerifyTwoFactorEmail_Mongo", Route: "POST /verify-2fa/email", Mode: test.StressModeMongo, Volume: userVol, Fn: BenchmarkStressVerifyTwoFactorEmail_Mongo},
		{Name: "BenchmarkStressVerifyTwoFactorEmail_Postgres", Route: "POST /verify-2fa/email", Mode: test.StressModePostgres, Volume: userVol, Fn: BenchmarkStressVerifyTwoFactorEmail_Postgres},

		{Name: "BenchmarkStressVerifyTwoFactorPasskey_Redis", Route: "POST /verify-2fa/passkey", Mode: test.StressModeRedis, Volume: pkVol, Fn: BenchmarkStressVerifyTwoFactorPasskey_Redis},
		{Name: "BenchmarkStressVerifyTwoFactorPasskey_Mongo", Route: "POST /verify-2fa/passkey", Mode: test.StressModeMongo, Volume: pkVol, Fn: BenchmarkStressVerifyTwoFactorPasskey_Mongo},
		{Name: "BenchmarkStressVerifyTwoFactorPasskey_Postgres", Route: "POST /verify-2fa/passkey", Mode: test.StressModePostgres, Volume: pkVol, Fn: BenchmarkStressVerifyTwoFactorPasskey_Postgres},
	}
}
