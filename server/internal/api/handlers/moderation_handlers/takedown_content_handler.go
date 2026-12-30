package moderation_handlers

import (
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/jsoncodec"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/moderation_service"
	"github.com/gin-gonic/gin"
)

// TakedownContentHandler godoc
// @Summary      Retrait immédiat d'un contenu illicite (Multi-Entités + Coffre-Fort LCEN art. 6 VI)
// @Description  Retire immédiatement un contenu illicite (Post, Comment, Message, Media, POI ou POIReview) sur toutes les couches (L1 Redis, L2 MongoDB, L3 PostgreSQL). Pour les catégories gravement illicites (terrorism, csam, hate_speech, severe_harassment, threat_to_life), scelle automatiquement le snapshot JSON en PostgreSQL (`moderation.legal_holds`) et copie les binaires médias associés dans `minio-legal-vault` avant suppression active.
// @Tags         moderation
// @Accept       json
// @Produce      json
// @Param        Authorization header string                                 true "Bearer <votre_jwt>"
// @Param        X-Signature   header string                                 true "Signature HMAC de la requête"
// @Param        X-Timestamp   header string                                 true "Timestamp Unix de la requête"
// @Param        input         body   moderation_models.TakedownContentInput true "Cible, motif DSA, catégorie illicite et option de blocage auteur"
// @Success      200  {object}  moderation_models.TakedownContentOutput
// @Failure      400  {object}  numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401  {object}  numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403  {object}  numan_error.PublicErrorResponse "Forbidden"
// @Failure      500  {object}  numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /moderation/content/takedown [post]
func TakedownContentHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	var input moderation_models.TakedownContentInput
	if errBind := jsoncodec.BindJSON(c, &input); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide ou paramètres de retrait manquants.", errBind))
		return
	}

	out, errSvc := moderation_service.TakedownIllicitContentService(c.Request.Context(), callerID, input)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusOK, out)
}
