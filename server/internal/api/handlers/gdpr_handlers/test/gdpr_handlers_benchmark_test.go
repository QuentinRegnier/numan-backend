package gdpr_handlers_benchmark_test

import (
	"bytes"
	"database/sql/driver"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/gdpr_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/gin-gonic/gin"
)

func mockGDPRUserRows(userID int64) driver.Rows {
	now := time.Now().UTC()
	cols := []string{
		"id", "username", "email", "email_verified", "phone", "phone_verified",
		"password_hash", "first_name", "last_name", "birthdate", "sex", "bio",
		"profile_picture_id", "grade", "location", "school", "work", "badges",
		"desactivated", "banned", "ban_reason", "ban_expires_at", "created_at", "updated_at",
		"two_factor_enabled", "two_factor_method", "totp_secret", "trust_score", "last_infraction_at",
	}
	return test.NewMockRows(cols, [][]driver.Value{{
		userID, "bob", "bob@numan.test", true, "+33600000001", true,
		"pw-hash-ok", "Bob", "Martin", "1992-05-05T00:00:00Z", int64(0), "",
		nil, int64(0), "", "", "", []byte("{}"),
		false, false, nil, nil, now, now,
		false, int64(0), nil, float64(1.0), int64(0),
	}})
}

func setupGDPRBenchRouter(userID int64) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("userID", userID)
		c.Next()
	})
	r.DELETE("/users/me", gdpr_handlers.RequestAccountDeletionHandler)
	r.POST("/users/me/cancel-deletion", gdpr_handlers.CancelAccountDeletionHandler)
	r.GET("/users/me/deletion-status", gdpr_handlers.GetDeletionStatusHandler)
	r.POST("/admin/gdpr/erasure", gdpr_handlers.AdminForceErasureHandler)
	r.POST("/admin/gdpr/requisition/export", gdpr_handlers.AdminExportRequisitionHandler)
	r.POST("/admin/gdpr/replay-erasures", gdpr_handlers.AdminReplayErasuresHandler)
	r.POST("/admin/gdpr/redact-message", gdpr_handlers.AdminRedactMessageHandler)
	return r
}

func runGDPRBench(b *testing.B, r *gin.Engine, method, path string, payload []byte) {
	b.Helper()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var req *http.Request
		if payload != nil {
			req = httptest.NewRequest(method, path, bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
		} else {
			req = httptest.NewRequest(method, path, nil)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code < 200 || w.Code >= 300 {
			b.Fatalf("expected 2xx for %s %s, got %d: %s", method, path, w.Code, w.Body.String())
		}
	}
}

func BenchmarkRequestAccountDeletionHandler(b *testing.B) {
	_ = test.SetupTestRedisTB(b)
	_, cleanup := test.SetupMockDB(&testing.T{}, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "auth.func_load_user") {
			return mockGDPRUserRows(42), nil
		}
		return test.NewMockRows(nil, nil), nil
	}, func(query string, args []driver.NamedValue) (driver.Result, error) {
		return driver.RowsAffected(1), nil
	})
	b.Cleanup(cleanup)

	runGDPRBench(b, setupGDPRBenchRouter(42), http.MethodDelete, "/users/me", []byte(`{"password_hash":"pw-hash-ok","acknowledge_dm_retention":true}`))
}

func BenchmarkCancelAccountDeletionHandler(b *testing.B) {
	_ = test.SetupTestRedisTB(b)
	cols := []string{
		"id", "user_id", "email_sha256", "request_type", "state", "grace_until_ms", "requested_by",
		"reason", "progress_json", "report_json", "last_error", "created_at", "updated_at", "completed_at",
	}
	_, cleanup := test.SetupMockDB(&testing.T{}, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "SET state = 'CANCELED'") {
			return test.NewMockRows(cols, [][]driver.Value{{
				int64(77), int64(42), strings.Repeat("a", 64), int64(0), "CANCELED", domain.NowMillis() + 100000, int64(42),
				"", []byte(`{}`), []byte(`{}`), "", domain.NowMillis(), domain.NowMillis(), int64(0),
			}}), nil
		}
		return mockGDPRUserRows(42), nil
	}, func(query string, args []driver.NamedValue) (driver.Result, error) {
		return driver.RowsAffected(1), nil
	})
	b.Cleanup(cleanup)

	runGDPRBench(b, setupGDPRBenchRouter(42), http.MethodPost, "/users/me/cancel-deletion", nil)
}

func BenchmarkGetDeletionStatusHandler(b *testing.B) {
	_ = test.SetupTestRedisTB(b)
	_, cleanup := test.SetupMockDB(&testing.T{}, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"id"}, nil), nil
	}, nil)
	b.Cleanup(cleanup)

	runGDPRBench(b, setupGDPRBenchRouter(42), http.MethodGet, "/users/me/deletion-status", nil)
}

func BenchmarkAdminForceErasureHandler(b *testing.B) {
	_ = test.SetupTestRedisTB(b)
	_, cleanup := test.SetupMockDB(&testing.T{}, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "auth.func_load_user") {
			return mockGDPRUserRows(42), nil
		}
		return test.NewMockRows([]string{"id"}, nil), nil
	}, func(query string, args []driver.NamedValue) (driver.Result, error) {
		return driver.RowsAffected(1), nil
	})
	b.Cleanup(cleanup)

	runGDPRBench(b, setupGDPRBenchRouter(1), http.MethodPost, "/admin/gdpr/erasure", []byte(`{"user_id":42,"legal_basis_ref":"CNIL-2026-1"}`))
}

func BenchmarkAdminExportRequisitionHandler(b *testing.B) {
	_ = test.SetupTestRedisTB(b)
	_, cleanup := test.SetupMockDB(&testing.T{}, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "auth.func_load_user") {
			return mockGDPRUserRows(42), nil
		}
		return test.NewMockRows([]string{"id"}, nil), nil
	}, func(query string, args []driver.NamedValue) (driver.Result, error) {
		return driver.RowsAffected(1), nil
	})
	b.Cleanup(cleanup)

	runGDPRBench(b, setupGDPRBenchRouter(1), http.MethodPost, "/admin/gdpr/requisition/export", []byte(`{"user_id":42,"legal_basis_ref":"REQ-TJ-2026-1"}`))
}

func BenchmarkAdminReplayErasuresHandler(b *testing.B) {
	_ = test.SetupTestRedisTB(b)
	_, cleanup := test.SetupMockDB(&testing.T{}, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"id"}, nil), nil
	}, func(query string, args []driver.NamedValue) (driver.Result, error) {
		return driver.RowsAffected(1), nil
	})
	b.Cleanup(cleanup)

	runGDPRBench(b, setupGDPRBenchRouter(1), http.MethodPost, "/admin/gdpr/replay-erasures", []byte(`{"since_ms":1700000000000,"legal_basis_ref":"DR-2026-1","dry_run":true}`))
}

func BenchmarkAdminRedactMessageHandler(b *testing.B) {
	_ = test.SetupTestRedisTB(b)
	_, cleanup := test.SetupMockDB(&testing.T{}, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "FROM messaging.messages") {
			return test.NewMockRows([]string{"attachments"}, [][]driver.Value{{[]byte(`{}`)}}), nil
		}
		return test.NewMockRows(nil, nil), nil
	}, func(query string, args []driver.NamedValue) (driver.Result, error) {
		return driver.RowsAffected(1), nil
	})
	b.Cleanup(cleanup)

	runGDPRBench(b, setupGDPRBenchRouter(1), http.MethodPost, "/admin/gdpr/redact-message", []byte(`{"conversation_id":10,"message_id":20,"legal_basis_ref":"DPO-ART17-1","redact_mode":"REDACT_CONTENT","purge_attachments":false}`))
}
