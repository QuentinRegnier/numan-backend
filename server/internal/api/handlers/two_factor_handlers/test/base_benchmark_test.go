package two_factor_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseTwoFactorBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkConfirmTwoFactorSetupHandler", Route: "POST /auth/2fa/confirm", Fn: BenchmarkConfirmTwoFactorSetupHandler},
		{Name: "BenchmarkDeletePasskeyHandler", Route: "DELETE /auth/passkeys", Fn: BenchmarkDeletePasskeyHandler},
		{Name: "BenchmarkDisableTwoFactorHandler", Route: "POST /auth/2fa/disable", Fn: BenchmarkDisableTwoFactorHandler},
		{Name: "BenchmarkGetPasskeysHandler", Route: "GET /auth/passkeys", Fn: BenchmarkGetPasskeysHandler},
		{Name: "BenchmarkSendTwoFactorEmailCodeHandler", Route: "POST /verify-2fa/email/send", Fn: BenchmarkSendTwoFactorEmailCodeHandler},
		{Name: "BenchmarkSetupTwoFactorHandler", Route: "POST /auth/2fa/setup", Fn: BenchmarkSetupTwoFactorHandler},
		{Name: "BenchmarkVerifyTwoFactorTOTPHandler", Route: "POST /verify-2fa/totp", Fn: BenchmarkVerifyTwoFactorTOTPHandler},
		{Name: "BenchmarkVerifyTwoFactorEmailHandler", Route: "POST /verify-2fa/email", Fn: BenchmarkVerifyTwoFactorEmailHandler},
		{Name: "BenchmarkVerifyTwoFactorPasskeyHandler", Route: "POST /verify-2fa/passkey", Fn: BenchmarkVerifyTwoFactorPasskeyHandler},
	}
}
