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

// AdminForceErasureHandler godoc
// @Summary      Déclencher un effacement immédiat RGPD Art. 17 (Admin Grade 4 + WireGuard)
// @Description  Crée une demande d'effacement immédiate (`grace_until_ms = now`, `GDPR_ART17_IMMEDIATE`), révoque toutes les sessions, désactive le compte et journalise obligatoirement l'opération dans `compliance.vault_access_audit`.
// @Description
// @Description  **Authentication & Authorization:**
// @Description  - Authentication requirements: Route d'administration critique nécessitant un JWT valide, une signature HMAC (`X-Signature`, `X-Timestamp`) et un accès réseau WireGuard.
// @Description  - Required permissions or roles: Administrateur Grade 4 (DPO / conformité légale).
// @Description
// @Description  **Execution Workflow:**
// @Description  1. **Validation Synchrone :**
// @Description     - Extraction de l'identifiant administrateur depuis le contexte JWT (`pkg.GetUserIDFromContext`).
// @Description     - Binding JSON vers `gdpr_models.AdminForceErasureInput` et validation (`user_id > 0`, `legal_basis_ref` obligatoire).
// @Description  2. **Audit CNIL Obligatoire (Fail-Closed) :**
// @Description     - Insertion synchrone dans `compliance.vault_access_audit` (`compliance_service.RecordVaultAccessAudit` avec `AuditActionForceErasure`). En cas d'échec, l'opération s'interrompt immédiatement.
// @Description  3. **Création de la Demande d'Effacement Immédiat :**
// @Description     - Chargement de l'utilisateur cible (`postgres.FuncLoadUser`), calcul de l'empreinte HMAC-SHA256 de l'email (`compliance_service.LoadVaultCryptoFromEnv`) et instantané des sessions actives (`postgres.FuncLoadAllUserSessions`).
// @Description     - Insertion de la demande (`postgres.FuncCreateErasureRequest`) en état `REQUESTED` avec `grace_until_ms = now`.
// @Description  4. **Isolement Immédiat et Traçabilité LCEN :**
// @Description     - Exécution concurrente de la désactivation L3 (`FuncSetUserDeactivated`), de la révocation des sessions L3 (`FuncDeleteAllUserSessionsPG`) et de la purge L1 en batch `UNLINK`/`Pipeline` + kick WebSocket (`PurgeAllUserDataFromL1`).
// @Description     - Enregistrement asynchrone de l'événement technique LCEN (`LCENActionAccountClose`) et renvoi HTTP 200 OK avec `gdpr_models.AdminForceErasureOutput`.
// @Description
// @Description  **Error Responses & Reproduction Conditions:**
// @Description
// @Description  🔴 **400 Bad Request:**
// @Description
// @Description  - **[numan_error.CodeInvalidPayload] Requête mal formatée ou référence légale manquante:**
// @Description    - Trigger: JSON invalide, `user_id <= 0` ou `legal_basis_ref` vide.
// @Description    - Execution stage: Binding GIN du handler ou `AdminForceErasureInput.Validate()`.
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
// @Description  🟣 **409 Conflict:**
// @Description
// @Description  - **[numan_error.CodeErasureAlreadyPending] Demande d'effacement déjà active:**
// @Description    - Trigger: Une demande d'effacement active existe déjà pour `input.UserID`.
// @Description    - Execution stage: `postgres.FuncCreateErasureRequest`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeErasureAlreadyPending`
// @Description
// @Description  ⚫ **500 Internal Server Error:**
// @Description
// @Description  - **[numan_error.CodeInternalError] / [numan_error.CodeVaultCryptoError] Erreur d'infrastructure critique:**
// @Description    - Trigger: Échec d'écriture de l'audit CNIL (fail-closed), clé coffre indisponible ou panne PostgreSQL.
// @Description    - Execution stage: `RecordVaultAccessAudit`, `LoadVaultCryptoFromEnv` ou `FuncCreateErasureRequest`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeInternalError`
// @Tags         admin
// @Accept       json
// @Produce      json
// @Param        Authorization header string                             true "Bearer <votre_jwt>"
// @Param        X-Signature   header string                             true "Signature HMAC de la requête"
// @Param        X-Timestamp   header string                             true "Timestamp Unix de la requête"
// @Param        input         body   gdpr_models.AdminForceErasureInput true "Paramètres de purge forcée RGPD"
// @Success      200  {object}  gdpr_models.AdminForceErasureOutput
// @Failure      400  {object}  numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401  {object}  numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403  {object}  numan_error.PublicErrorResponse "Forbidden"
// @Failure      409  {object}  numan_error.PublicErrorResponse "Erasure Already Pending"
// @Failure      500  {object}  numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /admin/gdpr/erasure [post]
func AdminForceErasureHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	var input gdpr_models.AdminForceErasureInput
	if errBind := jsoncodec.BindJSON(c, &input); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide ou paramètres d'effacement forcé manquants.", errBind))
		return
	}

	out, errSvc := gdpr_service.AdminForceErasureService(c.Request.Context(), callerID, input)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusOK, out)
}
