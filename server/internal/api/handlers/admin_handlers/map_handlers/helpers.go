package map_handlers

import (
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
)

// ensureAdminPrivilege vérifie que le requérant possède le grade Administrateur lorsque user_grade est présent dans le contexte Gin.
func ensureAdminPrivilege(c *gin.Context) error {
	if rawGrade, exists := c.Get("user_grade"); exists {
		if grade, ok := rawGrade.(int); ok {
			if grade != variables.UserGradeAdmin && grade != variables.MemberRoleAdmin {
				return numan_error.NewForbidden(numan_error.CodeForbidden, "Privilèges d'administrateur requis.", nil)
			}
		}
	}
	return nil
}
