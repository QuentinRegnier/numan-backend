package user_settings_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/cuckoo"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : MISE À JOUR DU PROFIL
// ############################################################################

// UpdateProfile modifie l'identité, vérifie l'unicité des champs sensibles,
// gère le remplacement de l'avatar et envoie les mutations au Write-Behind.
func UpdateProfile(ctx context.Context, userID int64, input user_settings_models.UpdateProfileInput) (user_settings_models.UpdateProfileOutput, error) {
	if userID <= 0 {
		return user_settings_models.UpdateProfileOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by UpdateProfileInput.Validate; propagate it without wrapping again.
		return user_settings_models.UpdateProfileOutput{}, err
	}

	// ── ÉTAPE 1 : RÉCUPÉRATION DU PROFIL ACTUEL (CASCADE L1 UsersAuth -> L2 -> L3) ──
	// Nécessaire pour préserver les champs critiques (Grade, Banni, etc.) non soumis au PUT.

	userPayload, errUser := cache_service.GetUserAuthCascade(ctx, userID)
	if errUser != nil {
		// Error already wrapped by GetUserAuthCascade; propagate it without wrapping again.
		return user_settings_models.UpdateProfileOutput{}, errUser
	}

	// Variables tampons pour mettre à jour le Cuckoo Filter si besoin
	var oldUsername, oldEmail, oldPhone string
	var newUsername, newEmail, newPhone string

	// ── ÉTAPE 2 : VÉRIFICATIONS D'UNICITÉ (CUCKOO -> L1 -> L2 -> L3) ────────

	if input.Username != userPayload.Username {
		if service.IsUnique(ctx, redis.EntityUser, "username", input.Username) == 0 {
			return user_settings_models.UpdateProfileOutput{}, numan_error.NewConflict(numan_error.CodeConflict, "Ce nom d'utilisateur est déjà pris.", nil)
		}
		oldUsername = userPayload.Username
		newUsername = input.Username
		userPayload.Username = input.Username
	}

	if input.Email != userPayload.Email {
		if service.IsUnique(ctx, redis.EntityUser, "email", input.Email) == 0 {
			return user_settings_models.UpdateProfileOutput{}, numan_error.NewConflict(numan_error.CodeConflict, "Cet email est déjà utilisé par un autre compte.", nil)
		}
		oldEmail = userPayload.Email
		newEmail = input.Email
		userPayload.Email = input.Email
		userPayload.EmailVerified = false // Nécessite une nouvelle vérification par email
	}

	if input.Phone != userPayload.Phone {
		if input.Phone != "" && service.IsUnique(ctx, redis.EntityUser, "phone", input.Phone) == 0 {
			return user_settings_models.UpdateProfileOutput{}, numan_error.NewConflict(numan_error.CodeConflict, "Ce numéro de téléphone est déjà associé à un autre compte.", nil)
		}
		oldPhone = userPayload.Phone
		newPhone = input.Phone
		userPayload.Phone = input.Phone
		userPayload.PhoneVerified = false // Nécessite une nouvelle vérification par SMS
	}

	// ── ÉTAPE 3 : REMPLACEMENT INTÉGRAL DES CHAMPS LIBRES ───────────────────

	userPayload.FirstName = pkg.CleanStr(input.FirstName)
	userPayload.LastName = pkg.CleanStr(input.LastName)
	userPayload.Bio = pkg.CleanStr(input.Bio)
	userPayload.Location = pkg.CleanStr(input.Location)
	userPayload.School = pkg.CleanStr(input.School)
	userPayload.Work = pkg.CleanStr(input.Work)

	// ── ÉTAPE 4 : GESTION DU MÉDIA DE PROFIL (AVATAR) ───────────────────────

	if input.ProfilePictureID != userPayload.ProfilePictureID {

		// A. Tuer l'ancien fantôme de MinIO/Base (S'il en avait un)
		if userPayload.ProfilePictureID > 0 {
			if errDeact := media_service.DeactivateMediaBatch(ctx, []int64{userPayload.ProfilePictureID}, userID); errDeact != nil {
				numan_log.Warn(ctx).Err(errDeact).MediaID(userPayload.ProfilePictureID).Msg("profile_old_avatar_deactivate_failed")
			}
		}

		// B. Activer la nouvelle image (Processus Out-Of-Band)
		if input.ProfilePictureID > 0 {
			if errAct := media_service.ActivateMediaBatch(ctx, []int64{input.ProfilePictureID}, userID); errAct != nil {
				// Error already wrapped by ActivateMediaBatch; propagate it without wrapping again.
				return user_settings_models.UpdateProfileOutput{}, errAct
			}
		}
		userPayload.ProfilePictureID = input.ProfilePictureID
	}

	userPayload.UpdatedAt = domain.NowMillis()

	if err := userPayload.Validate(); err != nil {
		// Error already wrapped by UserPayload.Validate; propagate it without wrapping again.
		return user_settings_models.UpdateProfileOutput{}, err
	}

	// ── ÉTAPE 5 : RAFRAÎCHISSEMENT IMMÉDIAT DU CACHE RAM (L1) ───────────────

	if errAuth := cache_service.SetUserAuthInCache(ctx, userPayload); errAuth != nil {
		numan_log.Warn(ctx).Err(errAuth).Dep(numan_log.DepRedis).Msg("profile_user_auth_cache_update_failed")
	}

	// Récupération asynchrone/rapide des settings pour construire l'objet Lite du profil public
	settingsPayload, errSettings := object_cache_service.GetUserSettingsCascade(ctx, userID)
	if errSettings != nil {
		numan_log.Warn(ctx).Err(errSettings).Msg("profile_settings_speed_cache_load_failed")
	}
	if errCache := cache_service.UpdateUserProfileInSpeedCache(ctx, userPayload, settingsPayload, newUsername != ""); errCache != nil {
		numan_log.Warn(ctx).Err(errCache).Dep(numan_log.DepRedis).Msg("profile_user_speed_cache_update_failed")
	}

	// ── ÉTAPE 6 : MISE À JOUR DU CUCKOO FILTER (Asynchrone) ─────────────────

	if newUsername != "" {
		cuckoo.BroadcastCuckooUpdate(cuckoo.ActionAdd, "username", newUsername)
		cuckoo.BroadcastCuckooUpdate(cuckoo.ActionDel, "username", oldUsername)
	}
	if newEmail != "" {
		cuckoo.BroadcastCuckooUpdate(cuckoo.ActionAdd, "email", newEmail)
		cuckoo.BroadcastCuckooUpdate(cuckoo.ActionDel, "email", oldEmail)
	}
	if newPhone != "" {
		cuckoo.BroadcastCuckooUpdate(cuckoo.ActionAdd, "phone", newPhone)
		cuckoo.BroadcastCuckooUpdate(cuckoo.ActionDel, "phone", oldPhone)
	}

	// ── ÉTAPE 7 : RÉVISION DE DOMAINE + NOTIFICATION TEMPS RÉEL (NL-11) ─────
	cache_service.BumpUserDomainRevision(ctx, userID, cache_service.DomainRevProfile, "user")

	if errBroadcast := realtime_service.DistributeToUser(ctx, variables.NotificationProfileUpdated, userPayload, userID); errBroadcast != nil {
		numan_log.Warn(ctx).Err(errBroadcast).Dep(numan_log.DepWebSocket).Msg("profile_update_ws_broadcast_failed")
	}

	// ── ÉTAPE 8 : PERSISTANCE ASYNCHRONE (Write-Behind) ─────────────────────

	lcenItem, lcenLabel, lcenOK := compliance_service.BuildLCENEnqueueItem(ctx, userPayload.ID, 0, compliance_models.LCENActionUpdate, compliance_models.LCENEntityUser, userPayload.ID)
	var batchBuf [2]redis.EnqueueItem
	batchBuf[0] = redis.EnqueueItem{
		ID:           userPayload.ID,
		PartitionKey: 0,
		Entity:       redis.EntityUser,
		Action:       redis.ActionUpdate,
		Data:         userPayload,
		Target:       redis.TargetAll,
	}
	batch := batchBuf[:1]
	if lcenOK {
		batchBuf[1] = lcenItem
		batch = batchBuf[:2]
	}
	errQueue := redis.EnqueueDBBatch(ctx, batch)
	if errQueue != nil {
		// Log en erreur car le worker n'a pas reçu l'ordre, mais on ne fait pas crasher la requête HTTP.
		numan_log.Error(ctx).Err(errQueue).Dep(numan_log.DepRedis).Action(numan_log.ActionUpdate).Msg("profile_update_enqueue_failed")
	} else if lcenOK {
		compliance_service.RecordLCENMetric(lcenLabel)
	}

	return user_settings_models.UpdateProfileOutput{
		ProfileUpdatedAt: userPayload.UpdatedAt,
	}, nil
}
