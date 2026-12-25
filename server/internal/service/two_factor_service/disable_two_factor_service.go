package two_factor_service

import (
	"context"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : DÉSACTIVATION DE LA DOUBLE AUTHENTIFICATION (2FA)
// ############################################################################

// DisableTwoFactor désactive une méthode spécifique (1, 2, 3) ou toute la 2FA (0) après vérification du mot de passe.
func DisableTwoFactor(ctx context.Context, userID int64, input two_factor_models.DisableTwoFactorInput) error {
	if userID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by DisableTwoFactorInput.Validate; propagate it without wrapping again.
		return err
	}
	userPayload, errUser := loadUserByIDCascade(ctx, userID)
	if errUser != nil {
		// Error already wrapped by loadUserByIDCascade; propagate it without wrapping again.
		return errUser
	}

	if strings.TrimSpace(userPayload.PasswordHash) != strings.TrimSpace(input.PasswordHash) {
		return numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Mot de passe incorrect.", nil)
	}

	if input.Method == 0 {
		userPayload.TwoFactorEnabled = false
		userPayload.TwoFactorMethod = 0
		userPayload.TOTPSecret = ""
	} else {
		bit := methodToBit(input.Method)
		userPayload.TwoFactorMethod &^= bit
		if input.Method == variables.TwoFactorMethodTOTP {
			userPayload.TOTPSecret = ""
		}
		if userPayload.TwoFactorMethod == 0 {
			userPayload.TwoFactorEnabled = false
		}
	}

	userPayload.UpdatedAt = domain.NowMillis()
	if err := userPayload.Validate(); err != nil {
		// Error already wrapped by UserPayload.Validate; propagate it without wrapping again.
		return err
	}

	if errSet := cache_service.SetUserAuthInCache(ctx, userPayload); errSet != nil {
		numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userPayload.ID).Msg("two_factor_disable_user_auth_cache_set_failed")
	}

	enqueueItems := make([]redis.EnqueueItem, 1, 2)
	enqueueItems[0] = redis.EnqueueItem{
		ID:           userPayload.ID,
		PartitionKey: userPayload.ID,
		Entity:       redis.EntityUser,
		Action:       redis.ActionUpdate,
		Data:         userPayload,
		Target:       redis.TargetAll,
	}
	lcenItem, lcenLabel, lcenOK := compliance_service.BuildLCENEnqueueItem(ctx, userPayload.ID, 0, compliance_models.LCENActionUpdate, compliance_models.LCENEntityUser, userPayload.ID)
	if lcenOK {
		enqueueItems = append(enqueueItems, lcenItem)
	}
	if errQueue := redis.EnqueueDBBatch(ctx, enqueueItems); errQueue != nil {
		// Error already wrapped by EnqueueDBBatch; propagate it without wrapping again.
		return errQueue
	}
	if lcenOK {
		compliance_service.RecordLCENMetric(lcenLabel)
	}

	return nil
}
