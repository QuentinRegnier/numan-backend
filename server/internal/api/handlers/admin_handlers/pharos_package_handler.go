package admin_handlers

import (
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/jsoncodec"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/moderation_service"
	"github.com/gin-gonic/gin"
)

// GeneratePHAROSPackageHandler godoc
// @Summary      Générer un bundle probatoire PHAROS / DSA Art. 18 (Admin Grade 4 + WireGuard)
// @Description  Génère un dossier structuré pour notification PHAROS / DSA Art. 18 comprenant le snapshot JSON du contenu, les gels judiciaires actifs, les chemins binaires scellés sur `minio-legal-vault`, et les logs techniques LCEN (IP/ports) de l'auteur. Enregistre obligatoirement un accès audité dans `compliance.vault_access_audit`.
// @Tags         admin
// @Accept       json
// @Produce      json
// @Param        Authorization header string                               true "Bearer <votre_jwt>"
// @Param        X-Signature   header string                               true "Signature HMAC de la requête"
// @Param        X-Timestamp   header string                               true "Timestamp Unix de la requête"
// @Param        input         body   moderation_models.PHAROSPackageInput true "Paramètres cible et référence légale PHAROS / DSA Art. 18"
// @Success      200  {object}  moderation_models.PHAROSPackageOutput
// @Failure      400  {object}  numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401  {object}  numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403  {object}  numan_error.PublicErrorResponse "Forbidden"
// @Failure      500  {object}  numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /admin/moderation/pharos-package [post]
func GeneratePHAROSPackageHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	var input moderation_models.PHAROSPackageInput
	if errBind := jsoncodec.BindJSON(c, &input); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide ou paramètres PHAROS manquants.", errBind))
		return
	}

	out, errSvc := moderation_service.GeneratePHAROSPackageService(c.Request.Context(), callerID, input)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusOK, out)
}
