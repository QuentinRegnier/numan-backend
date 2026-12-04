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
// # SERVICE : MISE À JOUR DES PARAMÈTRES D'AFFICHAGE
// ############################################################################

// UpdateDisplay fusionne les réglages esthétiques et de contenu puis délègue la sauvegarde au Write-Behind.
func UpdateDisplay(ctx context.Context, userID int64, input user_settings_models.UpdateDisplayInput) (user_settings_models.UpdateDisplayOutput, error) {
	if userID <= 0 {
		return user_settings_models.UpdateDisplayOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by UpdateDisplayInput.Validate; propagate it without wrapping again.
		return user_settings_models.UpdateDisplayOutput{}, err
	}

	// ── ÉTAPE 1 : RÉCUPÉRATION DU PAYLOAD (CASCADE L1 -> L2 -> L3) ──────────
	userSettingsPayload, errCache := object_cache_service.GetUserSettingsCascade(ctx, userID)
	if errCache != nil {
		// Error already wrapped by GetUserSettingsCascade; propagate it without wrapping again.
		return user_settings_models.UpdateDisplayOutput{}, errCache
	}
	if userSettingsPayload.ID == 0 {
		return user_settings_models.UpdateDisplayOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Paramètres de l'utilisateur introuvables.", nil)
	}

	// ── ÉTAPE 2 : APPLICATION DES MODIFICATIONS ─────────────────────────────
	oldLanguage := userSettingsPayload.DisplayAndContent.Language
	userSettingsPayload.DisplayAndContent.Language = input.Language
	userSettingsPayload.DisplayAndContent.Theme = input.Theme
	userSettingsPayload.DisplayAndContent.SafeForCommute = input.SafeForCommute
	userSettingsPayload.UpdatedAt = domain.NowMillis()

	if err := userSettingsPayload.Validate(); err != nil {
		// Error already wrapped by UserSettingsPayload.Validate; propagate it without wrapping again.
		return user_settings_models.UpdateDisplayOutput{}, err
	}

	// ── ÉTAPE 3 : SAUVEGARDE L1 EN RAM ──────────────────────────────────────
	if errSet := object_cache_service.SetUserSettings(ctx, userSettingsPayload); errSet != nil {
		numan_log.Warn(ctx).Err(errSet).Int64("user_id", userID).Msg("Impossible de mettre à jour les paramètres d'affichage dans le cache L1")
	}
	if errLang := cache_service.SwitchUserLanguageIndex(ctx, userID, oldLanguage, input.Language); errLang != nil {
		numan_log.Warn(ctx).Err(errLang).Int64("user_id", userID).Msg("Impossible de mettre à jour l'index de langue Redis")
	}

	// ── ÉTAPE 4 : NOTIFICATION TEMPS RÉEL (WEBSOCKET) ───────────────────────
	errBroadcast := realtime_service.DistributeToUsers(ctx, variables.NotificationSettingsUpdated, userSettingsPayload, []int64{userID})
	if errBroadcast != nil {
		numan_log.Warn(ctx).Err(errBroadcast).Msg("Échec de la distribution WebSocket pour la mise à jour d'affichage")
	}

	// ── ÉTAPE 5 : PERSISTANCE ASYNCHRONE (WRITE-BEHIND) ─────────────────────
	errQueue := redis.EnqueueDB(ctx, userSettingsPayload.ID, userID, redis.EntityUserSettings, redis.ActionUpdate, userSettingsPayload, redis.TargetAll)
	if errQueue != nil {
		// Error already wrapped by EnqueueDB; propagate it without wrapping again.
		return user_settings_models.UpdateDisplayOutput{}, errQueue
	}

	return user_settings_models.UpdateDisplayOutput{
		UserSettingsUpdateAt: userSettingsPayload.UpdatedAt,
	}, nil
}
