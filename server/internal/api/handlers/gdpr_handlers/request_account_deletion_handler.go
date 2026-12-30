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

// RequestAccountDeletionHandler godoc
// @Summary      Demander la suppression définitive de son compte (RGPD Art. 17)
// @Description  Initie la procédure de suppression définitive du compte de l'utilisateur authentifié (RGPD Art. 17 / LCEN Décret n° 2021-1362) via `DELETE /users/me` ou `POST /users/me/delete-request`.
// @Description
// @Description  **Authentication & Authorization:**
// @Description  - Authentication requirements: Route sécurisée nécessitant un token JWT valide, une signature HMAC (`X-Signature`, `X-Timestamp`) et soumise au `RateLimiter` global.
// @Description  - Required permissions or roles: Utilisateur authentifié agissant exclusivement sur son propre compte. L'identifiant utilisateur est extrait uniquement du contexte JWT via `pkg.GetUserIDFromContext` (aucun `user_id` n'est accepté dans l'URL ou le body JSON).
// @Description
// @Description  **Execution Workflow:**
// @Description  1. **Extraction et validation des entrées :**
// @Description     - Extraction de l'identité de l'appelant via `pkg.GetUserIDFromContext`.
// @Description     - Binding JSON vers `gdpr_models.DeleteAccountRequestInput` et validation métier (`input.Validate()` : présence d'une preuve de ré-authentification `password_hash` ou `two_factor_code`, `acknowledge_dm_retention == true`, longueur de `reason <= 500`).
// @Description  2. **Chargement L3 et ré-authentification forte :**
// @Description     - Chargement de la source de vérité utilisateur en PostgreSQL (`postgres.FuncLoadUser`).
// @Description     - Vérification de `password_hash` ou vérification cryptographique du `two_factor_code` via `two_factor_service.VerifyUserTwoFactorCode` (TOTP RFC 6238 avec anti-rejeu 90s ou OTP email L1).
// @Description  3. **Création de la demande d'effacement RGPD :**
// @Description     - Calcul de l'empreinte déterministe HMAC-SHA256 de l'email (`compliance_service.LoadVaultCryptoFromEnv`) afin de ne stocker aucun email en clair dans `compliance.erasure_requests`.
// @Description     - Calcul de la fenêtre de grâce dynamique (`variables.AccountDeletionGracePeriod` : état `GRACE_PERIOD` si > 0, `REQUESTED` immédiat si 0s) et insertion atomique (`postgres.FuncCreateErasureRequest`).
// @Description  4. **Isolement immédiat, journalisation LCEN et notification :**
// @Description     - Désactivation immédiate du compte (`postgres.FuncSetUserDeactivated`), révocation de toutes les sessions L3 (`postgres.FuncDeleteAllUserSessionsPG`) et purge complète L1 en batch `UNLINK`/`Pipeline` + kick WebSocket (`cache_service.PurgeAllUserDataFromL1`) exécutées en parallèle.
// @Description     - Enregistrement asynchrone de l'événement technique LCEN (`LCENActionAccountClose`) et envoi de l'e-mail de confirmation RGPD (`gdpr_deletion_requested`).
// @Description     - Renvoi HTTP 200 OK avec `gdpr_models.DeleteAccountRequestOutput`.
// @Description
// @Description  **Error Responses & Reproduction Conditions:**
// @Description
// @Description  🔴 **400 Bad Request:**
// @Description
// @Description  - **[numan_error.CodeInvalidPayload] Requête mal formatée ou validation échouée:**
// @Description    - Trigger: JSON invalide, absence simultanée de `password_hash` et `two_factor_code`, `acknowledge_dm_retention` à `false`, ou `reason` dépassant 500 caractères.
// @Description    - Execution stage: Binding GIN du handler et `DeleteAccountRequestInput.Validate()`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeInvalidPayload`
// @Description
// @Description  🟡 **401 Unauthorized:**
// @Description
// @Description  - **[numan_error.CodeUnauthorized] Authentification manquante ou ré-authentification refusée:**
// @Description    - Trigger: Contexte JWT absent/invalide, `password_hash` incorrect, ou `two_factor_code` fourni alors que la 2FA n'est pas activée sur le compte.
// @Description    - Execution stage: `pkg.GetUserIDFromContext` ou contrôle de ré-authentification dans `RequestAccountDeletionService`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeUnauthorized`
// @Description
// @Description  - **[numan_error.CodeTwoFactorInvalid] Code 2FA invalide, expiré ou déjà consommé:**
// @Description    - Trigger: Code TOTP invalide/rejoué ou code OTP email L1 invalide/expiré. Aucune demande d'effacement n'est créée, le compte reste actif et les sessions ne sont pas révoquées.
// @Description    - Execution stage: `two_factor_service.VerifyUserTwoFactorCode`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeTwoFactorInvalid`
// @Description
//
// @Description  🟤 **404 Not Found:**
// @Description
// @Description  - **[numan_error.CodeNotFound] Utilisateur introuvable:**
// @Description    - Trigger: Aucun enregistrement correspondant à l'identifiant du JWT dans `auth.users`.
// @Description    - Execution stage: `postgres.FuncLoadUser` dans `RequestAccountDeletionService`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeNotFound`
// @Description
// @Description  🟣 **409 Conflict:**
// @Description
// @Description  - **[numan_error.CodeErasureAlreadyPending] Demande d'effacement déjà en cours:**
// @Description    - Trigger: Une demande de suppression active existe déjà pour cet utilisateur (contrainte unique sur `compliance.erasure_requests`).
// @Description    - Execution stage: `postgres.FuncCreateErasureRequest`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeErasureAlreadyPending`
// @Description
// @Description  ⚫ **500 Internal Server Error:**
// @Description
// @Description  - **[numan_error.CodeInternalError] / [numan_error.CodeVaultCryptoError] Erreur d'infrastructure inattendue:**
// @Description    - Trigger: Échec critique de chargement de la clé cryptographique du coffre LCEN ou indisponibilité PostgreSQL lors de la création de la demande.
// @Description    - Execution stage: Exécution profonde du service métier `RequestAccountDeletionService`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeInternalError`
// @Tags         gdpr
// @Accept       json
// @Produce      json
// @Param        Authorization header string                                 true "Bearer <votre_jwt>"
// @Param        X-Signature   header string                                 true "Signature HMAC de la requête"
// @Param        X-Timestamp   header string                                 true "Timestamp Unix de la requête"
// @Param        input         body   gdpr_models.DeleteAccountRequestInput  true "Paramètres de demande de suppression"
// @Success      200  {object}  gdpr_models.DeleteAccountRequestOutput
// @Failure      400  {object}  numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401  {object}  numan_error.PublicErrorResponse "Unauthorized / Invalid 2FA Code"
// @Failure      404  {object}  numan_error.PublicErrorResponse "User Not Found"
// @Failure      409  {object}  numan_error.PublicErrorResponse "Erasure Already Pending"
// @Failure      500  {object}  numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /users/me [delete]
// @Router       /users/me/delete-request [post]
func RequestAccountDeletionHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	var input gdpr_models.DeleteAccountRequestInput
	if errBind := jsoncodec.BindJSON(c, &input); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide ou champs de suppression manquants.", errBind))
		return
	}

	out, errSvc := gdpr_service.RequestAccountDeletionService(c.Request.Context(), callerID, input)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusOK, out)
}
