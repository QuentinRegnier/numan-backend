package gdpr_handlers

import (
	"errors"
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
// @Description  Valide la ré-authentification (mot de passe ou 2FA) et la confirmation de transparence DM/LCEN, crée une demande d'effacement avec période de grâce dynamique (`variables.AccountDeletionGracePeriod`), révoque immédiatement toutes les sessions (L1 + L3 + WebSocket), désactive le compte et envoie l'e-mail de confirmation RGPD.
// @Tags         gdpr
// @Accept       json
// @Produce      json
// @Param        Authorization header string                                 true "Bearer <votre_jwt>"
// @Param        X-Signature   header string                                 true "Signature HMAC de la requête"
// @Param        X-Timestamp   header string                                 true "Timestamp Unix de la requête"
// @Param        input         body   gdpr_models.DeleteAccountRequestInput  true "Paramètres de demande de suppression"
// @Success      200  {object}  gdpr_models.DeleteAccountRequestOutput
// @Failure      400  {object}  numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401  {object}  numan_error.PublicErrorResponse "Unauthorized"
// @Failure      404  {object}  numan_error.PublicErrorResponse "User Not Found"
// @Failure      409  {object}  numan_error.PublicErrorResponse "Erasure Already Pending"
// @Failure      500  {object}  numan_error.PublicErrorResponse "Internal Server Error"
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
		if errBind := c.ShouldBindJSON(&input); errBind != nil && !errors.Is(errBind, io.EOF) {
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
