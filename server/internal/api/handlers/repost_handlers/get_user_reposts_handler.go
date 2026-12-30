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

// GetUserRepostsHandler godoc
// @Summary      Lister les republications d'un profil (onglet Reposts)
// @Description  Retourne la liste paginée des republications d'un utilisateur depuis l'index dédié `user_reposts_index` (L1 -> L2 -> L3),
// @Description  avec filtrage strict à la lecture (posts supprimés, privés, modérés ou auteurs bloqués ignorés silencieusement).
// @Tags         reposts
// @Accept       json
// @Produce      json
// @Param        Authorization header string true "Bearer <votre_jwt>"
// @Param        X-Signature   header string true "Signature HMAC de la requête"
// @Param        X-Timestamp   header string true "Timestamp Unix de la requête"
// @Param        input         body   repost_models.GetUserRepostsInput true "Paramètres de pagination du profil cible"
// @Success      200  {object}  repost_models.GetUserRepostsOutput
// @Failure      400  {object}  numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401  {object}  numan_error.PublicErrorResponse "Unauthorized"
// @Failure      500  {object}  numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /repost/user/get [post]
func GetUserRepostsHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	var input repost_models.GetUserRepostsInput
	if err := jsoncodec.BindJSON(c, &input); err != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide.", err))
		return
	}
	if err := input.Validate(); err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	output, err := repost_service.GetUserRepostsValidated(c.Request.Context(), callerID, input)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusOK, output)
}
