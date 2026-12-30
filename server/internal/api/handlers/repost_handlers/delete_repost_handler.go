package repost_handlers

import (
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/jsoncodec"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/repost_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/repost_service"
	"github.com/gin-gonic/gin"
)

// DeleteRepostHandler godoc
// @Summary      Annuler une republication (Unrepost)
// @Description  Supprime (soft-delete asynchrone L3, suppression L2/L1) une republication de l'utilisateur courant.
// @Description  Accepte aussi bien l'ID du post original que l'ID du repost. Opération idempotente sans compteur négatif.
// @Tags         reposts
// @Accept       json
// @Produce      json
// @Param        Authorization header string true "Bearer <votre_jwt>"
// @Param        X-Signature   header string true "Signature HMAC de la requête"
// @Param        X-Timestamp   header string true "Timestamp Unix de la requête"
// @Param        input         body   repost_models.DeleteRepostInput true "Identifiant du post (ou repost) à annuler"
// @Success      200  {object}  map[string]string
// @Failure      400  {object}  numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401  {object}  numan_error.PublicErrorResponse "Unauthorized"
// @Failure      500  {object}  numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /repost/delete [post]
func DeleteRepostHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	var input repost_models.DeleteRepostInput
	if err := jsoncodec.BindJSON(c, &input); err != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide.", err))
		return
	}
	if err := input.Validate(); err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	if err := repost_service.DeleteRepostValidated(c.Request.Context(), callerID, input); err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusOK, gin.H{"message": "Republication supprimée avec succès."})
}
