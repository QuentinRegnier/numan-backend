package two_factor_service

import (
	"context"
	"crypto/hmac"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : CONFIRMATION D'ENRÔLEMENT 2FA
// ############################################################################

// ConfirmTwoFactorSetup valide la preuve d'enrôlement et active la méthode dans le bitmask de l'utilisateur.
func ConfirmTwoFactorSetup(ctx context.Context, userID int64, input two_factor_models.ConfirmTwoFactorSetupInput) error {
	if userID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by ConfirmTwoFactorSetupInput.Validate; propagate it without wrapping again.
		return err
	}
	session, err := cache_service.GetPreAuthSession(ctx, input.SetupToken)
	if err != nil {
		// Error already wrapped by GetPreAuthSession; propagate it without wrapping again.
		return err
	}

	if session.Flow != "setup" || session.UserID != userID {
		return numan_error.NewForbidden(numan_error.CodeForbidden, "Session de configuration invalide.", nil)
	}

	userPayload, errUser := loadUserByIDCascade(ctx, userID)
	if errUser != nil {
		// Error already wrapped by loadUserByIDCascade; propagate it without wrapping again.
		return errUser
	}

	nowMs := domain.NowMillis()

	switch session.Method {
	case variables.TwoFactorMethodEmail:
		if input.Code == "" {
			return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le code à 6 chiffres est requis.", nil)
		}
		expectedHash := security.HashEmailOTP(input.Code)
		if session.CodeHash == "" || !hmac.Equal([]byte(session.CodeHash), []byte(expectedHash)) {
			if errInc := cache_service.IncrementPreAuthAttempts(ctx, session); errInc != nil {
				// Error already wrapped by IncrementPreAuthAttempts; propagate it without wrapping again.
				return errInc
			}
			return numan_error.NewUnauthorized(numan_error.CodeTwoFactorInvalid, "Code de confirmation invalide.", nil)
		}
		userPayload.EmailVerified = true

	case variables.TwoFactorMethodTOTP:
		if input.Code == "" {
			return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le code TOTP à 6 chiffres est requis.", nil)
		}
		if session.TempTOTPSecret == "" || !security.VerifyTOTP(session.TempTOTPSecret, input.Code, domain.NowTime()) {
			if errInc := cache_service.IncrementPreAuthAttempts(ctx, session); errInc != nil {
				// Error already wrapped by IncrementPreAuthAttempts; propagate it without wrapping again.
				return errInc
			}
			return numan_error.NewUnauthorized(numan_error.CodeTwoFactorInvalid, "Code TOTP invalide.", nil)
		}
		userPayload.TOTPSecret = session.TempTOTPSecret

	case variables.TwoFactorMethodPasskey:
		if input.PasskeyRegistration == nil {
			return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Les données d'enregistrement de la Passkey sont manquantes.", nil)
		}

		encodedPubKey, signCount, errReg := security.VerifyPasskeyRegistration(
			session.WebAuthnChallenge,
			input.PasskeyRegistration.ClientDataJSON,
			input.PasskeyRegistration.AuthenticatorData,
			input.PasskeyRegistration.PublicKeyCOSE,
		)
		if errReg != nil {
			if errInc := cache_service.IncrementPreAuthAttempts(ctx, session); errInc != nil {
				// Error already wrapped by IncrementPreAuthAttempts; propagate it without wrapping again.
				return errInc
			}
			return numan_error.NewUnauthorized(numan_error.CodeTwoFactorInvalid, "Enregistrement de la Passkey invalide.", errReg)
		}

		deviceName := pkg.CleanStr(input.PasskeyRegistration.DeviceName)
		if deviceName == "" {
			deviceName = session.DeviceName
		}
		if deviceName == "" {
			deviceName = "Passkey"
		}

		newPasskey := two_factor_models.PasskeyPayload{
			ID:              pkg.GenerateID(),
			UserID:          userID,
			CredentialID:    pkg.CleanStr(input.PasskeyRegistration.CredentialID),
			PublicKey:       encodedPubKey,
			AttestationType: "none",
			SignCount:       signCount,
			DeviceName:      deviceName,
			Transports:      input.PasskeyRegistration.Transports,
			CreatedAt:       nowMs,
			UpdatedAt:       nowMs,
		}
		if err := newPasskey.Validate(); err != nil {
			// Error already wrapped by PasskeyPayload.Validate; propagate it without wrapping again.
			return err
		}

		if errCache := object_cache_service.SetPasskeyInObjectCache(ctx, newPasskey); errCache != nil {
			numan_log.Warn(ctx).Err(errCache).Int64("user_id", userID).Int64("passkey_id", newPasskey.ID).Msg("Échec de mise en cache L1 de la Passkey lors de la confirmation 2FA")
		}
		if errQueuePk := redis.EnqueueDB(ctx, newPasskey.ID, userID, redis.EntityPasskey, redis.ActionCreate, newPasskey, redis.TargetAll); errQueuePk != nil {
			// Error already wrapped by EnqueueDB; propagate it without wrapping again.
			return errQueuePk
		}

	default:
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Méthode inconnue.", nil)
	}

	userPayload.TwoFactorEnabled = true
	userPayload.TwoFactorMethod |= methodToBit(session.Method)
	userPayload.UpdatedAt = nowMs

	if err := userPayload.Validate(); err != nil {
		// Error already wrapped by UserPayload.Validate; propagate it without wrapping again.
		return err
	}

	if errDel := cache_service.DeletePreAuthSession(ctx, session.Token); errDel != nil {
		numan_log.Warn(ctx).Err(errDel).Int64("user_id", userID).Msg("Échec de suppression de la session PreAuth après confirmation 2FA")
	}

	if errQueue := redis.EnqueueDB(ctx, userPayload.ID, userPayload.ID, redis.EntityUser, redis.ActionUpdate, userPayload, redis.TargetAll); errQueue != nil {
		// Error already wrapped by EnqueueDB; propagate it without wrapping again.
		return errQueue
	}
	compliance_service.RecordLCENEvent(ctx, userPayload.ID, 0, compliance_models.LCENActionUpdate, compliance_models.LCENEntityUser, userPayload.ID)

	return nil
}
