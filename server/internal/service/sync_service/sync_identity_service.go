package sync_service

import (
	"context"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
)

// ############################################################################
// # SERVICE : SYNCHRONISATION DE L'IDENTITÉ (COLD START APP)
// ############################################################################

// SyncIdentity synchronise uniquement l'identité (Profil et Settings) pour le Cold Start de l'App.
// Utilise le principe de Delta Sync : on ne renvoie la donnée que si elle a muté côté serveur.
func SyncIdentity(ctx context.Context, callerID int64, input sync_models.SyncIdentityInput) (sync_models.SyncIdentityOutput, error) {
	if callerID <= 0 {
		return sync_models.SyncIdentityOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by sync_models.SyncIdentityInput.Validate; propagate it without wrapping again.
		return sync_models.SyncIdentityOutput{}, err
	}

	output := sync_models.SyncIdentityOutput{
		ProfileUpdated:  false,
		SettingsUpdated: false,
	}

	// ── LANCEMENT PARALLÈLE : SETTINGS + RÉVISIONS LOGIQUES 4 COUCHES (NL-11) ──
	var settingsPayload user_settings_models.UserSettingsPayload
	var errSettings error
	serverRevs := cache_service.GetUserDomainRevisionsCascade(ctx, callerID)
	output.Revisions = sync_models.DomainRevisionsSnapshot{
		ProfileRev:      serverRevs.ProfileRev,
		SettingsRev:     serverRevs.SettingsRev,
		PermissionsRev:  serverRevs.PermissionsRev,
		InteractionsRev: serverRevs.InteractionsRev,
		Provided:        true,
	}
	if input.Revisions.Provided {
		output.PermissionsUpdated = serverRevs.PermissionsRev > input.Revisions.PermissionsRev
		output.InteractionsUpdated = serverRevs.InteractionsRev > input.Revisions.InteractionsRev
	}

	var settingsWG sync.WaitGroup
	settingsWG.Add(1)
	go func() {
		defer settingsWG.Done()
		settingsPayload, errSettings = object_cache_service.GetUserSettingsCascade(ctx, callerID)
	}()

	// ── ÉTAPE 1 : DELTA SYNC DU PROFIL UTILISATEUR (CASCADE L1 UsersAuth -> L2 -> L3) ──

	userPayload, errUser := cache_service.GetUserAuthCascade(ctx, callerID)
	if errUser != nil {
		settingsWG.Wait()
		// Error already wrapped by GetUserAuthCascade; propagate it without wrapping again.
		return output, errUser
	}

	// Traitement du Profil si la révision logique ou l'horodatage a avancé (NL-11)
	profileChanged := userPayload.UpdatedAt > input.ProfileUpdatedAt
	if input.Revisions.Provided {
		profileChanged = serverRevs.ProfileRev > input.Revisions.ProfileRev || serverRevs.PermissionsRev > input.Revisions.PermissionsRev
	}
	if profileChanged {
		output.ProfileUpdated = true

		userBadges := userPayload.Badges
		if userBadges == nil {
			userBadges = auth_models.UserBadges{}
		}

		var avatarView media_models.MediaView
		var errMedia error
		var isOnline bool

		if userPayload.ProfilePictureID > 0 {
			var mediaWG sync.WaitGroup
			mediaWG.Add(1)
			go func(mediaID, ownerID int64) {
				defer mediaWG.Done()
				avatarView, errMedia = media_service.GenerateMediaViewCascade(ctx, mediaID, ownerID, 0, callerID)
			}(userPayload.ProfilePictureID, userPayload.ID)
			isOnline = cache_service.IsUserOnline(ctx, userPayload.ID) // O(1) L1 Call
			mediaWG.Wait()
		} else {
			isOnline = cache_service.IsUserOnline(ctx, userPayload.ID) // O(1) L1 Call
		}

		// MAPPING SÉCURISÉ : On transfère uniquement les champs publics et autorisés au client
		output.Profile = auth_models.UserProfileView{
			ID:               userPayload.ID,
			Username:         userPayload.Username,
			Email:            userPayload.Email,
			Phone:            userPayload.Phone,
			TwoFactorMethod:  userPayload.TwoFactorMethod,
			TwoFactorEnabled: userPayload.TwoFactorEnabled,
			FirstName:        userPayload.FirstName,
			LastName:         userPayload.LastName,
			Birthdate:        userPayload.Birthdate,
			Sex:              userPayload.Sex,
			Bio:              userPayload.Bio,
			Grade:            userPayload.Grade,
			Location:         userPayload.Location,
			School:           userPayload.School,
			Work:             userPayload.Work,
			Badges:           userBadges,
			CreatedAt:        userPayload.CreatedAt,
			UpdatedAt:        userPayload.UpdatedAt,
			IsOnline:         isOnline,
		}

		// HYDRATATION DE L'AVATAR (Composition par Valeur avec HMAC de sécurité)
		if userPayload.ProfilePictureID > 0 && errMedia == nil {
			output.Avatar = avatarView
		}
	}

	// ── ÉTAPE 2 : RÉCUPÉRATION DES PARAMÈTRES CHARGÉS EN PARALLÈLE ──────────
	settingsWG.Wait()
	if errSettings != nil {
		// On loggue, mais on ne fait pas crasher l'identité entière pour un échec de settings.
		numan_log.Warn(ctx).Err(errSettings).Msg("sync_identity_settings_load_failed")
	} else if settingsPayload.ID != 0 {
		settingsChanged := settingsPayload.UpdatedAt > input.SettingsUpdatedAt
		if input.Revisions.Provided {
			settingsChanged = serverRevs.SettingsRev > input.Revisions.SettingsRev
		}
		if settingsChanged {
			output.SettingsUpdated = true
			output.Settings = settingsPayload
		}
	}

	return output, nil
}
