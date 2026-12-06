package sync_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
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

	// ── ÉTAPE 1 : DELTA SYNC DU PROFIL UTILISATEUR (CASCADE L2 -> L3) ───────
	// Note architecturale : Pas de L1 ici car le Speed Cache ne stocke pas les données privées (Email, Phone).

	userPayload, errMongo := mongo.MongoLoadUser(ctx, callerID, "", "", "")
	if errMongo != nil && errMongo.Error() != "mongo: no documents in result" {
		numan_log.Warn(ctx).Err(errMongo).Dep(numan_log.DepMongo).Msg("sync_identity_user_l2_read_failed")
	}

	if userPayload.ID == 0 {
		// FALLBACK L3 (PostgreSQL)
		var errPg error
		userPayload, errPg = postgres.FuncLoadUser(ctx, callerID, "", "", "")
		if errPg != nil {
			// Error already wrapped by postgres.FuncLoadUser; propagate it without wrapping again.
			return output, errPg
		}

		if userPayload.ID == 0 {
			// L'utilisateur n'existe vraiment pas dans le système.
			return output, numan_error.NewNotFound(numan_error.CodeNotFound, "Profil introuvable.", nil)
		}

		// AUTO-GUÉRISON L3 -> L2 (Asynchrone via Worker)
		// L'hydratation L1 du SpeedCache se fera automatiquement si l'utilisateur met à jour son profil plus tard.
		go func(u auth_models.UserPayload) {
			bgCtx := numan_log.DetachContext(ctx)
			if errEnq := redis.EnqueueDB(bgCtx, u.ID, 0, redis.EntityUser, redis.ActionUpdate, u, redis.TargetMongo); errEnq != nil {
				numan_log.Warn(bgCtx).Err(errEnq).Dep(numan_log.DepRedis).Action(numan_log.ActionSync).Msg("sync_identity_user_l2_heal_enqueue_failed")
			}
		}(userPayload)
	}

	// Traitement du Profil si trouvé et mis à jour récemment
	if userPayload.UpdatedAt > input.ProfileUpdatedAt {
		output.ProfileUpdated = true

		userBadges := userPayload.Badges
		if userBadges == nil {
			userBadges = auth_models.UserBadges{}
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
			IsOnline:         cache_service.IsUserOnline(ctx, userPayload.ID), // O(1) L1 Call
		}

		// HYDRATATION DE L'AVATAR (Composition par Valeur avec HMAC de sécurité)
		if userPayload.ProfilePictureID > 0 {
			if mediaView, errMedia := media_service.GenerateMediaViewCascade(ctx, userPayload.ProfilePictureID, userPayload.ID, 0, callerID); errMedia == nil {
				output.Avatar = mediaView
			}
		}
	}

	// ── ÉTAPE 2 : DELTA SYNC DES PARAMÈTRES (CASCADE COMPLÈTE EXISTANTE) ────

	settingsPayload, errSettings := object_cache_service.GetUserSettingsCascade(ctx, callerID)
	if errSettings != nil {
		// On loggue, mais on ne fait pas crasher l'identité entière pour un échec de settings.
		numan_log.Warn(ctx).Err(errSettings).Msg("sync_identity_settings_load_failed")
	} else if settingsPayload.ID != 0 {
		if settingsPayload.UpdatedAt > input.SettingsUpdatedAt {
			output.SettingsUpdated = true
			output.Settings = settingsPayload
		}
	}

	return output, nil
}
