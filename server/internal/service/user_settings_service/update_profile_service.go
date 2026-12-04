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
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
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

	// ── ÉTAPE 1 : RÉCUPÉRATION DU PROFIL ACTUEL (CASCADE L2 -> L3) ──────────
	// Nécessaire pour préserver les champs critiques (Grade, Banni, etc.) non soumis au PUT.

	userPayload, errMongo := mongo.MongoLoadUser(ctx, userID, "", "", "")
	if errMongo != nil || userPayload.ID == 0 {
		var errPg error
		userPayload, errPg = postgres.FuncLoadUser(ctx, userID, "", "", "")
		if errPg != nil {
			// Error already wrapped by FuncLoadUser; propagate it without wrapping again.
			return user_settings_models.UpdateProfileOutput{}, errPg
		}
		if userPayload.ID == 0 {
			return user_settings_models.UpdateProfileOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Utilisateur introuvable.", nil)
		}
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
				numan_log.Warn(ctx).Err(errDeact).Int64("user_id", userID).Int64("media_id", userPayload.ProfilePictureID).Msg("Impossible de désactiver l'ancienne photo de profil")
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

	// Récupération asynchrone/rapide des settings pour construire l'objet Lite du profil public
	settingsPayload, errSettings := object_cache_service.GetUserSettingsCascade(ctx, userID)
	if errSettings != nil {
		numan_log.Warn(ctx).Err(errSettings).Int64("user_id", userID).Msg("Impossible de charger les paramètres utilisateur pour le Speed Cache L1")
	}
	if errCache := cache_service.AddUserToSpeedCache(ctx, userPayload, settingsPayload); errCache != nil {
		numan_log.Warn(ctx).Err(errCache).Msg("Impossible de mettre à jour l'utilisateur dans le Speed Cache L1")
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

	// ── ÉTAPE 7 : ENVOI NOTIFICATION TEMPS RÉEL (WebSockets) ────────────────

	if errBroadcast := realtime_service.DistributeToUsers(ctx, variables.NotificationProfileUpdated, userPayload, []int64{userID}); errBroadcast != nil {
		numan_log.Warn(ctx).Err(errBroadcast).Int64("user_id", userID).Msg("Échec de la distribution WebSocket pour la mise à jour du profil")
	}

	// ── ÉTAPE 8 : PERSISTANCE ASYNCHRONE (Write-Behind) ─────────────────────

	errQueue := redis.EnqueueDB(ctx, userPayload.ID, 0, redis.EntityUser, redis.ActionUpdate, userPayload, redis.TargetAll)
	if errQueue != nil {
		// Log en erreur car le worker n'a pas reçu l'ordre, mais on ne fait pas crasher la requête HTTP.
		numan_log.Error(ctx).Err(errQueue).Int64("user_id", userPayload.ID).Msg("Échec du Write-Behind lors de l'Update Profile")
	}
	compliance_service.RecordLCENEvent(ctx, userPayload.ID, 0, compliance_models.LCENActionUpdate, compliance_models.LCENEntityUser, userPayload.ID)

	return user_settings_models.UpdateProfileOutput{
		ProfileUpdatedAt: userPayload.UpdatedAt,
	}, nil
}
