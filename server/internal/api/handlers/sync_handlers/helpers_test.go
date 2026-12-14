package sync_handlers_test

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"net/http/httptest"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/sync_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/gin-gonic/gin"
)

func setupSyncRouter(callerID any) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "trace-sync-test")
		if callerID != nil {
			c.Set("userID", callerID)
		}
		c.Next()
	})
	r.POST("/sync/deltas", sync_handlers.GetDeltasHandler)
	r.POST("/sync/activity", sync_handlers.SyncActivityHandler)
	r.POST("/sync/identity", sync_handlers.SyncIdentityHandler)
	r.POST("/sync/inbox", sync_handlers.SyncInboxHandler)
	r.POST("/sync/messages", sync_handlers.SyncMessagesHandler)
	return r
}

func performSyncRequest(r *gin.Engine, path string, body any) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		if s, ok := body.(string); ok {
			buf.WriteString(s)
		} else {
			_ = json.NewEncoder(&buf).Encode(body)
		}
	}
	req := httptest.NewRequest("POST", path, &buf)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func mockSyncUserRows(userID int64, username string) driver.Rows {
	now := domain.NowTime().UTC()
	return test.NewMockRows(
		[]string{
			"id", "username", "email", "email_verified", "phone", "phone_verified",
			"password_hash", "first_name", "last_name", "birthdate", "sex", "bio",
			"profile_picture_id", "grade", "location", "school", "work", "badges",
			"desactivated", "banned", "ban_reason", "ban_expires_at", "created_at", "updated_at",
			"two_factor_enabled", "two_factor_method", "totp_secret", "trust_score", "last_infraction_at",
		},
		[][]driver.Value{{
			userID, username, username + "@example.com", true, "+33612345678", true,
			"$2a$10$hash", "Alice", "Dupont", "2000-01-01T00:00:00Z", 1, "Bio",
			nil, 0, "Paris", nil, nil, "{}",
			false, false, nil, nil, now, now,
			false, 0, nil, 0.80, int64(0),
		}},
	)
}
