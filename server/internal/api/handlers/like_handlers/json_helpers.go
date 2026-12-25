package like_handlers

import (
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/gin-gonic/gin"
)

// okLikeResponseBytes pré-sérialise la réponse statique des endpoints de like/unlike
// afin d'éviter l'allocation d'une map gin.H et la réflexion json.Marshal à chaque requête.
var okLikeResponseBytes = []byte(`{"message":"Action prise en compte"}`)

const jsonContentType = pkg.JSONContentType

// bindJSONPooled délègue au codec central pkg.BindJSON (goccy/go-json + buffer poolé 64 KiB + validateur Gin).
func bindJSONPooled(c *gin.Context, dst any) error {
	return pkg.BindJSON(c, dst)
}
