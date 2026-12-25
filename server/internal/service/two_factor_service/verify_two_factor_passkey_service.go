package two_factor_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// VerifyTwoFactorPasskey valide une preuve cryptographique FIDO2/WebAuthn (Assertion au Login, Registration au SignUp).
func VerifyTwoFactorPasskey(ctx context.Context, input two_factor_models.VerifyTwoFactorPasskeyInput) (two_factor_models.VerifyTwoFactorOutput, error) {
	if err := input.Validate(); err != nil {
		// Error already wrapped by VerifyTwoFactorPasskeyInput.Validate; propagate it without wrapping again.
		return two_factor_models.VerifyTwoFactorOutput{}, err
	}
	preAuth, err := cache_service.GetPreAuthSession(ctx, input.PreAuthToken)
	if err != nil {
		// Error already wrapped by GetPreAuthSession; propagate it without wrapping again.
		return two_factor_models.VerifyTwoFactorOutput{}, err
	}

	if !pkg.Exists(preAuth.AvailableMethods, variables.TwoFactorMethodPasskey) && preAuth.Method != variables.TwoFactorMethodPasskey {
		return two_factor_models.VerifyTwoFactorOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "La méthode Passkey n'est pas autorisée pour cette session.", nil)
	}

	// --- PARCOURS 1 : INSCRIPTION (SIGNUP AVEC ENREGISTREMENT DE PASSKEY) ---
	if preAuth.Flow == "signup" {
		if input.PasskeyRegistration.CredentialID == "" &&
			input.PasskeyRegistration.ClientDataJSON == "" &&
			input.PasskeyRegistration.AuthenticatorData == "" &&
			input.PasskeyRegistration.PublicKeyCOSE == "" &&
			input.PasskeyRegistration.DeviceName == "" &&
			len(input.PasskeyRegistration.Transports) == 0 {
			return two_factor_models.VerifyTwoFactorOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Les données d'enregistrement de la Passkey sont requises.", nil)
		}

		encodedPubKey, signCount, errReg := security.VerifyPasskeyRegistration(
			preAuth.WebAuthnChallenge,
			input.PasskeyRegistration.ClientDataJSON,
			input.PasskeyRegistration.AuthenticatorData,
			input.PasskeyRegistration.PublicKeyCOSE,
		)
		if errReg != nil {
			if errInc := cache_service.IncrementPreAuthAttempts(ctx, preAuth); errInc != nil {
				// Error already wrapped by IncrementPreAuthAttempts; propagate it without wrapping again.
				return two_factor_models.VerifyTwoFactorOutput{}, errInc
			}
			return two_factor_models.VerifyTwoFactorOutput{}, numan_error.NewUnauthorized(numan_error.CodeTwoFactorInvalid, "Échec de validation de la Passkey.", errReg)
		}

		nowMs := domain.NowMillis()
		deviceName := pkg.CleanStr(input.PasskeyRegistration.DeviceName)
		if deviceName == "" {
			deviceName = "Clé principale"
		}

		newPasskey := two_factor_models.PasskeyPayload{
			ID:              pkg.GenerateID(),
			UserID:          preAuth.UserID,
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
			return two_factor_models.VerifyTwoFactorOutput{}, err
		}

		if errDel := cache_service.DeletePreAuthSession(ctx, preAuth.Token); errDel != nil {
			numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, preAuth.UserID).Msg("two_factor_passkey_signup_preauth_delete_failed")
		}
		// Error already wrapped by finalizeSignupAfterTwoFactor; propagate it without wrapping again.
		return finalizeSignupAfterTwoFactor(ctx, preAuth, variables.TwoFactorMethodPasskey, &newPasskey)
	}

	// --- PARCOURS 2 : CONNEXION (LOGIN AVEC ASSERTION DE PASSKEY) ---
	if input.PasskeyAssertion.CredentialID == "" &&
		input.PasskeyAssertion.ClientDataJSON == "" &&
		input.PasskeyAssertion.AuthenticatorData == "" &&
		input.PasskeyAssertion.Signature == "" {
		return two_factor_models.VerifyTwoFactorOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'assertion de signature Passkey est requise.", nil)
	}

	passkeyPayload, errPk := object_cache_service.GetPasskeyByCredentialIDCascade(ctx, input.PasskeyAssertion.CredentialID)
	if errPk != nil || passkeyPayload.ID == 0 || passkeyPayload.UserID != preAuth.UserID {
		if errPk != nil {
			if appErr, ok := numan_error.AsAppError(errPk); !ok || appErr.Code != numan_error.CodeNotFound {
				numan_log.Warn(ctx).Err(errPk).Int64(numan_log.LogKeyUserID, preAuth.UserID).Msg("two_factor_passkey_lookup_failed")
			}
		}
		if errInc := cache_service.IncrementPreAuthAttempts(ctx, preAuth); errInc != nil {
			// Error already wrapped by IncrementPreAuthAttempts; propagate it without wrapping again.
			return two_factor_models.VerifyTwoFactorOutput{}, errInc
		}
		return two_factor_models.VerifyTwoFactorOutput{}, numan_error.NewUnauthorized(numan_error.CodeTwoFactorInvalid, "Passkey non reconnue pour ce compte.", nil)
	}

	newSignCount, isCloned, errAssert := security.VerifyPasskeyAssertion(
		preAuth.WebAuthnChallenge,
		passkeyPayload.PublicKey,
		passkeyPayload.SignCount,
		input.PasskeyAssertion.ClientDataJSON,
		input.PasskeyAssertion.AuthenticatorData,
		input.PasskeyAssertion.Signature,
	)
	if isCloned {
		if errDel := cache_service.DeletePreAuthSession(ctx, preAuth.Token); errDel != nil {
			numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, preAuth.UserID).Msg("two_factor_passkey_clone_preauth_delete_failed")
		}
		return two_factor_models.VerifyTwoFactorOutput{}, numan_error.NewForbidden(numan_error.CodePasskeyCloneAlert, "Alerte de sécurité : Anomalie de compteur détectée sur votre Passkey (suspicion de clonage).", errAssert)
	}
	if errAssert != nil {
		if errInc := cache_service.IncrementPreAuthAttempts(ctx, preAuth); errInc != nil {
			// Error already wrapped by IncrementPreAuthAttempts; propagate it without wrapping again.
			return two_factor_models.VerifyTwoFactorOutput{}, errInc
		}
		return two_factor_models.VerifyTwoFactorOutput{}, numan_error.NewUnauthorized(numan_error.CodeTwoFactorInvalid, "Signature Passkey invalide.", errAssert)
	}

	// Mise à jour du SignCount en L1 et Write-Behind L2/L3
	passkeyPayload.SignCount = newSignCount
	passkeyPayload.UpdatedAt = domain.NowMillis()
	if err := passkeyPayload.Validate(); err != nil {
		// Error already wrapped by PasskeyPayload.Validate; propagate it without wrapping again.
		return two_factor_models.VerifyTwoFactorOutput{}, err
	}
	if errCache := object_cache_service.SetPasskeyInObjectCache(ctx, passkeyPayload); errCache != nil {
		numan_log.Warn(ctx).Err(errCache).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, passkeyPayload.UserID).Entity("passkey", passkeyPayload.ID).Msg("two_factor_passkey_signcount_cache_set_failed")
	}
	if errQueue := redis.EnqueueDB(ctx, passkeyPayload.ID, passkeyPayload.UserID, redis.EntityPasskey, redis.ActionUpdate, passkeyPayload, redis.TargetAll); errQueue != nil {
		numan_log.Error(ctx).Err(errQueue).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, passkeyPayload.UserID).Entity("passkey", passkeyPayload.ID).Action(numan_log.ActionUpdate).Msg("two_factor_passkey_signcount_enqueue_failed")
	}

	if errDel := cache_service.DeletePreAuthSession(ctx, preAuth.Token); errDel != nil {
		numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, preAuth.UserID).Msg("two_factor_passkey_login_preauth_delete_failed")
	}

	userPayload, errUser := loadUserByIDCascade(ctx, preAuth.UserID)
	if errUser != nil {
		// Error already wrapped by loadUserByIDCascade; propagate it without wrapping again.
		return two_factor_models.VerifyTwoFactorOutput{}, errUser
	}

	// Error already wrapped by finalizeLoginSession; propagate it without wrapping again.
	return finalizeLoginSession(ctx, userPayload, preAuth.LoginData, preAuth.IPAddresses)
}
