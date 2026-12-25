package jsoncodec

import (
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/gin-gonic/gin"
)

// BindJSON delegates to the central pkg.BindJSON codec (goccy/go-json + pooled buffer + Gin validator).
func BindJSON(c *gin.Context, dst any) error {
	return pkg.BindJSON(c, dst)
}

// WriteJSON delegates to the central pkg.WriteJSON codec (goccy/go-json).
func WriteJSON(c *gin.Context, status int, payload any) {
	pkg.WriteJSON(c, status, payload)
}
