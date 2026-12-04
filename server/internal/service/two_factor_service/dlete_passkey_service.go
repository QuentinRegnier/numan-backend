package two_factor_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// DeletePasskey révoque une Passkey appartenant à l'utilisateur et ajuste son bitmask s'il n'en reste plus.
func DeletePasskey(ctx context.Context, userID int64, input two_factor_models.DeletePasskeyInput) error {
	if userID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by DeletePasskeyInput.Validate; propagate it without wrapping again.
		return err
	}
	passkeys, err := object_cache_service.GetUserPasskeysCascade(ctx, userID)
	if err != nil {
		// Error already wrapped by GetUserPasskeysCascade; propagate it without wrapping again.
		return err
	}

	var target *two_factor_models.PasskeyPayload
	for i := range passkeys {
		if passkeys[i].ID == input.PasskeyID && passkeys[i].UserID == userID {
			target = &passkeys[i]
			break
		}
	}

	if target == nil {
		return numan_error.NewNotFound(numan_error.CodeNotFound, "Passkey introuvable sur votre compte.", nil)
	}

	if errCache := object_cache_service.DeletePasskeyFromObjectCache(ctx, userID, target.ID, target.CredentialID); errCache != nil {
		numan_log.Warn(ctx).Err(errCache).Int64("user_id", userID).Int64("passkey_id", target.ID).Msg("Échec d'éviction L1 de la Passkey supprimée")
	}
	if errQueue := redis.EnqueueDB(ctx, target.ID, userID, redis.EntityPasskey, redis.ActionDelete, *target, redis.TargetAll); errQueue != nil {
		// Error already wrapped by EnqueueDB; propagate it without wrapping again.
		return errQueue
	}

	// S'il s'agissait de la toute dernière Passkey de l'utilisateur, on retire le bit Passkey
	if len(passkeys) <= 1 {
		userPayload, errUser := loadUserByIDCascade(ctx, userID)
		if errUser != nil {
			numan_log.Warn(ctx).Err(errUser).Int64("user_id", userID).Msg("Impossible de charger l'utilisateur pour retirer le bit Passkey")
		} else if userPayload.ID != 0 {
			userPayload.TwoFactorMethod &^= variables.TwoFactorBitPasskey
			if userPayload.TwoFactorMethod == 0 {
				userPayload.TwoFactorEnabled = false
			}
			userPayload.UpdatedAt = domain.NowMillis()
			if err := userPayload.Validate(); err != nil {
				// Error already wrapped by UserPayload.Validate; propagate it without wrapping again.
				return err
			}
			if errQueueUser := redis.EnqueueDB(ctx, userPayload.ID, userPayload.ID, redis.EntityUser, redis.ActionUpdate, userPayload, redis.TargetAll); errQueueUser != nil {
				numan_log.Error(ctx).Err(errQueueUser).Int64("user_id", userPayload.ID).Msg("Échec Write-Behind de mise à jour du bitmask 2FA après suppression de la dernière Passkey")
			}
		}
	}

	return nil
}
