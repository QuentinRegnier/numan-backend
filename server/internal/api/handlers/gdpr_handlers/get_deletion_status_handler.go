package gdpr_handlers

import (
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/jsoncodec"

	_ "github.com/QuentinRegnier/numan-backend/server/internal/domain/models/gdpr_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/gdpr_service"
	"github.com/gin-gonic/gin"
)

// GetDeletionStatusHandler godoc
// @Summary      Consulter le statut de sa demande de suppression RGPD
// @Description  Retourne l'état courant de la dernière demande de suppression du compte authentifié et la date prévue de purge définitive (zéro paramètre client).
// @Description
// @Description  **Authentication & Authorization:**
// @Description  - Authentication requirements: Route sécurisée nécessitant un token JWT valide, une signature HMAC (`X-Signature`, `X-Timestamp`) et soumise au `RateLimiter` global.
// @Description  - Required permissions or roles: Utilisateur authentifié consultant uniquement son propre statut (`pkg.GetUserIDFromContext`).
// @Description
// @Description  **Execution Workflow:**
// @Description  1. **Validation Synchrone :**
// @Description     - Extraction sécurisée de l'ID utilisateur depuis le contexte JWT via `pkg.GetUserIDFromContext` (aucun paramètre URL ou body accepté).
// @Description  2. **Lecture L3 du Statut d'Effacement :**
// @Description     - Interrogation de `postgres.FuncGetLatestErasureRequestByUser` pour récupérer la dernière demande associée à l'utilisateur.
// @Description     - Si aucune demande n'existe, renvoi immédiat de `{HasRequest: false}`.
// @Description  3. **Calcul de l'Annulabilité et Réponse :**
// @Description     - Calcul de `CanCancel` (`State` dans `{GRACE_PERIOD, REQUESTED}` et `nowMs < GraceUntilMs`).
// @Description     - Assemblage et renvoi HTTP 200 OK de `gdpr_models.DeletionStatusOutput`.
// @Description
// @Description  **Error Responses & Reproduction Conditions:**
// @Description
// @Description  🟡 **401 Unauthorized:**
// @Description
// @Description  - **[numan_error.CodeUnauthorized] Jeton invalide ou absent:**
// @Description    - Trigger: Le client HTTP n'envoie pas de token, ou le JWT est invalide/expiré.
// @Description    - Execution stage: Middleware d'authentification ou `pkg.GetUserIDFromContext`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeUnauthorized`
// @Description
// @Description  ⚫ **500 Internal Server Error:**
// @Description
// @Description  - **[numan_error.CodeInternalError] Erreur d'infrastructure inattendue:**
// @Description    - Trigger: Panne ou indisponibilité de PostgreSQL lors de la lecture de `compliance.erasure_requests`.
// @Description    - Execution stage: `postgres.FuncGetLatestErasureRequestByUser` dans `GetDeletionStatusService`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeInternalError`
// @Tags         gdpr
// @Produce      json
// @Param        Authorization header string true "Bearer <votre_jwt>"
// @Param        X-Signature   header string true "Signature HMAC de la requête"
// @Param        X-Timestamp   header string true "Timestamp Unix de la requête"
// @Success      200  {object}  gdpr_models.DeletionStatusOutput
// @Failure      401  {object}  numan_error.PublicErrorResponse "Unauthorized"
// @Failure      500  {object}  numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /users/me/deletion-status [get]
func GetDeletionStatusHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	out, errSvc := gdpr_service.GetDeletionStatusService(c.Request.Context(), callerID)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusOK, out)
}
