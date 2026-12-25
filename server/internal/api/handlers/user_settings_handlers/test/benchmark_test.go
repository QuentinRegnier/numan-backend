package user_settings_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "user_settings_handlers", baseUserSettingsBenchmarks())
	test.WriteStressBenchmarkReport(t, "user_settings_handlers", stressUserSettingsBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, e := range baseUserSettingsBenchmarks() {
		b.Run(e.Name, e.Fn)
	}
	for _, e := range stressUserSettingsBenchmarks() {
		b.Run(e.Name, e.Fn)
	}
}
