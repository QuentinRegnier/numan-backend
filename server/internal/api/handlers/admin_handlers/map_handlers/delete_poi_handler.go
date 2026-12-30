package map_handlers

import (
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/jsoncodec"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/map_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/map_service"
	"github.com/gin-gonic/gin"
)

// DeletePOIHandler godoc
// @Summary      Supprimer un ou plusieurs Points d'Intérêt (Admin)
// @Description  Permet exclusivement à un Administrateur de supprimer logiquement (Soft Delete) un ou plusieurs Points d'Intérêt (`[]POI_IDs`). Purge immédiatement les objets du cache Redis L1 (`POIs`), leurs entrées dans l'index spatial Redis GEO (`POIsGeo` via `ZREM`) et les avis associés, puis ordonnance la suppression logique asynchrone en PostgreSQL L3 (`TargetPostgres`).
// @Description
// @Description  **Authentication & Authorization:**
// @Description  - Authentication requirements: Route sécurisée Admin nécessitant un JWT valide, une signature HMAC valide et l'accès réseau WireGuard.
// @Description  - Required permissions or roles: Grade Administrateur (`UserGradeAdmin = 4`).
// @Description
// @Description  **Execution Workflow:**
// @Description  1. **Validation Synchrone & Contrôle d'Accès :**
// @Description     - Extraction de l'ID administrateur (`pkg.GetUserIDFromContext`) et vérification du privilège Admin (`ensureAdminPrivilege`).
// @Description     - Binding JSON GIN et validation de la liste `poi_ids` (non vide, identifiants strictement positifs).
// @Description  2. **Purge Synchrone L1 :**
// @Description     - Suppression dédupliquée des objets POIs dans Redis (`UNLINK`), retrait de l'index GEO (`ZREM`) et purge des avis textuels associés (`PurgePOIReviewsFromL1`).
// @Description  3. **Persistance Write-Behind & Réponse :**
// @Description     - Envoi groupé (`redis.EnqueueDBBatch`) des événements Soft Delete (`visibility = -1`) et des logs de conformité LCEN vers PostgreSQL L3.
// @Description
// @Description  **Error Responses & Reproduction Conditions:**
// @Description
// @Description  🔴 **400 Bad Request:**
// @Description
// @Description  - **[numan_error.CodeInvalidPayload] Requête mal formatée ou identifiants invalides:**
// @Description    - Trigger: JSON invalide, liste `poi_ids` vide ou contenant un identifiant `<= 0`.
// @Description    - Execution stage: Validation GIN / `DeletePOIInput.Validate`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeInvalidPayload`
// @Description
// @Description  🟡 **401 Unauthorized:**
// @Description
// @Description  - **[numan_error.CodeUnauthorized] Jeton invalide ou absent:**
// @Description    - Trigger: Le client HTTP n'envoie pas de token, ou le JWT a expiré.
// @Description    - Execution stage: Middleware global d'authentification.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeUnauthorized`
// @Description
// @Description  🟠 **403 Forbidden:**
// @Description
// @Description  - **[numan_error.CodeForbidden] Privilèges insuffisants:**
// @Description    - Trigger: L'utilisateur authentifié ne possède pas le grade Administrateur.
// @Description    - Execution stage: Contrôle d'accès Admin (`AdminGuard` / `ensureAdminPrivilege`).
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeForbidden`
// @Description
// @Description  ⚫ **500 Internal Server Error:**
// @Description
// @Description  - **[numan_error.CodeInternalError] Erreur de service ou de cache inattendue:**
// @Description    - Trigger: Panne Redis L1 ou échec du bus Write-Behind.
// @Description    - Execution stage: Exécution du service métier `map_service.DeletePOIsService`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeInternalError`
// @Tags         admin,map
// @Accept       json
// @Produce      json
// @Param        Authorization header string                     true "Bearer <votre_jwt>"
// @Param        X-Signature   header string                     true "Signature HMAC de la requête"
// @Param        X-Timestamp   header string                     true "Timestamp Unix de la requête"
// @Param        input         body   map_models.DeletePOIInput  true "Liste des identifiants de POIs à supprimer"
// @Success      200  {object}  map_models.DeletePOIOutput
// @Failure      400  {object}  numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401  {object}  numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403  {object}  numan_error.PublicErrorResponse "Forbidden"
// @Failure      500  {object}  numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /admin/map/poi/delete [delete]
func DeletePOIHandler(c *gin.Context) {
	adminID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	if errAdmin := ensureAdminPrivilege(c); errAdmin != nil {
		numan_error.RespondWithError(c, errAdmin)
		return
	}

	var input map_models.DeletePOIInput
	if err := jsoncodec.BindJSON(c, &input); err != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide ou liste d'identifiants manquante.", err))
		return
	}

	out, errSvc := map_service.DeletePOIsService(c.Request.Context(), adminID, input)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusOK, out)
}
