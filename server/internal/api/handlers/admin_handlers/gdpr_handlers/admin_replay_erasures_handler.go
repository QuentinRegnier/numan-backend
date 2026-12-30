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

// AdminReplayErasuresHandler godoc
// @Summary      Rejouer les effacements RGPD post-restauration de backup (Non-Résurrection, Admin Grade 4 + WireGuard)
// @Description  Liste les effacements `COMPLETED` depuis `since_ms`, détecte tout compte éventuellement ressuscité après une restauration de sauvegarde PostgreSQL, et relance immédiatement sa purge définitive (avec support `dry_run` et audit obligatoire).
// @Description
// @Description  **Authentication & Authorization:**
// @Description  - Authentication requirements: Route d'administration critique (Disaster Recovery) nécessitant un JWT valide, une signature HMAC (`X-Signature`, `X-Timestamp`) et un accès réseau WireGuard.
// @Description  - Required permissions or roles: Administrateur Grade 4.
// @Description
// @Description  **Execution Workflow:**
// @Description  1. **Validation Synchrone :**
// @Description     - Extraction de l'identifiant administrateur depuis le contexte JWT (`pkg.GetUserIDFromContext`).
// @Description     - Binding JSON vers `gdpr_models.AdminReplayErasuresInput` et validation (`since_ms >= 0`, `legal_basis_ref` obligatoire).
// @Description  2. **Audit CNIL Obligatoire (Fail-Closed) :**
// @Description     - Insertion synchrone dans `compliance.vault_access_audit` (`AuditActionReplayErasures`) avant toute lecture ou rejeu.
// @Description  3. **Détection Ensembliste Anti-Résurrection :**
// @Description     - Extraction des demandes `COMPLETED` depuis `since_ms` (`postgres.FuncListCompletedErasuresSince`).
// @Description     - Vérification par lot en une seule requête SQL (`postgres.FuncCheckUsersExistPG` via `WHERE id = ANY($1)`) des utilisateurs encore présents dans `auth.users`.
// @Description  4. **Rejeu de Purge ou Mode Dry-Run :**
// @Description     - Si `dry_run == false`, création d'une demande `ErasureTypeAdminForced` (`FuncCreateErasureRequest`), désactivation L3, révocation des sessions L3 et purge L1 en batch `UNLINK` exécutées en parallèle pour chaque compte ressuscité.
// @Description     - Renvoi HTTP 200 OK avec `gdpr_models.AdminReplayErasuresOutput`.
// @Description
// @Description  **Error Responses & Reproduction Conditions:**
// @Description
// @Description  🔴 **400 Bad Request:**
// @Description
// @Description  - **[numan_error.CodeInvalidPayload] Requête mal formatée ou paramètres invalides:**
// @Description    - Trigger: JSON invalide, `since_ms < 0` ou `legal_basis_ref` manquant.
// @Description    - Execution stage: Binding GIN du handler ou `AdminReplayErasuresInput.Validate()`.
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
// @Description  - **[numan_error.CodeInternalError] Erreur d'infrastructure inattendue:**
// @Description    - Trigger: Échec d'écriture de l'audit CNIL (fail-closed) ou panne PostgreSQL lors du listing/rejeu des effacements.
// @Description    - Execution stage: Exécution profonde du service métier `AdminReplayErasuresService`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeInternalError`
// @Tags         admin
// @Accept       json
// @Produce      json
// @Param        Authorization header string                               true "Bearer <votre_jwt>"
// @Param        X-Signature   header string                               true "Signature HMAC de la requête"
// @Param        X-Timestamp   header string                               true "Timestamp Unix de la requête"
// @Param        input         body   gdpr_models.AdminReplayErasuresInput true "Paramètres de rejeu anti-résurrection"
// @Success      200  {object}  gdpr_models.AdminReplayErasuresOutput
// @Failure      400  {object}  numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401  {object}  numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403  {object}  numan_error.PublicErrorResponse "Forbidden"
// @Failure      500  {object}  numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /admin/gdpr/replay-erasures [post]
func AdminReplayErasuresHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	var input gdpr_models.AdminReplayErasuresInput
	if errBind := jsoncodec.BindJSON(c, &input); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide ou paramètres de rejeu post-backup manquants.", errBind))
		return
	}

	out, errSvc := gdpr_service.AdminReplayErasuresService(c.Request.Context(), callerID, input)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusOK, out)
}
