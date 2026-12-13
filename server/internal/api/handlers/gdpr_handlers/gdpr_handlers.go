package gdpr_handlers

import (
	"io"
	"net/http"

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
// @Description     - Désactivation immédiate du compte (`postgres.FuncSetUserDeactivated`), révocation de toutes les sessions L3 (`postgres.FuncDeleteAllUserSessionsPG`) et purge complète L1 + kick WebSocket (`cache_service.PurgeAllUserDataFromL1`).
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
// @Description  🟠 **401 Unauthorized:**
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
// @Description  🟡 **404 Not Found:**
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
// @Description  - **[numan_error.CodeInternalError] / [numan_error.CodeCacheError] Erreur d'infrastructure inattendue:**
// @Description    - Trigger: Échec critique de chargement de la clé cryptographique du coffre LCEN, indisponibilité PostgreSQL ou erreur Redis L1 lors du contrôle anti-rejeu TOTP.
// @Description    - Execution stage: Exécution du service métier `RequestAccountDeletionService`.
// @Description    - Response: `numan_error.PublicErrorResponse`.
// @Description    - Error code: `numan_error.CodeInternalError` / `numan_error.CodeCacheError`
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
	if errBind := c.ShouldBindJSON(&input); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide ou champs de suppression manquants.", errBind))
		return
	}

	out, errSvc := gdpr_service.RequestAccountDeletionService(c.Request.Context(), callerID, input)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	c.JSON(http.StatusOK, out)
}

// CancelAccountDeletionHandler godoc
// @Summary      Annuler une demande de suppression pendant la période de grâce
// @Description  Annule la demande d'effacement tant que l'état est `GRACE_PERIOD` et `now < grace_until_ms`, réactive le compte et envoie l'e-mail de confirmation d'annulation.
// @Tags         gdpr
// @Accept       json
// @Produce      json
// @Param        Authorization header string                          true  "Bearer <votre_jwt>"
// @Param        X-Signature   header string                          true  "Signature HMAC de la requête"
// @Param        X-Timestamp   header string                          true  "Timestamp Unix de la requête"
// @Param        input         body   gdpr_models.CancelDeletionInput false "Motif optionnel d'annulation"
// @Success      200  {object}  gdpr_models.CancelDeletionOutput
// @Failure      400  {object}  numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401  {object}  numan_error.PublicErrorResponse "Unauthorized"
// @Failure      409  {object}  numan_error.PublicErrorResponse "Erasure Not Cancelable"
// @Failure      500  {object}  numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /users/me/cancel-deletion [post]
func CancelAccountDeletionHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	var input gdpr_models.CancelDeletionInput
	if c.Request.Body != nil {
		if errBind := c.ShouldBindJSON(&input); errBind != nil && !numan_error.Is(errBind, io.EOF) {
			numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide pour l'annulation.", errBind))
			return
		}
	}

	out, errSvc := gdpr_service.CancelAccountDeletionService(c.Request.Context(), callerID, input)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	c.JSON(http.StatusOK, out)
}

// GetDeletionStatusHandler godoc
// @Summary      Consulter le statut de sa demande de suppression RGPD
// @Description  Retourne l'état courant de la dernière demande de suppression du compte authentifié et la date prévue de purge définitive (zéro paramètre client).
// @Tags         gdpr
// @Produce      json
// @Param        Authorization header string true "Bearer <votre_jwt>"
// @Param        X-Signature   header string true "Signature HMAC de la requête"
// @Param        X-Timestamp   header string true "Timestamp Unix de la requête"
// @Success      200  {object}  gdpr_models.DeletionStatusOutput
// @Failure      401  {object}  numan_error.PublicErrorResponse "Unauthorized"
// @Failure      500  {object}  numan_error.PublicErrorResponse "Internal Server Error"
// @Router       /users/me/deletion-status [get]
func GetDeletionStatusHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	out, errSvc := gdpr_service.GetDeletionStatusService(c.Request.Context(), callerID)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	c.JSON(http.StatusOK, out)
}

// AdminForceErasureHandler godoc
// @Summary      Déclencher un effacement immédiat RGPD Art. 17 (Admin Grade 4 + WireGuard)
// @Description  Crée une demande d'effacement immédiate (`grace_until_ms = now`, `GDPR_ART17_IMMEDIATE`), révoque toutes les sessions, désactive le compte et journalise obligatoirement l'opération dans `compliance.vault_access_audit`.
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
	if errBind := c.ShouldBindJSON(&input); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide ou paramètres d'effacement forcé manquants.", errBind))
		return
	}

	out, errSvc := gdpr_service.AdminForceErasureService(c.Request.Context(), callerID, input)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	c.JSON(http.StatusOK, out)
}

// AdminExportRequisitionHandler godoc
// @Summary      Exporter un dossier de réquisition judiciaire LCEN (Admin Grade 4 + WireGuard)
// @Description  Déchiffre à la volée (AES-256-GCM) `compliance.lcen_identity_vault`, agrège `compliance.lcen_activity_logs` et `moderation.legal_holds` actifs, avec journalisation CNIL obligatoire dans `compliance.vault_access_audit` (zéro PII dans les logs applicatifs).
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
	if errBind := c.ShouldBindJSON(&input); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide ou paramètres de réquisition judiciaire manquants.", errBind))
		return
	}

	out, errSvc := gdpr_service.AdminExportRequisitionService(c.Request.Context(), callerID, input)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	c.JSON(http.StatusOK, out)
}

// AdminReplayErasuresHandler godoc
// @Summary      Rejouer les effacements RGPD post-restauration de backup (Non-Résurrection, Admin Grade 4 + WireGuard)
// @Description  Liste les effacements `COMPLETED` depuis `since_ms`, détecte tout compte éventuellement ressuscité après une restauration de sauvegarde PostgreSQL, et relance immédiatement sa purge définitive (avec support `dry_run` et audit obligatoire).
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
	if errBind := c.ShouldBindJSON(&input); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide ou paramètres de rejeu post-backup manquants.", errBind))
		return
	}

	out, errSvc := gdpr_service.AdminReplayErasuresService(c.Request.Context(), callerID, input)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	c.JSON(http.StatusOK, out)
}

// AdminRedactMessageHandler godoc
// @Summary      Caviarder ou supprimer définitivement un message privé (DPO RGPD Art. 17, Admin Grade 4 + WireGuard)
// @Description  Outil DPO de caviardage ciblé (`REDACT_CONTENT` → "[Message supprimé — RGPD]") ou de suppression physique (`HARD_DELETE_MESSAGE` via `ActionHardDelete` L3/L2/L1), avec purge 2-phase S3 optionnelle des pièces jointes, diffusion WebSocket temps réel et audit obligatoire dans `compliance.vault_access_audit`.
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
	if errBind := c.ShouldBindJSON(&input); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide ou paramètres de caviardage manquants.", errBind))
		return
	}

	out, errSvc := gdpr_service.AdminRedactMessageService(c.Request.Context(), callerID, input)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	c.JSON(http.StatusOK, out)
}
