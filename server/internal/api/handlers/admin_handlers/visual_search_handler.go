package admin_handlers

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/jsoncodec"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/vision_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/vision_service"
	"github.com/gin-gonic/gin"
)

// StartVisualSearchHandler godoc
// @Summary      Lancer une recherche de filiation visuelle administrateur (SHA-256 + PDQ + ORB + RANSAC)
// @Description  Crée une session de recherche visuelle persistée (`search_id`), recherche les copies exactes et dérivés (incluant médias soft-deleted -1, rejetés -2 et en quarantaine 2), classe les résultats en 3 niveaux (`strong_match`, `probable_match`, `review_required`) et journalise l'accès dans `compliance.vault_access_audit`.
// @Tags         admin
// @Accept       json
// @Produce      json
// @Param        Authorization header string                              true "Bearer <votre_jwt>"
// @Param        X-Signature   header string                              true "Signature HMAC de la requête"
// @Param        X-Timestamp   header string                              true "Timestamp Unix de la requête"
// @Param        input         body   vision_models.StartVisualSearchInput true "Source et paramètres de recherche visuelle"
// @Success      200  {object}  vision_models.VisualSearchOutput
// @Failure      400  {object}  numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401  {object}  numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403  {object}  numan_error.PublicErrorResponse "Forbidden"
// @Failure      404  {object}  numan_error.PublicErrorResponse "Source Not Found"
// @Failure      500  {object}  numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /admin/media/visual-search [post]
func StartVisualSearchHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	var input vision_models.StartVisualSearchInput
	if errBind := jsoncodec.BindJSON(c, &input); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide pour la recherche visuelle.", errBind))
		return
	}

	out, errSvc := vision_service.StartVisualSearchService(c.Request.Context(), callerID, input)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}
	jsoncodec.WriteJSON(c, http.StatusOK, out)
}

// ExpandVisualSearchHandler godoc
// @Summary      Élargir une session de recherche visuelle existante (100 -> 500 -> 1000+)
// @Description  Réutilise les empreintes source déjà calculées de la session `search_id` pour élargir la recherche avec filtres (`exact`, `perceptual`, `local`, `geometric_strong`, `review_required`) et vérification géométrique RANSAC renforcée.
// @Tags         admin
// @Accept       json
// @Produce      json
// @Param        Authorization header string                               true "Bearer <votre_jwt>"
// @Param        X-Signature   header string                               true "Signature HMAC de la requête"
// @Param        X-Timestamp   header string                               true "Timestamp Unix de la requête"
// @Param        search_id     path   int                                  true "Identifiant de session de recherche visuelle"
// @Param        input         body   vision_models.ExpandVisualSearchInput true "Paramètres d'élargissement et filtres"
// @Success      200  {object}  vision_models.VisualSearchOutput
// @Failure      400  {object}  numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401  {object}  numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403  {object}  numan_error.PublicErrorResponse "Forbidden"
// @Failure      404  {object}  numan_error.PublicErrorResponse "Session Not Found"
// @Failure      500  {object}  numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /admin/media/visual-search/{search_id}/expand [post]
func ExpandVisualSearchHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	searchID, errID := strconv.ParseInt(strings.TrimSpace(c.Param("search_id")), 10, 64)
	if errID != nil || searchID <= 0 {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Identifiant search_id invalide.", errID))
		return
	}

	var input vision_models.ExpandVisualSearchInput
	if errBind := jsoncodec.BindJSON(c, &input); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide pour l'élargissement de recherche.", errBind))
		return
	}

	out, errSvc := vision_service.ExpandVisualSearchService(c.Request.Context(), callerID, searchID, input)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}
	jsoncodec.WriteJSON(c, http.StatusOK, out)
}

// BulkModerateVisualMatchesHandler godoc
// @Summary      Appliquer une décision de modération groupée sur des correspondances visuelles vérifiées
// @Description  Applique une action humaine par lot (`quarantine`, `reject`, `soft_delete` — jamais de suppression physique automatique), évince le cache L1 et journalise obligatoirement la décision dans `compliance.vault_access_audit`.
// @Tags         admin
// @Accept       json
// @Produce      json
// @Param        Authorization header string                                      true "Bearer <votre_jwt>"
// @Param        X-Signature   header string                                      true "Signature HMAC de la requête"
// @Param        X-Timestamp   header string                                      true "Timestamp Unix de la requête"
// @Param        search_id     path   int                                         true "Identifiant de session de recherche visuelle"
// @Param        input         body   vision_models.BulkModerateVisualMatchesInput true "Sélection des médias et décision de modération"
// @Success      200  {object}  vision_models.BulkModerateVisualMatchesOutput
// @Failure      400  {object}  numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401  {object}  numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403  {object}  numan_error.PublicErrorResponse "Forbidden"
// @Failure      404  {object}  numan_error.PublicErrorResponse "Session Not Found"
// @Failure      500  {object}  numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /admin/media/visual-search/{search_id}/moderate [post]
func BulkModerateVisualMatchesHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	searchID, errID := strconv.ParseInt(strings.TrimSpace(c.Param("search_id")), 10, 64)
	if errID != nil || searchID <= 0 {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Identifiant search_id invalide.", errID))
		return
	}

	var input vision_models.BulkModerateVisualMatchesInput
	if errBind := jsoncodec.BindJSON(c, &input); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide pour la modération groupée.", errBind))
		return
	}

	out, errSvc := vision_service.BulkModerateVisualMatchesService(c.Request.Context(), callerID, searchID, input)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}
	jsoncodec.WriteJSON(c, http.StatusOK, out)
}

// PreserveVisualMatchesHandler godoc
// @Summary      Sceller des correspondances visuelles dans le Legal Vault (réquisitions judiciaires LCEN / DSA / PHAROS)
// @Description  Étape (3) strictement séparée de la découverte et de la modération : copie les binaires sélectionnés dans `minio-legal-vault`, crée un gel judiciaire explicite (`moderation.legal_holds`), associe les journaux LCEN et journalise dans `compliance.vault_access_audit`.
// @Tags         admin
// @Accept       json
// @Produce      json
// @Param        Authorization header string                                  true "Bearer <votre_jwt>"
// @Param        X-Signature   header string                                  true "Signature HMAC de la requête"
// @Param        X-Timestamp   header string                                  true "Timestamp Unix de la requête"
// @Param        search_id     path   int                                     true "Identifiant de session de recherche visuelle"
// @Param        input         body   vision_models.PreserveVisualMatchesInput true "Médias sélectionnés et référence judiciaire"
// @Success      200  {object}  vision_models.PreserveVisualMatchesOutput
// @Failure      400  {object}  numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401  {object}  numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403  {object}  numan_error.PublicErrorResponse "Forbidden"
// @Failure      404  {object}  numan_error.PublicErrorResponse "Not Found"
// @Failure      500  {object}  numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /admin/media/visual-search/{search_id}/preserve [post]
func PreserveVisualMatchesHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	searchID, errID := strconv.ParseInt(strings.TrimSpace(c.Param("search_id")), 10, 64)
	if errID != nil || searchID <= 0 {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Identifiant search_id invalide.", errID))
		return
	}

	var input vision_models.PreserveVisualMatchesInput
	if errBind := jsoncodec.BindJSON(c, &input); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide pour la conservation judiciaire.", errBind))
		return
	}

	out, errSvc := vision_service.PreserveVisualMatchesInLegalVaultService(c.Request.Context(), callerID, searchID, input)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}
	jsoncodec.WriteJSON(c, http.StatusOK, out)
}
