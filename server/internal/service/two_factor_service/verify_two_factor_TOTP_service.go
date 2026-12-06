package two_factor_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// VerifyTwoFactorTOTP valide une preuve 2FA par code d'application TOTP RFC 6238 (Login ou SignUp).
func VerifyTwoFactorTOTP(ctx context.Context, input two_factor_models.VerifyTwoFactorTOTPInput) (two_factor_models.VerifyTwoFactorOutput, error) {
	if err := input.Validate(); err != nil {
		// Error already wrapped by VerifyTwoFactorTOTPInput.Validate; propagate it without wrapping again.
		return two_factor_models.VerifyTwoFactorOutput{}, err
	}
	preAuth, err := cache_service.GetPreAuthSession(ctx, input.PreAuthToken)
	if err != nil {
		// Error already wrapped by GetPreAuthSession; propagate it without wrapping again.
		return two_factor_models.VerifyTwoFactorOutput{}, err
	}

	if !pkg.Exists(preAuth.AvailableMethods, variables.TwoFactorMethodTOTP) && preAuth.Method != variables.TwoFactorMethodTOTP {
		return two_factor_models.VerifyTwoFactorOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "La méthode Authenticator (TOTP) n'est pas autorisée pour cette session.", nil)
	}

	if preAuth.TempTOTPSecret == "" || !security.VerifyTOTP(preAuth.TempTOTPSecret, input.Code, domain.NowTime()) {
		if errInc := cache_service.IncrementPreAuthAttempts(ctx, preAuth); errInc != nil {
			// Error already wrapped by IncrementPreAuthAttempts; propagate it without wrapping again.
			return two_factor_models.VerifyTwoFactorOutput{}, errInc
		}
		return two_factor_models.VerifyTwoFactorOutput{}, numan_error.NewUnauthorized(numan_error.CodeTwoFactorInvalid, "Code d'authentification invalide.", nil)
	}

	// Protection Anti-Rejeu TOTP sur la fenêtre de 90s
	isFresh, errReplay := cache_service.ConsumeTOTPCode(ctx, preAuth.UserID, input.Code)
	if errReplay != nil {
		// Error already wrapped by ConsumeTOTPCode; propagate it without wrapping again.
		return two_factor_models.VerifyTwoFactorOutput{}, errReplay
	}
	if !isFresh {
		return two_factor_models.VerifyTwoFactorOutput{}, numan_error.NewForbidden(numan_error.CodeTwoFactorInvalid, "Ce code TOTP a déjà été utilisé. Attendez le prochain cycle de 30 secondes.", nil)
	}

	if errDel := cache_service.DeletePreAuthSession(ctx, preAuth.Token); errDel != nil {
		numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, preAuth.UserID).Msg("two_factor_totp_preauth_delete_failed")
	}

	if preAuth.Flow == "signup" {
		// Error already wrapped by finalizeSignupAfterTwoFactor; propagate it without wrapping again.
		return finalizeSignupAfterTwoFactor(ctx, preAuth, variables.TwoFactorMethodTOTP, nil)
	}

	userPayload, errUser := loadUserByIDCascade(ctx, preAuth.UserID)
	if errUser != nil {
		// Error already wrapped by loadUserByIDCascade; propagate it without wrapping again.
		return two_factor_models.VerifyTwoFactorOutput{}, errUser
	}

	// Error already wrapped by finalizeLoginSession; propagate it without wrapping again.
	return finalizeLoginSession(ctx, userPayload, preAuth.LoginData, preAuth.IPAddresses)
}
