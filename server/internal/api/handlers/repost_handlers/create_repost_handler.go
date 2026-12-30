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

// CreateRepostHandler godoc
// @Summary      Republier une publication (Repost)
// @Description  Crée un alias léger de republication pointant vers la publication originale racine (règle anti-chaîne).
// @Description  Si l'utilisateur passe l'ID d'une republication existante, celle-ci est résolue automatiquement vers le post racine.
// @Description  L'opération est idempotente par couple (user_id, original_post_id) et renvoie 409 ALREADY_REPOSTED en cas de doublon.
// @Description
// @Description  **Authentication & Authorization:**
// @Description  - Route sécurisée (JWT + HMAC + RateLimiter + MaxBodySize).
// @Tags         reposts
// @Accept       json
// @Produce      json
// @Param        Authorization header string true "Bearer <votre_jwt>"
// @Param        X-Signature   header string true "Signature HMAC de la requête"
// @Param        X-Timestamp   header string true "Timestamp Unix de la requête"
// @Param        input         body   repost_models.CreateRepostInput true "Identifiant du post (ou repost) à republier"
// @Success      201  {object}  repost_models.CreateRepostOutput
// @Failure      400  {object}  numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401  {object}  numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403  {object}  numan_error.PublicErrorResponse "Forbidden (Private Post)"
// @Failure      404  {object}  numan_error.PublicErrorResponse "Not Found"
// @Failure      409  {object}  numan_error.PublicErrorResponse "Already Reposted"
// @Failure      500  {object}  numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /repost/set [post]
func CreateRepostHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	var input repost_models.CreateRepostInput
	if err := jsoncodec.BindJSON(c, &input); err != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide.", err))
		return
	}
	if err := input.Validate(); err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	output, err := repost_service.CreateRepostValidated(c.Request.Context(), callerID, input)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusCreated, output)
}
