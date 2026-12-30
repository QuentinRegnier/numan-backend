package gdpr_handlers

import (
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/jsoncodec"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/gdpr_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/gdpr_service"
	"github.com/gin-gonic/gin"
)

// AdminRedactMessageHandler godoc
// @Summary      Caviarder ou supprimer définitivement un message privé (DPO RGPD Art. 17, Admin Grade 4 + WireGuard)
// @Description  Outil DPO de caviardage ciblé (`REDACT_CONTENT` → "[Message supprimé — RGPD]") ou de suppression physique (`HARD_DELETE_MESSAGE` via `ActionHardDelete` L3/L2/L1), avec purge 2-phase S3 optionnelle des pièces jointes, diffusion WebSocket temps réel et audit obligatoire dans `compliance.vault_access_audit`.
// @Description
// @Description  **Authentication & Authorization:**
// @Description  - Authentication requirements: Route d'administration DPO nécessitant un JWT valide, une signature HMAC (`X-Signature`, `X-Timestamp`) et un accès réseau WireGuard.
// @Description  - Required permissions or roles: Administrateur Grade 4 / Délégué à la Protection des Données (DPO).
// @Description
// @Description  **Execution Workflow:**
// @Description  1. **Validation Synchrone :**
// @Description     - Extraction de l'identifiant administrateur depuis le contexte JWT (`pkg.GetUserIDFromContext`).
// @Description     - Binding JSON vers `gdpr_models.AdminRedactMessageInput` et validation (`conversation_id > 0`, `message_id > 0`, `legal_basis_ref` obligatoire, `redact_mode` dans `{REDACT_CONTENT, HARD_DELETE_MESSAGE}`).
// @Description  2. **Audit CNIL Obligatoire (Fail-Closed) :**
// @Description     - Insertion synchrone dans `compliance.vault_access_audit` (`AuditActionRedactMessage`) avant toute mutation du message.
// @Description  3. **Exécution du Caviardage ou de la Suppression Physique :**
// @Description     - Mode `REDACT_CONTENT` : caviardage L3 (`postgres.FuncRedactMessageContentPG`) + L2 (`mongo.FuncRedactMessageContentL2`), éviction L1 en batch `UNLINK` (message + médias associés) et diffusion WebSocket `message.updated`.
// @Description     - Mode `HARD_DELETE_MESSAGE` : marquage S3 des pièces jointes (`FuncMarkMessageAttachmentsForPurgePG`), émission Write-Behind `ActionHardDelete` (`redis.EnqueueDB`), éviction L1 en batch `Pipeline` (`UNLINK` message/médias + `ZRem` `MessagesIndex`) et diffusion WebSocket `message.deleted`.
// @Description  4. **Réponse :**
// @Description     - Renvoi HTTP 200 OK avec `gdpr_models.AdminRedactMessageOutput`.
// @Description
// @Description  **Error Responses & Reproduction Conditions:**
// @Description
// @Description  🔴 **400 Bad Request:**
// @Description
// @Description  - **[numan_error.CodeInvalidPayload] Requête mal formatée ou mode de caviardage invalide:**
// @Description    - Trigger: JSON invalide, `conversation_id <= 0`, `message_id <= 0`, `legal_basis_ref` vide ou `redact_mode` inconnu.
// @Description    - Execution stage: Binding GIN du handler ou `AdminRedactMessageInput.Validate()`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeInvalidPayload`
// @Description
// @Description  🟡 **401 Unauthorized:**
// @Description
// @Description  - **[numan_error.CodeUnauthorized] Jeton invalide ou absent:**
// @Description    - Trigger: Le client HTTP n'envoie pas de token, ou le JWT administrateur est invalide/expiré.
// @Description    - Execution stage: Middleware d'authentification ou `pkg.GetUserIDFromContext`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeUnauthorized`
// @Description
// @Description  🟠 **403 Forbidden:**
// @Description
// @Description  - **[numan_error.CodeForbidden] Privilèges insuffisants:**
// @Description    - Trigger: L'appelant ne dispose pas du Grade 4 ou n'accède pas via le tunnel WireGuard requis.
// @Description    - Execution stage: Middleware de contrôle d'accès administrateur.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeForbidden`
// @Description
// @Description  🟤 **404 Not Found:**
// @Description
// @Description  - **[numan_error.CodeNotFound] Message introuvable:**
// @Description    - Trigger: Le message ciblé n'existe pas dans la conversation spécifiée.
// @Description    - Execution stage: `postgres.FuncRedactMessageContentPG` ou `postgres.FuncMarkMessageAttachmentsForPurgePG`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeNotFound`
// @Description
// @Description  ⚫ **500 Internal Server Error:**
// @Description
// @Description  - **[numan_error.CodeInternalError] Erreur d'infrastructure inattendue:**
// @Description    - Trigger: Échec d'écriture de l'audit CNIL (fail-closed), panne PostgreSQL ou échec d'enfilement Redis `EnqueueDB`.
// @Description    - Execution stage: Exécution profonde du service métier `AdminRedactMessageService`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeInternalError`
// @Tags         admin
// @Accept       json
// @Produce      json
// @Param        Authorization header string                              true "Bearer <votre_jwt>"
// @Param        X-Signature   header string                              true "Signature HMAC de la requête"
// @Param        X-Timestamp   header string                              true "Timestamp Unix de la requête"
// @Param        input         body   gdpr_models.AdminRedactMessageInput true "Paramètres de caviardage ciblé DPO"
// @Success      200  {object}  gdpr_models.AdminRedactMessageOutput
// @Failure      400  {object}  numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401  {object}  numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403  {object}  numan_error.PublicErrorResponse "Forbidden"
// @Failure      404  {object}  numan_error.PublicErrorResponse "Message Not Found"
// @Failure      500  {object}  numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /admin/gdpr/redact-message [post]
func AdminRedactMessageHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	var input gdpr_models.AdminRedactMessageInput
	if errBind := jsoncodec.BindJSON(c, &input); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide ou paramètres de caviardage manquants.", errBind))
		return
	}

	out, errSvc := gdpr_service.AdminRedactMessageService(c.Request.Context(), callerID, input)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusOK, out)
}
