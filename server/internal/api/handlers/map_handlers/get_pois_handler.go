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

// GetPOIsInBBoxHandler godoc
// @Summary      Récupérer les Points d'Intérêt (POIs) dans une Bounding Box géographique
// @Description  Exécute une recherche spatiale dans le cache Redis GEO L1 (`GEOSEARCH BYBOX`), hydrate les entités depuis l'Object Cache Redis L1 (`MGET`), déclenche une auto-guérison sélective depuis PostgreSQL L3 en cas de cache miss et résout les URLs signées des médias en lot.
// @Description
// @Description  **Authentication & Authorization:**
// @Description  - Authentication requirements: Route sécurisée nécessitant un token JWT valide et une signature HMAC valide.
// @Description  - Required permissions or roles: Tout utilisateur authentifié.
// @Description
// @Description  **Execution Workflow:**
// @Description  1. **Validation Synchrone :**
// @Description     - Extraction de l'ID de l'utilisateur requérant depuis le contexte Gin (`pkg.GetUserIDFromContext`).
// @Description     - Binding JSON GIN et validation géométrique stricte de la Bounding Box WGS84 (`sw_lat <= ne_lat`, `sw_lng <= ne_lng`).
// @Description  2. **Recherche Spatiale & Hydratation L1 :**
// @Description     - Requête spatiale L1 dans Redis GEO (`POIsGeo` via `GEOSEARCH BYBOX`).
// @Description     - Hydratation en lot depuis l'Object Cache Redis L1 (`POIs` via `MGET`).
// @Description  3. **Auto-Guérison Sélective L3 -> L1 :**
// @Description     - En cas de cache miss partiel ou de cold cache GEO, récupération depuis PostgreSQL L3 (`FuncGetPOIsByIDs` / `FuncGetPOIsInBBox`) et réhydratation de L1.
// @Description  4. **Filtrage, Tri & Résolution Groupée des Médias :**
// @Description     - Filtrage de visibilité, déduplication, bornage exact WGS84 et tri déterministe (note décroissante, ID croissant).
// @Description     - Résolution groupée des médias sans N+1 (`media_service.FormatMediaViewsCascade`) et assemblage de `GetPoisInBBoxOutput`.
// @Description
// @Description  **Error Responses & Reproduction Conditions:**
// @Description
// @Description  🔴 **400 Bad Request:**
// @Description
// @Description  - **[numan_error.CodeInvalidPayload] Requête mal formatée ou coordonnées invalides:**
// @Description    - Trigger: JSON malformé, coordonnées hors bornes WGS84 ou `sw_lat > ne_lat` / `sw_lng > ne_lng`.
// @Description    - Execution stage: Validation GIN / `GetPoisInBBoxInput.Validate`.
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
// @Description  ⚫ **500 Internal Server Error:**
// @Description
// @Description  - **[numan_error.CodeInternalError] Erreur de service ou de stockage inattendue:**
// @Description    - Trigger: Indisponibilité simultanée de Redis L1 et PostgreSQL L3, ou timeout critique.
// @Description    - Execution stage: Exécution du service métier `map_service.GetPOIsInBBoxService`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeInternalError`
// @Tags         map
// @Accept       json
// @Produce      json
// @Param        Authorization header string                        true "Bearer <votre_jwt>"
// @Param        X-Signature   header string                        true "Signature HMAC de la requête"
// @Param        X-Timestamp   header string                        true "Timestamp Unix de la requête"
// @Param        input         body   map_models.GetPoisInBBoxInput true "Coordonnées Sud-Ouest et Nord-Est de la Bounding Box"
// @Success      200  {object}  map_models.GetPoisInBBoxOutput
// @Failure      400  {object}  numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401  {object}  numan_error.PublicErrorResponse "Unauthorized"
// @Failure      500  {object}  numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /map/poi/get [post]
func GetPOIsInBBoxHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	var input map_models.GetPoisInBBoxInput
	if err := jsoncodec.BindJSON(c, &input); err != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide ou coordonnées manquantes.", err))
		return
	}

	out, errSvc := map_service.GetPOIsInBBoxService(c.Request.Context(), callerID, input)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusOK, out)
}
