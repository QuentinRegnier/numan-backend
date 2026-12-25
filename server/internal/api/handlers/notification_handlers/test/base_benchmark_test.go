package notification_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseNotificationBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkGetNotificationsHandler", Route: "POST /notifications/get (limit=1)", Fn: BenchmarkGetNotificationsHandler},
		{Name: "BenchmarkGetNotificationsHandler_20WithAvatars", Route: "POST /notifications/get (limit=20, avatars)", Fn: BenchmarkGetNotificationsHandler_20WithAvatars},
		{Name: "BenchmarkGetNotificationsHandler_50WithAvatars", Route: "POST /notifications/get (limit=50, avatars)", Fn: BenchmarkGetNotificationsHandler_50WithAvatars},
		{Name: "BenchmarkReadNotificationsHandler", Route: "POST /notifications/read", Fn: BenchmarkReadNotificationsHandler},
	}
}
