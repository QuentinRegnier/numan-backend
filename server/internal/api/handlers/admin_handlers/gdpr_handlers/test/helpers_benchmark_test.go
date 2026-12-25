package gdpr_handlers_benchmark_test

import (
	"bytes"
	"database/sql/driver"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	admin_gdpr_handlers "github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers/gdpr_handlers"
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
	r.POST("/admin/gdpr/erasure", admin_gdpr_handlers.AdminForceErasureHandler)
	r.POST("/admin/gdpr/requisition/export", admin_gdpr_handlers.AdminExportRequisitionHandler)
	r.POST("/admin/gdpr/replay-erasures", admin_gdpr_handlers.AdminReplayErasuresHandler)
	r.POST("/admin/gdpr/redact-message", admin_gdpr_handlers.AdminRedactMessageHandler)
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
