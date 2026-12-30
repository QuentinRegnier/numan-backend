package two_factor_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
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

	if preAuth.Flow == "signup" {
		// Protection Anti-Rejeu TOTP + suppression PreAuth en 1 RTT atomique
		isFresh, errReplay := cache_service.ConsumeTOTPCodeAndDeletePreAuth(ctx, preAuth.UserID, input.Code, preAuth.Token)
		if errReplay != nil {
			// Error already wrapped by ConsumeTOTPCodeAndDeletePreAuth; propagate it without wrapping again.
			return two_factor_models.VerifyTwoFactorOutput{}, errReplay
		}
		if !isFresh {
			return two_factor_models.VerifyTwoFactorOutput{}, numan_error.NewForbidden(numan_error.CodeTwoFactorInvalid, "Ce code TOTP a déjà été utilisé. Attendez le prochain cycle de 30 secondes.", nil)
		}
		// Error already wrapped by finalizeSignupAfterTwoFactor; propagate it without wrapping again.
		return finalizeSignupAfterTwoFactor(ctx, preAuth, variables.TwoFactorMethodTOTP, nil)
	}

	// Protection Anti-Rejeu TOTP + suppression PreAuth + préchargement L1 login en 1 RTT atomique
	prefetch, errReplay := cache_service.ConsumeTOTPCodeAndLoginPrefetch(ctx, preAuth.UserID, input.Code, preAuth.Token, preAuth.LoginData.FirebaseInstallationID)
	if errReplay != nil {
		// Error already wrapped by ConsumeTOTPCodeAndLoginPrefetch; propagate it without wrapping again.
		return two_factor_models.VerifyTwoFactorOutput{}, errReplay
	}
	if !prefetch.IsFresh {
		return two_factor_models.VerifyTwoFactorOutput{}, numan_error.NewForbidden(numan_error.CodeTwoFactorInvalid, "Ce code TOTP a déjà été utilisé. Attendez le prochain cycle de 30 secondes.", nil)
	}

	// Error already wrapped by finalizeLoginFromPrefetch; propagate it without wrapping again.
	return finalizeLoginFromPrefetch(ctx, preAuth.UserID, preAuth.LoginData, preAuth.IPAddresses, prefetch)
}
