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

// AdminExportRequisitionHandler godoc
// @Summary      Exporter un dossier de réquisition judiciaire LCEN (Admin Grade 4 + WireGuard)
// @Description  Déchiffre à la volée (AES-256-GCM) `compliance.lcen_identity_vault`, agrège `compliance.lcen_activity_logs` et `moderation.legal_holds` actifs, avec journalisation CNIL obligatoire dans `compliance.vault_access_audit` (zéro PII dans les logs applicatifs).
// @Description
// @Description  **Authentication & Authorization:**
// @Description  - Authentication requirements: Route d'administration judiciaire nécessitant un JWT valide, une signature HMAC (`X-Signature`, `X-Timestamp`) et un accès réseau WireGuard.
// @Description  - Required permissions or roles: Administrateur Grade 4 habilité aux réquisitions judiciaires LCEN.
// @Description
// @Description  **Execution Workflow:**
// @Description  1. **Validation Synchrone :**
// @Description     - Extraction de l'identifiant administrateur depuis le contexte JWT (`pkg.GetUserIDFromContext`).
// @Description     - Binding JSON vers `gdpr_models.AdminRequisitionExportInput` et validation (`user_id > 0` ou `email` non vide, `legal_basis_ref` obligatoire).
// @Description  2. **Audit CNIL Obligatoire (Fail-Closed) :**
// @Description     - Initialisation/récupération du chiffreur coffre (`compliance_service.LoadVaultCryptoFromEnv`) et calcul éventuel du HMAC-SHA256 de `input.Email`.
// @Description     - Insertion synchrone dans `compliance.vault_access_audit` (`AuditActionExportRequisition`) **avant** toute lecture ou déchiffrement du coffre.
// @Description  3. **Lecture et Déchiffrement AES-256-GCM du Coffre :**
// @Description     - Chargement de l'enregistrement `compliance.lcen_identity_vault` (`postgres.FuncGetLCENIdentityVault`).
// @Description     - Déchiffrement à la volée (`vc.DecryptJSON`) de `CivilIdentityEnc` et `AccountMetaEnc` sans jamais journaliser de PII.
// @Description  4. **Agrégation Parallèle des Logs LCEN et Legal Holds :**
// @Description     - Lecture concurrente de `postgres.FuncQueryLCENActivityLogs` et `postgres.FuncListActiveLegalHoldsForUser` pour `targetUserID`.
// @Description     - Assemblage et renvoi HTTP 200 OK de `gdpr_models.AdminRequisitionExportOutput`.
// @Description
// @Description  **Error Responses & Reproduction Conditions:**
// @Description
// @Description  🔴 **400 Bad Request:**
// @Description
// @Description  - **[numan_error.CodeInvalidPayload] Requête mal formatée ou critères incomplets:**
// @Description    - Trigger: JSON invalide, absence simultanée de `user_id` et `email`, ou `legal_basis_ref` manquant.
// @Description    - Execution stage: Binding GIN du handler ou `AdminRequisitionExportInput.Validate()`.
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
// @Description  ⚫ **500 Internal Server Error:**
// @Description
// @Description  - **[numan_error.CodeInternalError] / [numan_error.CodeVaultCryptoError] Erreur d'infrastructure ou de déchiffrement:**
// @Description    - Trigger: Clé coffre absente/invalide, échec de l'audit CNIL (fail-closed), erreur de déchiffrement AES-256-GCM ou panne PostgreSQL.
// @Description    - Execution stage: Exécution du service métier `AdminExportRequisitionService`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeInternalError`
// @Tags         admin
// @Accept       json
// @Produce      json
// @Param        Authorization header string                                  true "Bearer <votre_jwt>"
// @Param        X-Signature   header string                                  true "Signature HMAC de la requête"
// @Param        X-Timestamp   header string                                  true "Timestamp Unix de la requête"
// @Param        input         body   gdpr_models.AdminRequisitionExportInput true "Critères de réquisition judiciaire"
// @Success      200  {object}  gdpr_models.AdminRequisitionExportOutput
// @Failure      400  {object}  numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401  {object}  numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403  {object}  numan_error.PublicErrorResponse "Forbidden"
// @Failure      500  {object}  numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /admin/gdpr/requisition/export [post]
func AdminExportRequisitionHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	var input gdpr_models.AdminRequisitionExportInput
	if errBind := jsoncodec.BindJSON(c, &input); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide ou paramètres de réquisition judiciaire manquants.", errBind))
		return
	}

	out, errSvc := gdpr_service.AdminExportRequisitionService(c.Request.Context(), callerID, input)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusOK, out)
}
