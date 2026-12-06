package two_factor_service

import (
	"context"
	"crypto/hmac"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// VerifyTwoFactorEmail valide une preuve 2FA par code Email à 6 chiffres (Login ou SignUp).
func VerifyTwoFactorEmail(ctx context.Context, input two_factor_models.VerifyTwoFactorEmailInput) (two_factor_models.VerifyTwoFactorOutput, error) {
	if err := input.Validate(); err != nil {
		// Error already wrapped by VerifyTwoFactorEmailInput.Validate; propagate it without wrapping again.
		return two_factor_models.VerifyTwoFactorOutput{}, err
	}
	preAuth, err := cache_service.GetPreAuthSession(ctx, input.PreAuthToken)
	if err != nil {
		// Error already wrapped by GetPreAuthSession; propagate it without wrapping again.
		return two_factor_models.VerifyTwoFactorOutput{}, err
	}

	if !pkg.Exists(preAuth.AvailableMethods, variables.TwoFactorMethodEmail) && preAuth.Method != variables.TwoFactorMethodEmail {
		return two_factor_models.VerifyTwoFactorOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "La méthode Email n'est pas autorisée pour cette session.", nil)
	}

	expectedHash := security.HashEmailOTP(input.Code)
	if preAuth.CodeHash == "" || !hmac.Equal([]byte(preAuth.CodeHash), []byte(expectedHash)) {
		if errInc := cache_service.IncrementPreAuthAttempts(ctx, preAuth); errInc != nil {
			// Error already wrapped by IncrementPreAuthAttempts; propagate it without wrapping again.
			return two_factor_models.VerifyTwoFactorOutput{}, errInc
		}
		return two_factor_models.VerifyTwoFactorOutput{}, numan_error.NewUnauthorized(numan_error.CodeTwoFactorInvalid, "Code de sécurité invalide.", nil)
	}

	if errDel := cache_service.DeletePreAuthSession(ctx, preAuth.Token); errDel != nil {
		numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, preAuth.UserID).Msg("two_factor_email_preauth_delete_failed")
	}

	if preAuth.Flow == "signup" {
		// Error already wrapped by finalizeSignupAfterTwoFactor; propagate it without wrapping again.
		return finalizeSignupAfterTwoFactor(ctx, preAuth, variables.TwoFactorMethodEmail, nil)
	}

	userPayload, errUser := loadUserByIDCascade(ctx, preAuth.UserID)
	if errUser != nil {
		// Error already wrapped by loadUserByIDCascade; propagate it without wrapping again.
		return two_factor_models.VerifyTwoFactorOutput{}, errUser
	}

	// Error already wrapped by finalizeLoginSession; propagate it without wrapping again.
	return finalizeLoginSession(ctx, userPayload, preAuth.LoginData, preAuth.IPAddresses)
}
