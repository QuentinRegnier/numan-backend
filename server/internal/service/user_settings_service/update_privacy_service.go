package user_settings_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : MISE À JOUR DES PARAMÈTRES DE CONFIDENTIALITÉ
// ############################################################################

// UpdatePrivacy modifie les paramètres de confidentialité, synchronise le Speed Cache
// et délègue la sauvegarde au système de Write-Behind.
func UpdatePrivacy(ctx context.Context, userID int64, input user_settings_models.UpdatePrivacyInput) (user_settings_models.UpdatePrivacyOutput, error) {
	// ── ÉTAPE 0 : VALIDATION DES PARAMÈTRES D'ENTRÉE ────────────────────────
	if userID <= 0 {
		return user_settings_models.UpdatePrivacyOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by UpdatePrivacyInput.Validate; propagate it without wrapping again.
		return user_settings_models.UpdatePrivacyOutput{}, err
	}

	// ── ÉTAPE 1 : RÉCUPÉRATION DES PARAMÈTRES (CASCADE L1 -> L2 -> L3) ──────
	userSettingsPayload, errCache := object_cache_service.GetUserSettingsCascade(ctx, userID)
	if errCache != nil {
		// Error already wrapped by GetUserSettingsCascade; propagate it without wrapping again.
		return user_settings_models.UpdatePrivacyOutput{}, errCache
	}
	if userSettingsPayload.ID == 0 {
		return user_settings_models.UpdatePrivacyOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Paramètres de l'utilisateur introuvables.", nil)
	}

	// ── ÉTAPE 2 : REMPLACEMENT INTÉGRAL (MÉTHODE PUT) ───────────────────────
	userSettingsPayload.Privacy.ProfileVisibility = input.ProfileVisibility
	userSettingsPayload.Privacy.PostVisibilityDefault = input.PostVisibilityDefault
	userSettingsPayload.Privacy.ConversationPermission = input.ConversationPermission
	userSettingsPayload.Privacy.AddGroupPermission = input.AddGroupPermission
	userSettingsPayload.Privacy.AllowTagging = input.AllowTagging
	userSettingsPayload.Privacy.AllowMentions = input.AllowMentions
	userSettingsPayload.Privacy.ShowOnlineStatus = input.ShowOnlineStatus
	userSettingsPayload.Privacy.SendReadReceipts = input.SendReadReceipts
	userSettingsPayload.Privacy.SearchByEmailPhone = input.SearchByEmailPhone
	userSettingsPayload.Privacy.ShowLocation = input.ShowLocation
	userSettingsPayload.Privacy.HideConnections = input.HideConnections

	userSettingsPayload.UpdatedAt = domain.NowMillis()

	if err := userSettingsPayload.Validate(); err != nil {
		// Error already wrapped by UserSettingsPayload.Validate; propagate it without wrapping again.
		return user_settings_models.UpdatePrivacyOutput{}, err
	}

	// ── ÉTAPE 3 : MISE À JOUR IMMÉDIATE DU CACHE L1 (OBJECT CACHE) ──────────
	if errSet := object_cache_service.SetUserSettings(ctx, userSettingsPayload); errSet != nil {
		numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).Msg("user_privacy_settings_cache_set_failed")
	}

	// ── ÉTAPE 4 : MISE À JOUR SYNCHRONE DU SPEED CACHE ──────────────────────
	// Indispensable pour que les autres utilisateurs puissent voir la mise à jour
	// des permissions instantanément sans devoir charger l'objet entier.
	if errSpeed := cache_service.UpdateUserSpeedCachePrivacy(
		ctx,
		userSettingsPayload.UserID,
		userSettingsPayload.Privacy.ConversationPermission,
		userSettingsPayload.Privacy.AddGroupPermission,
		userSettingsPayload.Privacy.HideConnections,
	); errSpeed != nil {
		numan_log.Warn(ctx).Err(errSpeed).Dep(numan_log.DepRedis).Msg("user_privacy_speed_cache_update_failed")
	}

	// ── ÉTAPE 5 : RÉVISION DE DOMAINE + NOTIFICATION TEMPS RÉEL (NL-11) ─────
	cache_service.BumpUserDomainRevision(ctx, userID, cache_service.DomainRevSettings, "user")
	errBroadcast := realtime_service.DistributeToUser(ctx, variables.NotificationSettingsUpdated, userSettingsPayload, userID)
	if errBroadcast != nil {
		numan_log.Warn(ctx).Err(errBroadcast).Dep(numan_log.DepWebSocket).Msg("user_privacy_settings_ws_broadcast_failed")
	}

	// ── ÉTAPE 6 : PERSISTANCE ASYNCHRONE (WRITE-BEHIND) ─────────────────────
	errQueue := redis.EnqueueDB(ctx, userSettingsPayload.ID, userID, redis.EntityUserSettings, redis.ActionUpdate, userSettingsPayload, redis.TargetAll)
	if errQueue != nil {
		// Error already wrapped by EnqueueDB; propagate it without wrapping again.
		return user_settings_models.UpdatePrivacyOutput{}, errQueue
	}

	return user_settings_models.UpdatePrivacyOutput{
		UserSettingsUpdateAt: userSettingsPayload.UpdatedAt,
	}, nil
}
