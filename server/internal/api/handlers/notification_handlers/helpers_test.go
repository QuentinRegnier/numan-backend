package notification_handlers_test

import (
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/notification_handlers"
	"github.com/gin-gonic/gin"
)

func setupNotificationTestRouter(callerID any) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	if callerID != nil {
		r.Use(func(c *gin.Context) {
			c.Set("userID", callerID)
			c.Next()
		})
	}
	r.POST("/notifications/get", notification_handlers.GetNotificationsHandler)
	r.POST("/notifications/read", notification_handlers.ReadNotificationsHandler)
	return r
}
