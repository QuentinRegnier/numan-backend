package auth_handlers_test

import (
	"database/sql/driver"
	"strings"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/auth_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/gin-gonic/gin"
)

func setupAuthTestRouter(callerID any, firebaseID string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/signup", auth_handlers.SignUpHandler)
	r.POST("/login", auth_handlers.LoginHandler)

	secured := r.Group("/")
	secured.Use(func(c *gin.Context) {
		if callerID != nil {
			c.Set("userID", callerID)
		}
		if firebaseID != "" {
			c.Set("firebase_installation_id", firebaseID)
		}
		c.Next()
	})
	secured.POST("/logout", auth_handlers.LogoutHandler)
	secured.GET("/session/get", auth_handlers.GetSessionsHandler)
	secured.DELETE("/session/delete", auth_handlers.DeleteSessionHandler)
	secured.POST("/certification", auth_handlers.AddCertificationHandler)
	return r
}

func mockUserRows(userID int64, username, email, passwordHash string, banned, desactivated bool) driver.Rows {
	now := domain.NowTime()
	return test.NewMockRows(
		[]string{
			"id", "username", "email", "email_verified", "phone", "phone_verified",
			"password_hash", "first_name", "last_name", "birthdate", "sex", "bio",
			"profile_picture_id", "grade", "location", "school", "work", "badges",
			"desactivated", "banned", "ban_reason", "ban_expires_at", "created_at", "updated_at",
			"two_factor_enabled", "two_factor_method", "totp_secret", "trust_score", "last_infraction_at",
		},
		[][]driver.Value{{
			userID, username, email, true, "+33612345678", true,
			passwordHash, "Alice", "Dupont", "2000-01-01T00:00:00Z", 1, "Bio",
			nil, 0, "Paris", nil, nil, "{}",
			desactivated, banned, nil, nil, now, now,
			false, 0, nil, 0.80, int64(0),
		}},
	)
}

func mockEmptyUserRows() driver.Rows {
	return test.NewMockRows(
		[]string{
			"id", "username", "email", "email_verified", "phone", "phone_verified",
			"password_hash", "first_name", "last_name", "birthdate", "sex", "bio",
			"profile_picture_id", "grade", "location", "school", "work", "badges",
			"desactivated", "banned", "ban_reason", "ban_expires_at", "created_at", "updated_at",
			"two_factor_enabled", "two_factor_method", "totp_secret", "trust_score", "last_infraction_at",
		},
		nil,
	)
}

func mockSessionViewRows(sessionID int64) driver.Rows {
	now := domain.NowMillis()
	exp := now + int64(24*time.Hour/time.Millisecond)
	return test.NewMockRows(
		[]string{"id", "device_info", "ip_history", "created_at", "expires_at"},
		[][]driver.Value{{
			sessionID, []byte(`{"os":"iOS","model":"iPhone"}`), `{127.0.0.1}`, now, exp,
		}},
	)
}

func setupAuthMockDBForLogin(t *testing.T, userID int64, email, passwordHash string, banned, desactivated bool) {
	t.Helper()
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		q := strings.ToLower(query)
		if strings.Contains(q, "load_user") && !strings.Contains(q, "session") {
			if userID == 0 {
				return mockEmptyUserRows(), nil
			}
			return mockUserRows(userID, "alice", email, passwordHash, banned, desactivated), nil
		}
		return test.NewMockRows([]string{"id"}, nil), nil
	}, func(query string, args []driver.NamedValue) (driver.Result, error) {
		return driver.RowsAffected(1), nil
	})
}
