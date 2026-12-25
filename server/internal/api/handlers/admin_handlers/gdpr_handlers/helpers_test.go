package gdpr_handlers

import (
	"database/sql/driver"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/gin-gonic/gin"
)

func setupAdminGDPRTestRouter(userID int64) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		if userID > 0 {
			c.Set("userID", userID)
		}
		c.Next()
	})
	r.POST("/admin/gdpr/erasure", AdminForceErasureHandler)
	r.POST("/admin/gdpr/requisition/export", AdminExportRequisitionHandler)
	r.POST("/admin/gdpr/replay-erasures", AdminReplayErasuresHandler)
	r.POST("/admin/gdpr/redact-message", AdminRedactMessageHandler)
	return r
}

func mockHandlerUserRows(userID int64) driver.Rows {
	now := time.Now().UTC()
	cols := []string{
		"id", "username", "email", "email_verified", "phone", "phone_verified",
		"password_hash", "first_name", "last_name", "birthdate", "sex", "bio",
		"profile_picture_id", "grade", "location", "school", "work", "badges",
		"desactivated", "banned", "ban_reason", "ban_expires_at", "created_at", "updated_at",
		"two_factor_enabled", "two_factor_method", "totp_secret",
		"trust_score", "last_infraction_at",
	}
	return test.NewMockRows(cols, [][]driver.Value{{
		userID, "bob", "bob@numan.test", true, "+33600000001", true,
		"pw-hash-ok", "Bob", "Martin", "1992-05-05T00:00:00Z", int64(0), "",
		nil, int64(0), "", "", "", []byte("{}"),
		false, false, nil, nil, now, now,
		false, int64(0), nil,
		float64(1.0), int64(0),
	}})
}
