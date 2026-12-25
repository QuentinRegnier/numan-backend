package user_settings_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseUserSettingsBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkCheckUsernameHandler", Route: "POST /check-username", Fn: BenchmarkCheckUsernameHandler},
		{Name: "BenchmarkCheckUsernameHandler_CuckooWarm", Route: "POST /check-username (cuckoo)", Fn: BenchmarkCheckUsernameHandler_CuckooWarm},
		{Name: "BenchmarkUpdateDisplayHandler", Route: "PUT /settings/display/update", Fn: BenchmarkUpdateDisplayHandler},
		{Name: "BenchmarkUpdateNotificationsHandler", Route: "PUT /settings/notifications/update", Fn: BenchmarkUpdateNotificationsHandler},
		{Name: "BenchmarkUpdatePrivacyHandler", Route: "PUT /settings/privacy/update", Fn: BenchmarkUpdatePrivacyHandler},
		{Name: "BenchmarkUpdateProfileHandler", Route: "PUT /settings/profile/update", Fn: BenchmarkUpdateProfileHandler},
	}
}
