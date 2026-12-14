package user_settings_handlers_test

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"net/http/httptest"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/user_settings_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/gin-gonic/gin"
)

func setupUserSettingsRouter(callerID any) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "trace-settings-test")
		if callerID != nil {
			c.Set("userID", callerID)
		}
		c.Next()
	})
	r.POST("/check-username", user_settings_handlers.CheckUsernameHandler)
	r.PUT("/settings/profile/update", user_settings_handlers.UpdateProfileHandler)
	r.PUT("/settings/privacy/update", user_settings_handlers.UpdatePrivacyHandler)
	r.PUT("/settings/notifications/update", user_settings_handlers.UpdateNotificationsHandler)
	r.PUT("/settings/display/update", user_settings_handlers.UpdateDisplayHandler)
	return r
}

func performSettingsRequest(r *gin.Engine, method, path string, body any) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		if s, ok := body.(string); ok {
			buf.WriteString(s)
		} else {
			_ = json.NewEncoder(&buf).Encode(body)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func mockSettingsDBQuery(userID int64, username string, usernameTaken bool) func(string, []driver.NamedValue) (driver.Rows, error) {
	now := domain.NowTime().UTC()
	return func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "func_check_unique") {
			return test.NewMockRows([]string{"exists"}, [][]driver.Value{{usernameTaken}}), nil
		}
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
				false, 0, nil, 0.85, int64(0),
			}},
		), nil
	}
}
