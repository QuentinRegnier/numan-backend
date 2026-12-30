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

// SetPOIReviewHandler godoc
// @Summary      Créer ou mettre à jour une note/avis sur un Point d'Intérêt (POI)
// @Description  Enregistre de façon unifiée une note (1 à 5) avec ou sans commentaire textuel pour un POI. Une note sans texte est stockée avec `content = ""`. Chaque utilisateur ne peut déposer qu'un seul avis/note par POI (Upsert). Les compteurs agrégés (`rating`, `comment_count`) sont mis à jour instantanément en RAM L1 et envoyés par lots en arrière-plan vers PostgreSQL L3.
// @Description
// @Description  **Authentication & Authorization:**
// @Description  - Authentication requirements: Route sécurisée nécessitant un token JWT valide et une signature HMAC valide.
// @Description  - Required permissions or roles: Tout utilisateur authentifié.
// @Description
// @Description  **Execution Workflow:**
// @Description  1. **Validation Synchrone :**
// @Description     - Extraction de l'ID de l'utilisateur requérant depuis le contexte (`pkg.GetUserIDFromContext`).
// @Description     - Binding JSON GIN et validation du payload (`poi_id > 0`, `rating` entre 1 et 5, `content` <= 1000 caractères).
// @Description  2. **Vérification d'Existence & Résolution d'Upsert :**
// @Description     - Récupération du POI parent (`L1 POIs -> L3 Postgres`) ; retourne 404 s'il est absent ou soft-deleted.
// @Description     - Recherche d'un avis existant pour le couple `(poi_id, user_id)` via l'index L1 (`POIReviewUserIndex`) ou L3.
// @Description  3. **Mise à Jour L1 & Recalcul des Compteurs :**
// @Description     - Écriture de l'avis dans l'Object Cache (`POIReviews`), mise à jour de l'index utilisateur et du ZSET textuel (`POIReviewsByPOI`) si `content != ""`.
// @Description     - Recalcul déterministe de la note moyenne et du compteur sur le `POIPayload` en Object Cache L1 (sans `GEOADD`).
// @Description  4. **Persistance Asynchrone Write-Behind & Réponse :**
// @Description     - Envoi groupé (`redis.EnqueueDBBatch`) de l'avis et du log de conformité LCEN vers PostgreSQL L3, et enregistrement du delta dans l'Interaction Worker.
// @Description     - Hydratation de la vue (`POIReviewView`) et renvoi en JSON.
// @Description
// @Description  **Error Responses & Reproduction Conditions:**
// @Description
// @Description  🔴 **400 Bad Request:**
// @Description
// @Description  - **[numan_error.CodeInvalidPayload] Requête mal formatée ou paramètres invalides:**
// @Description    - Trigger: JSON invalide, `poi_id <= 0`, `rating` hors `[1, 5]` ou commentaire trop long.
// @Description    - Execution stage: Validation GIN / `CreatePOIReviewInput.Validate`.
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
// @Description  🟤 **404 Not Found:**
// @Description
// @Description  - **[numan_error.CodeNotFound] Ressource introuvable:**
// @Description    - Trigger: Le Point d'Intérêt ciblé (`poi_id`) n'existe pas ou a été supprimé.
// @Description    - Execution stage: Résolution du POI parent (`getPOIWithFallback`).
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeNotFound`
// @Description
// @Description  ⚫ **500 Internal Server Error:**
// @Description
// @Description  - **[numan_error.CodeInternalError] Erreur de service ou de cache inattendue:**
// @Description    - Trigger: Panne Redis L1, erreur de sérialisation MsgPack ou échec du bus Write-Behind.
// @Description    - Execution stage: Exécution du service métier `map_service.CreatePOIReviewService`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeInternalError`
// @Tags         map
// @Accept       json
// @Produce      json
// @Param        Authorization header string                         true "Bearer <votre_jwt>"
// @Param        X-Signature   header string                         true "Signature HMAC de la requête"
// @Param        X-Timestamp   header string                         true "Timestamp Unix de la requête"
// @Param        input         body   map_models.CreatePOIReviewInput true "Identifiant du POI, note (1-5) et commentaire optionnel"
// @Success      200  {object}  map_models.CreatePOIReviewOutput
// @Failure      400  {object}  numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401  {object}  numan_error.PublicErrorResponse "Unauthorized"
// @Failure      404  {object}  numan_error.PublicErrorResponse "Not Found"
// @Failure      500  {object}  numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /map/poi/review/set [post]
func SetPOIReviewHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	var input map_models.CreatePOIReviewInput
	if err := jsoncodec.BindJSON(c, &input); err != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide ou champs obligatoires manquants (poi_id, rating 1-5).", err))
		return
	}

	out, errSvc := map_service.CreatePOIReviewService(c.Request.Context(), callerID, input)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusOK, out)
}

// GetPOIReviewsHandler godoc
// @Summary      Récupérer les avis textuels d'un Point d'Intérêt (POI)
// @Description  Retourne la liste paginée des avis contenant un commentaire textuel (`content != ""`) pour un POI donné. Les notes pures sans texte sont strictement ignorées à l'affichage.
// @Description
// @Description  **Authentication & Authorization:**
// @Description  - Authentication requirements: Route sécurisée nécessitant un token JWT valide et une signature HMAC valide.
// @Description  - Required permissions or roles: Tout utilisateur authentifié.
// @Description
// @Description  **Execution Workflow:**
// @Description  1. **Validation Synchrone :**
// @Description     - Extraction de l'ID de l'utilisateur requérant depuis le contexte (`pkg.GetUserIDFromContext`).
// @Description     - Binding JSON GIN et validation des paramètres (`poi_id > 0`, `limit`, `offset`).
// @Description  2. **Contrôle d'Existence du POI :**
// @Description     - Vérification de l'existence et de la visibilité du POI parent (`L1 -> L3`).
// @Description  3. **Lecture Paginée L1 ZSET -> Fallback L3 :**
// @Description     - Fast-path via le ZSET des avis textuels (`POIReviewsByPOI`) et hydratation par lot (`MGET` sur `POIReviews`) avec auto-guérison sélective L3.
// @Description     - Fallback paginé vers PostgreSQL L3 (`FuncGetPOIReviewsPaginated`) si le ZSET est vide ou au-delà du plafond.
// @Description  4. **Hydratation Groupée & Réponse :**
// @Description     - Résolution en lot des auteurs (`cache_service.GetUsersLiteBatch`) et de leurs avatars (`media_service.FormatMediaViewsCascade`) sans requêtes N+1.
// @Description
// @Description  **Error Responses & Reproduction Conditions:**
// @Description
// @Description  🔴 **400 Bad Request:**
// @Description
// @Description  - **[numan_error.CodeInvalidPayload] Requête mal formatée ou paramètres invalides:**
// @Description    - Trigger: JSON malformé, `poi_id <= 0` ou paramètres de pagination invalides.
// @Description    - Execution stage: Validation GIN / `GetPOIReviewsInput.Validate`.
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
// @Description  🟤 **404 Not Found:**
// @Description
// @Description  - **[numan_error.CodeNotFound] Ressource introuvable:**
// @Description    - Trigger: Le Point d'Intérêt ciblé (`poi_id`) n'existe pas ou a été supprimé.
// @Description    - Execution stage: Résolution du POI parent (`getPOIWithFallback`).
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeNotFound`
// @Description
// @Description  ⚫ **500 Internal Server Error:**
// @Description
// @Description  - **[numan_error.CodeInternalError] Erreur de service inattendue:**
// @Description    - Trigger: Panne simultanée de Redis L1 et PostgreSQL L3, ou timeout critique.
// @Description    - Execution stage: Exécution du service métier `map_service.GetPOIReviewsService`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeInternalError`
// @Tags         map
// @Accept       json
// @Produce      json
// @Param        Authorization header string                       true "Bearer <votre_jwt>"
// @Param        X-Signature   header string                       true "Signature HMAC de la requête"
// @Param        X-Timestamp   header string                       true "Timestamp Unix de la requête"
// @Param        input         body   map_models.GetPOIReviewsInput true "Identifiant du POI et paramètres de pagination (limit, offset)"
// @Success      200  {object}  map_models.GetPOIReviewsOutput
// @Failure      400  {object}  numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401  {object}  numan_error.PublicErrorResponse "Unauthorized"
// @Failure      404  {object}  numan_error.PublicErrorResponse "Not Found"
// @Failure      500  {object}  numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /map/poi/review/get [post]
func GetPOIReviewsHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	var input map_models.GetPOIReviewsInput
	if err := jsoncodec.BindJSON(c, &input); err != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide ou poi_id manquant.", err))
		return
	}

	out, errSvc := map_service.GetPOIReviewsService(c.Request.Context(), callerID, input)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusOK, out)
}

// DeletePOIReviewHandler godoc
// @Summary      Supprimer l'avis/note de l'utilisateur sur un Point d'Intérêt (POI)
// @Description  Supprime la note ou l'avis de l'utilisateur appelant sur le POI spécifié, purge le cache L1, recalcule la moyenne pondérée et le compteur en RAM, et programme la suppression asynchrone + décrémentation batchée vers PostgreSQL L3.
// @Description
// @Description  **Authentication & Authorization:**
// @Description  - Authentication requirements: Route sécurisée nécessitant un token JWT valide et une signature HMAC valide.
// @Description  - Required permissions or roles: Tout utilisateur authentifié (propriétaire de l'avis).
// @Description
// @Description  **Execution Workflow:**
// @Description  1. **Validation Synchrone :**
// @Description     - Extraction de l'ID de l'utilisateur requérant depuis le contexte (`pkg.GetUserIDFromContext`).
// @Description     - Binding JSON GIN et validation du payload (`poi_id > 0`).
// @Description  2. **Vérification d'Existence :**
// @Description     - Résolution du POI parent (`L1 -> L3`) et de l'avis unique de l'appelant (`findUserPOIReview`).
// @Description  3. **Purge L1 & Recalcul des Compteurs :**
// @Description     - Suppression synchrone de l'objet avis (`POIReviews`), de l'index utilisateur (`POIReviewUserIndex`) et du ZSET textuel (`POIReviewsByPOI`).
// @Description     - Recalcul déterministe de la note moyenne et du compteur sur le `POIPayload` en Object Cache L1 (sans `GEOADD`).
// @Description  4. **Persistance Asynchrone Write-Behind :**
// @Description     - Envoi groupé (`redis.EnqueueDBBatch`) du Soft Delete (`visibility = -1`) et du log de conformité LCEN vers PostgreSQL L3, et enregistrement du delta négatif dans l'Interaction Worker.
// @Description
// @Description  **Error Responses & Reproduction Conditions:**
// @Description
// @Description  🔴 **400 Bad Request:**
// @Description
// @Description  - **[numan_error.CodeInvalidPayload] Requête mal formatée ou paramètres invalides:**
// @Description    - Trigger: JSON malformé ou `poi_id <= 0`.
// @Description    - Execution stage: Validation GIN / `DeletePOIReviewInput.Validate`.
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
// @Description  🟤 **404 Not Found:**
// @Description
// @Description  - **[numan_error.CodeNotFound] Ressource introuvable:**
// @Description    - Trigger: Le Point d'Intérêt ciblé ou l'avis de l'utilisateur sur ce POI n'existe pas.
// @Description    - Execution stage: Résolution du POI parent ou de l'avis utilisateur (`findUserPOIReview`).
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeNotFound`
// @Description
// @Description  ⚫ **500 Internal Server Error:**
// @Description
// @Description  - **[numan_error.CodeInternalError] Erreur de service ou de cache inattendue:**
// @Description    - Trigger: Panne Redis L1 ou échec du bus Write-Behind.
// @Description    - Execution stage: Exécution du service métier `map_service.DeletePOIReviewService`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeInternalError`
// @Tags         map
// @Accept       json
// @Produce      json
// @Param        Authorization header string                         true "Bearer <votre_jwt>"
// @Param        X-Signature   header string                         true "Signature HMAC de la requête"
// @Param        X-Timestamp   header string                         true "Timestamp Unix de la requête"
// @Param        input         body   map_models.DeletePOIReviewInput true "Identifiant du POI"
// @Success      200  {object}  map_models.DeletePOIReviewOutput
// @Failure      400  {object}  numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401  {object}  numan_error.PublicErrorResponse "Unauthorized"
// @Failure      404  {object}  numan_error.PublicErrorResponse "Not Found"
// @Failure      500  {object}  numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /map/poi/review/delete [delete]
func DeletePOIReviewHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	var input map_models.DeletePOIReviewInput
	if err := jsoncodec.BindJSON(c, &input); err != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide ou poi_id manquant.", err))
		return
	}

	out, errSvc := map_service.DeletePOIReviewService(c.Request.Context(), callerID, input)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusOK, out)
}
