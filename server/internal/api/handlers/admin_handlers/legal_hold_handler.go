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

// CreateLegalHoldHandler godoc
// @Summary      Poser un gel judiciaire explicite (Legal Hold, Admin Grade 4 + WireGuard)
// @Description  Place un contenu ou compte sous gel judiciaire (`moderation.legal_holds`), scelle le snapshot JSON en PostgreSQL et copie les médias binaires associés dans `minio-legal-vault` avec journalisation obligatoire dans `compliance.vault_access_audit`.
// @Tags         admin
// @Accept       json
// @Produce      json
// @Param        Authorization header string                                 true "Bearer <votre_jwt>"
// @Param        X-Signature   header string                                 true "Signature HMAC de la requête"
// @Param        X-Timestamp   header string                                 true "Timestamp Unix de la requête"
// @Param        input         body   moderation_models.CreateLegalHoldInput true "Paramètres du gel judiciaire"
// @Success      200  {object}  moderation_models.CreateLegalHoldOutput
// @Failure      400  {object}  numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401  {object}  numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403  {object}  numan_error.PublicErrorResponse "Forbidden"
// @Failure      500  {object}  numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /admin/gdpr/legal-hold [post]
func CreateLegalHoldHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	var input moderation_models.CreateLegalHoldInput
	if errBind := jsoncodec.BindJSON(c, &input); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide ou paramètres de gel judiciaire manquants.", errBind))
		return
	}

	out, errSvc := moderation_service.CreateLegalHoldService(c.Request.Context(), callerID, input)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusOK, out)
}

// ReleaseLegalHoldHandler godoc
// @Summary      Lever un gel judiciaire actif (Admin Grade 4 + WireGuard)
// @Description  Lève un gel judiciaire actif (`released_at = now_ms`), journalise l'action dans `compliance.vault_access_audit`, et purge optionnellement les binaires non référencés ailleurs dans `minio-legal-vault`.
// @Tags         admin
// @Accept       json
// @Produce      json
// @Param        Authorization header string                                  true "Bearer <votre_jwt>"
// @Param        X-Signature   header string                                  true "Signature HMAC de la requête"
// @Param        X-Timestamp   header string                                  true "Timestamp Unix de la requête"
// @Param        input         body   moderation_models.ReleaseLegalHoldInput true "Paramètres de levée de gel judiciaire"
// @Success      200  {object}  moderation_models.ReleaseLegalHoldOutput
// @Failure      400  {object}  numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401  {object}  numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403  {object}  numan_error.PublicErrorResponse "Forbidden"
// @Failure      404  {object}  numan_error.PublicErrorResponse "Legal Hold Not Found"
// @Failure      500  {object}  numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /admin/gdpr/legal-hold/release [post]
func ReleaseLegalHoldHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	var input moderation_models.ReleaseLegalHoldInput
	if errBind := jsoncodec.BindJSON(c, &input); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide ou paramètres de levée de gel manquants.", errBind))
		return
	}

	out, errSvc := moderation_service.ReleaseLegalHoldService(c.Request.Context(), callerID, input)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusOK, out)
}
