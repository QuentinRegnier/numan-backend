package notification_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/notification_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
)

// ############################################################################
// # UTILITAIRES : HYDRATATION ET ASSEMBLAGE DES VUES (DTO)
// ############################################################################

// hydrateNotificationView assemble l'output final de la notification en récupérant
// le pseudo et l'avatar signé cryptographiquement de l'acteur (Actor) via le Speed Cache L1.
func hydrateNotificationView(ctx context.Context, callerID int64, notificationPayload notification_models.NotificationPayload) notification_models.NotificationView {

	hydratedView := notification_models.NotificationView{
		ID:        notificationPayload.ID,
		Type:      notificationPayload.Type,
		TargetID:  notificationPayload.TargetID,
		IsRead:    notificationPayload.IsRead,
		CreatedAt: notificationPayload.CreatedAt,
		ActorID:   notificationPayload.ActorID,
	}

	// ── ÉTAPE 1 : LECTURE DE L'EMPREINTE LITE EN RAM L1 (O(1)) ──────────────

	if actorUserLite, errLite := cache_service.GetUserLite(ctx, notificationPayload.ActorID); errLite != nil {
		numan_log.Warn(ctx).Err(errLite).Entity("notification", notificationPayload.ID).Int64("actor_id", notificationPayload.ActorID).Action(numan_log.ActionHydrate).Msg("Échec de lecture du profil acteur pour l'hydratation de notification")
	} else {
		hydratedView.ActorUsername = actorUserLite.Username

		// ── ÉTAPE 2 : SIGNATURE HMAC DE L'AVATAR (DOMAINE MÉDIA) ────────────

		if actorUserLite.ProfilePictureID > 0 {
			// contextID = 0 (L'avatar n'est attaché ni à un Post ni à une Conversation)
			if generatedAvatarView, errMedia := media_service.GenerateMediaViewCascade(ctx, actorUserLite.ProfilePictureID, actorUserLite.ID, 0, callerID); errMedia != nil {
				numan_log.Warn(ctx).Err(errMedia).Entity("notification", notificationPayload.ID).Int64("actor_id", actorUserLite.ID).Int64("media_id", actorUserLite.ProfilePictureID).Action(numan_log.ActionHydrate).Msg("Échec de génération de l'avatar acteur pour l'hydratation de notification")
			} else {
				hydratedView.ActorAvatar = generatedAvatarView
			}
		}
	}

	return hydratedView
}
