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

// UpdatePOIHandler godoc
// @Summary      Mettre à jour un ou plusieurs Points d'Intérêt (Admin)
// @Description  Permet exclusivement à un Administrateur de modifier un ou plusieurs Points d'Intérêt existants. Met à jour de manière synchrone l'Object Cache Redis L1 (`POIs`) ainsi que la position dans l'index spatial Redis GEO (`POIsGeo`), puis ordonnance la mise à jour asynchrone vers PostgreSQL L3 (`TargetPostgres`).
// @Description
// @Description  **Authentication & Authorization:**
// @Description  - Authentication requirements: Route sécurisée Admin nécessitant un JWT valide, une signature HMAC valide et l'accès réseau WireGuard.
// @Description  - Required permissions or roles: Grade Administrateur (`UserGradeAdmin = 4`).
// @Description
// @Description  **Execution Workflow:**
// @Description  1. **Validation Synchrone & Contrôle d'Accès :**
// @Description     - Extraction de l'ID administrateur (`pkg.GetUserIDFromContext`) et vérification du privilège Admin (`ensureAdminPrivilege`).
// @Description     - Binding JSON GIN et validation du payload de patch (`UpdatePOIInput.Validate`).
// @Description  2. **Chargement de l'État Actuel (L1 -> L3) :**
// @Description     - Récupération en lot depuis l'Object Cache L1 (`MGET`) et réhydratation sélective depuis PostgreSQL L3 (`FuncGetPOIsByIDs`) pour les cache misses.
// @Description  3. **Application des Modifications & Validation :**
// @Description     - Fusion des champs modifiés sur chaque `POIPayload` existant et revalidation métier complète.
// @Description  4. **Écriture Synchrone L1 & Write-Behind :**
// @Description     - Mise à jour groupée dans `POIs` (`SetManyRaw`) et `POIsGeo` (`GEOADD`), puis envoi en un seul pipeline (`redis.EnqueueDBBatch`) vers PostgreSQL L3.
// @Description
// @Description  **Error Responses & Reproduction Conditions:**
// @Description
// @Description  🔴 **400 Bad Request:**
// @Description
// @Description  - **[numan_error.CodeInvalidPayload] Requête mal formatée ou paramètres invalides:**
// @Description    - Trigger: JSON invalide, `id <= 0`, `description` > 500 caractères ou coordonnées WGS84 invalides.
// @Description    - Execution stage: Validation GIN / `UpdatePOIInput.Validate` / `POIPayload.Validate`.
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
// @Description  🟤 **404 Not Found:**
// @Description
// @Description  - **[numan_error.CodeNotFound] Ressource introuvable:**
// @Description    - Trigger: L'un des POIs ciblés n'existe pas ou a été soft-deleted.
// @Description    - Execution stage: Vérification d'existence dans `map_service.UpdatePOIsService`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeNotFound`
// @Description
// @Description  ⚫ **500 Internal Server Error:**
// @Description
// @Description  - **[numan_error.CodeInternalError] Erreur de service ou de cache inattendue:**
// @Description    - Trigger: Panne Redis L1 ou échec du bus Write-Behind.
// @Description    - Execution stage: Exécution du service métier `map_service.UpdatePOIsService`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeInternalError`
// @Tags         admin,map
// @Accept       json
// @Produce      json
// @Param        Authorization header string                     true "Bearer <votre_jwt>"
// @Param        X-Signature   header string                     true "Signature HMAC de la requête"
// @Param        X-Timestamp   header string                     true "Timestamp Unix de la requête"
// @Param        input         body   map_models.UpdatePOIInput  true "Modifications à appliquer sur le(s) POI(s)"
// @Success      200  {object}  map_models.UpdatePOIOutput
// @Failure      400  {object}  numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401  {object}  numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403  {object}  numan_error.PublicErrorResponse "Forbidden"
// @Failure      404  {object}  numan_error.PublicErrorResponse "Not Found"
// @Failure      500  {object}  numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /admin/map/poi/update [put]
func UpdatePOIHandler(c *gin.Context) {
	adminID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	if errAdmin := ensureAdminPrivilege(c); errAdmin != nil {
		numan_error.RespondWithError(c, errAdmin)
		return
	}

	var input map_models.UpdatePOIInput
	if err := jsoncodec.BindJSON(c, &input); err != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide ou paramètres manquants.", err))
		return
	}

	out, errSvc := map_service.UpdatePOIsService(c.Request.Context(), adminID, input)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusOK, out)
}
