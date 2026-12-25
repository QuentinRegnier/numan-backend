package auth_handlers_benchmark_test

import (
	"database/sql/driver"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func mockBenchUserRows(userID int64, email, passwordHash string, now time.Time) driver.Rows {
	return test.NewMockRows(
		[]string{
			"id", "username", "email", "email_verified", "phone", "phone_verified",
			"password_hash", "first_name", "last_name", "birthdate", "sex", "bio",
			"profile_picture_id", "grade", "location", "school", "work", "badges",
			"desactivated", "banned", "ban_reason", "ban_expires_at", "created_at", "updated_at",
			"two_factor_enabled", "two_factor_method", "totp_secret", "trust_score", "last_infraction_at",
		},
		[][]driver.Value{{
			userID, "alice", email, true, "+33612345678", true,
			passwordHash, "Alice", "Dupont", "2000-01-01T00:00:00Z", 1, "Bio",
			nil, 0, "Paris", nil, nil, "{}",
			false, false, nil, nil, now, now,
			false, 0, nil, 0.80, int64(0),
		}},
	)
}

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "auth_handlers", baseAuthBenchmarks())
	test.WriteStressBenchmarkReport(t, "auth_handlers", stressAuthBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range baseAuthBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
	for _, entry := range stressAuthBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
