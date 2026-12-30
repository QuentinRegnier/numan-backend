package sync_handlers

import (
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/sync_service"
	"github.com/gin-gonic/gin"
)

// SyncInteractionsDeltaHandler retourne une plage contiguë d'événements d'interactions (Redis -> Mongo -> PG).
func SyncInteractionsDeltaHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	var input sync_models.InteractionDeltaInput
	if err := bindJSONFast(c, &input); err != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide.", err))
		return
	}
	out, err := sync_service.SyncInteractionsDelta(c.Request.Context(), callerID, input)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	writeJSONFast(c, http.StatusOK, out)
}

// AckInteractionsSyncHandler enregistre la dernière révision appliquée durablement par un appareil.
func AckInteractionsSyncHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	var input sync_models.InteractionAckInput
	if err := bindJSONFast(c, &input); err != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide.", err))
		return
	}
	out, err := sync_service.AckInteractionsSync(c.Request.Context(), callerID, input)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	writeJSONFast(c, http.StatusOK, out)
}

// RequestInteractionSnapshotHandler déclenche un snapshot cohérent (direct A ou asynchrone C).
func RequestInteractionSnapshotHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	var input sync_models.InteractionSnapshotRequestInput
	_ = bindJSONFast(c, &input)
	out, err := sync_service.RequestInteractionSnapshot(c.Request.Context(), callerID, input)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	writeJSONFast(c, http.StatusOK, out)
}

// GetInteractionSnapshotStatusHandler retourne l'avancement d'un snapshot.
func GetInteractionSnapshotStatusHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	var input sync_models.InteractionSnapshotStatusInput
	if err := bindJSONFast(c, &input); err != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide.", err))
		return
	}
	out, err := sync_service.GetInteractionSnapshotStatus(c.Request.Context(), callerID, input.SnapshotID)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	writeJSONFast(c, http.StatusOK, out)
}

// DownloadInteractionSnapshotHandler télécharge une page d'un snapshot prêt.
func DownloadInteractionSnapshotHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	var input sync_models.InteractionSnapshotDownloadInput
	if err := bindJSONFast(c, &input); err != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide.", err))
		return
	}
	out, err := sync_service.DownloadInteractionSnapshotPage(c.Request.Context(), callerID, input)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	writeJSONFast(c, http.StatusOK, out)
}

// RegisterInteractionDeviceHandler initialise le curseur de synchronisation d'un appareil.
func RegisterInteractionDeviceHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	var input sync_models.InteractionDeviceInput
	if err := bindJSONFast(c, &input); err != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide.", err))
		return
	}
	out, err := sync_service.RegisterInteractionDevice(c.Request.Context(), callerID, input)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	writeJSONFast(c, http.StatusOK, out)
}

// InvalidateInteractionDeviceHandler invalide le curseur d'un appareil (force un snapshot).
func InvalidateInteractionDeviceHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	var input sync_models.InteractionDeviceInput
	if err := bindJSONFast(c, &input); err != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format JSON invalide.", err))
		return
	}
	if err := sync_service.InvalidateInteractionDevice(c.Request.Context(), callerID, input); err != nil {
		numan_error.RespondWithError(c, err)
		return
	}
	writeJSONFast(c, http.StatusOK, gin.H{"success": true, "device_id": input.DeviceID, "invalidated": true})
}
