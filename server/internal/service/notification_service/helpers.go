package notification_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/notification_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
)

// ############################################################################
// # UTILITAIRES : HYDRATATION ET ASSEMBLAGE DES VUES (DTO)
// ############################################################################

// hydrateNotificationView assemble l'output final de la notification en récupérant
// le pseudo et l'avatar signé cryptographiquement de l'acteur (Actor) via la projection minimale UserIdentity.
func hydrateNotificationView(ctx context.Context, callerID int64, notificationPayload notification_models.NotificationPayload) notification_models.NotificationView {

	hydratedView := notification_models.NotificationView{
		ID:        notificationPayload.ID,
		Type:      notificationPayload.Type,
		TargetID:  notificationPayload.TargetID,
		IsRead:    notificationPayload.IsRead,
		CreatedAt: notificationPayload.CreatedAt,
		ActorID:   notificationPayload.ActorID,
	}

	// ── ÉTAPE 1 : LECTURE DE L'IDENTITÉ MINIMALE (ID, USERNAME, AVATAR) ────

	actorIDs := [1]int64{notificationPayload.ActorID}
	identities, found := cache_service.GetUsersIdentitySlice(ctx, actorIDs[:])
	if len(found) == 0 || !found[0] {
		numan_log.Warn(ctx).Entity("notification", notificationPayload.ID).TargetUserID(notificationPayload.ActorID).Action(numan_log.ActionHydrate).Msg("notification_actor_profile_load_failed")
	} else {
		actor := identities[0]
		hydratedView.ActorUsername = actor.Username

		// ── ÉTAPE 2 : SIGNATURE DE L'AVATAR (DOMAINE MÉDIA) ────────────────

		if actor.ProfilePictureID > 0 {
			// contextID = 0 (L'avatar n'est attaché ni à un Post ni à une Conversation)
			if generatedAvatarView, errMedia := media_service.GenerateMediaViewCascade(ctx, actor.ProfilePictureID, actor.ID, 0, callerID); errMedia != nil {
				numan_log.Warn(ctx).Err(errMedia).Entity("notification", notificationPayload.ID).TargetUserID(actor.ID).MediaID(actor.ProfilePictureID).Action(numan_log.ActionHydrate).Msg("notification_actor_avatar_generate_failed")
			} else {
				hydratedView.ActorAvatar = generatedAvatarView
			}
		}
	}

	return hydratedView
}

// hydrateNotificationViewsBatch hydrate un lot de notifications en 2 RTT maximum (Identités L1 + Avatars L1)
// avec déduplication des acteurs et conservation exacte de la sémantique de fallback et de logs.
func hydrateNotificationViewsBatch(ctx context.Context, callerID int64, payloads []notification_models.NotificationPayload) []notification_models.NotificationView {
	n := len(payloads)
	if n == 0 {
		return make([]notification_models.NotificationView, 0)
	}
	if n == 1 {
		return []notification_models.NotificationView{hydrateNotificationView(ctx, callerID, payloads[0])}
	}

	// 1. Déduplication des ActorIDs avec fast-path sans map pour <= 4 notifications.
	var uniqueActorIDs []int64
	var stackActorIdx [64]int
	var actorIndexByNotif []int
	if n <= len(stackActorIdx) {
		actorIndexByNotif = stackActorIdx[:n]
	} else {
		actorIndexByNotif = make([]int, n)
	}

	if n <= 4 {
		var stackActors [4]int64
		uniqueCount := 0
		for i, p := range payloads {
			idx := -1
			for j := 0; j < uniqueCount; j++ {
				if stackActors[j] == p.ActorID {
					idx = j
					break
				}
			}
			if idx < 0 {
				idx = uniqueCount
				stackActors[uniqueCount] = p.ActorID
				uniqueCount++
			}
			actorIndexByNotif[i] = idx
		}
		uniqueActorIDs = stackActors[:uniqueCount]
	} else {
		uniqueActorIDs = make([]int64, 0, n)
		actorIdxMap := make(map[int64]int, n)
		for i, p := range payloads {
			if idx, ok := actorIdxMap[p.ActorID]; ok {
				actorIndexByNotif[i] = idx
			} else {
				idx = len(uniqueActorIDs)
				actorIdxMap[p.ActorID] = idx
				uniqueActorIDs = append(uniqueActorIDs, p.ActorID)
				actorIndexByNotif[i] = idx
			}
		}
	}

	// 2. Chargement batch des identités minimales (ID, Username, ProfilePictureID) sans charger UserSettings.
	actors, actorsFound := cache_service.GetUsersIdentitySlice(ctx, uniqueActorIDs)

	// 3. Collecte des avatars uniques à résoudre/signer en 1 RTT.
	var stackAvatarIdx [64]int
	var avatarIdxByActor []int
	if len(uniqueActorIDs) <= len(stackAvatarIdx) {
		avatarIdxByActor = stackAvatarIdx[:len(uniqueActorIDs)]
	} else {
		avatarIdxByActor = make([]int, len(uniqueActorIDs))
	}
	avatarReqs := make([]media_service.AvatarMediaRequest, 0, len(uniqueActorIDs))
	for i, ok := range actorsFound {
		avatarIdxByActor[i] = -1
		if ok && actors[i].ProfilePictureID > 0 {
			avatarIdxByActor[i] = len(avatarReqs)
			avatarReqs = append(avatarReqs, media_service.AvatarMediaRequest{
				MediaID:  actors[i].ProfilePictureID,
				AuthorID: actors[i].ID,
			})
		}
	}

	var avatarViews []media_models.MediaView
	var avatarErrs []error
	if len(avatarReqs) > 0 {
		avatarViews, avatarErrs = media_service.GenerateAvatarViewsBatch(ctx, avatarReqs, callerID)
	}

	// 4. Assemblage final des DTOs.
	views := make([]notification_models.NotificationView, n)
	for i, p := range payloads {
		view := notification_models.NotificationView{
			ID:        p.ID,
			Type:      p.Type,
			TargetID:  p.TargetID,
			IsRead:    p.IsRead,
			CreatedAt: p.CreatedAt,
			ActorID:   p.ActorID,
		}
		aIdx := actorIndexByNotif[i]
		if !actorsFound[aIdx] {
			numan_log.Warn(ctx).Entity("notification", p.ID).TargetUserID(p.ActorID).Action(numan_log.ActionHydrate).Msg("notification_actor_profile_load_failed")
		} else {
			actor := actors[aIdx]
			view.ActorUsername = actor.Username
			if avIdx := avatarIdxByActor[aIdx]; avIdx >= 0 {
				if avatarErrs[avIdx] != nil {
					numan_log.Warn(ctx).Err(avatarErrs[avIdx]).Entity("notification", p.ID).TargetUserID(actor.ID).MediaID(actor.ProfilePictureID).Action(numan_log.ActionHydrate).Msg("notification_actor_avatar_generate_failed")
				} else {
					view.ActorAvatar = avatarViews[avIdx]
				}
			}
		}
		views[i] = view
	}

	return views
}
