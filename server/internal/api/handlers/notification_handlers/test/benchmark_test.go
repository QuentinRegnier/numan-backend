package notification_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "notification_handlers", baseNotificationBenchmarks())
	test.WriteStressBenchmarkReport(t, "notification_handlers", stressNotificationBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range baseNotificationBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
	for _, entry := range stressNotificationBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
