package gdpr_handlers

import (
	"io"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/jsoncodec"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/gdpr_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/gdpr_service"
	"github.com/gin-gonic/gin"
)

// CancelAccountDeletionHandler godoc
// @Summary      Annuler une demande de suppression pendant la période de grâce
// @Description  Annule la demande d'effacement tant que l'état est `GRACE_PERIOD` et `now < grace_until_ms`, réactive le compte et envoie l'e-mail de confirmation d'annulation.
// @Description
// @Description  **Authentication & Authorization:**
// @Description  - Authentication requirements: Route sécurisée nécessitant un token JWT valide, une signature HMAC (`X-Signature`, `X-Timestamp`) et soumise au `RateLimiter` global.
// @Description  - Required permissions or roles: Utilisateur authentifié agissant exclusivement sur son propre compte (`pkg.GetUserIDFromContext`).
// @Description
// @Description  **Execution Workflow:**
// @Description  1. **Validation Synchrone :**
// @Description     - Extraction de l'ID utilisateur depuis le contexte JWT (`pkg.GetUserIDFromContext`).
// @Description     - Binding JSON optionnel vers `gdpr_models.CancelDeletionInput` (sauté sans allocation de décodeur si `ContentLength == 0`, sinon tolère `io.EOF`) et validation (`input.Validate()`).
// @Description  2. **Annulation Atomique en Base L3 :**
// @Description     - Transition atomique `GRACE_PERIOD -> CANCELED` via `postgres.FuncCancelErasureRequestInGrace` si `now < grace_until_ms`.
// @Description  3. **Réactivation et Notification :**
// @Description     - Réactivation du compte (`postgres.FuncSetUserDeactivated(..., false, ...)`).
// @Description     - Chargement de l'email utilisateur (`postgres.FuncLoadUser`) et expédition de l'e-mail de confirmation d'annulation (`gdpr_deletion_canceled`) via `email_service.DispatchSecurityEmail`.
// @Description     - Renvoi HTTP 200 OK avec `gdpr_models.CancelDeletionOutput`.
// @Description
// @Description  **Error Responses & Reproduction Conditions:**
// @Description
// @Description  🔴 **400 Bad Request:**
// @Description
// @Description  - **[numan_error.CodeInvalidPayload] Requête mal formatée ou motif invalide:**
// @Description    - Trigger: Corps JSON syntaxiquement invalide ou `reason` dépassant la longueur autorisée.
// @Description    - Execution stage: Binding GIN du handler ou `CancelDeletionInput.Validate()`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeInvalidPayload`
// @Description
// @Description  🟡 **401 Unauthorized:**
// @Description
// @Description  - **[numan_error.CodeUnauthorized] Jeton invalide ou absent:**
// @Description    - Trigger: Le client HTTP n'envoie pas de token ou le JWT est invalide/expiré.
// @Description    - Execution stage: Middleware d'authentification ou `pkg.GetUserIDFromContext`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeUnauthorized`
// @Description
// @Description  🟣 **409 Conflict:**
// @Description
// @Description  - **[numan_error.CodeErasureNotCancelable] Demande non annulable:**
// @Description    - Trigger: Aucune demande en `GRACE_PERIOD` active (période de grâce expirée, purge déjà engagée ou aucune demande existante).
// @Description    - Execution stage: `postgres.FuncCancelErasureRequestInGrace` dans `CancelAccountDeletionService`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeErasureNotCancelable`
// @Description
// @Description  ⚫ **500 Internal Server Error:**
// @Description
// @Description  - **[numan_error.CodeInternalError] Erreur d'infrastructure inattendue:**
// @Description    - Trigger: Panne PostgreSQL lors de la transition d'état ou de la réactivation du compte.
// @Description    - Execution stage: Exécution profonde du service métier `CancelAccountDeletionService`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeInternalError`
// @Tags         gdpr
// @Accept       json
// @Produce      json
// @Param        Authorization header string                          true  "Bearer <votre_jwt>"
// @Param        X-Signature   header string                          true  "Signature HMAC de la requête"
// @Param        X-Timestamp   header string                          true  "Timestamp Unix de la requête"
// @Param        input         body   gdpr_models.CancelDeletionInput false "Motif optionnel d'annulation"
// @Success      200  {object}  gdpr_models.CancelDeletionOutput
// @Failure      400  {object}  numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401  {object}  numan_error.PublicErrorResponse "Unauthorized"
// @Failure      409  {object}  numan_error.PublicErrorResponse "Erasure Not Cancelable"
// @Failure      500  {object}  numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /users/me/cancel-deletion [post]
func CancelAccountDeletionHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	var input gdpr_models.CancelDeletionInput
	if c.Request.Body != nil && c.Request.ContentLength != 0 {
		if errBind := jsoncodec.BindJSON(c, &input); errBind != nil && !numan_error.Is(errBind, io.EOF) {
			numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide pour l'annulation.", errBind))
			return
		}
	}

	out, errSvc := gdpr_service.CancelAccountDeletionService(c.Request.Context(), callerID, input)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusOK, out)
}
