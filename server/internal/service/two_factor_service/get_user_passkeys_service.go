package two_factor_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
)

// ############################################################################
// # SERVICE : LISTER LES PASSKEYS D'UN UTILISATEUR
// ############################################################################

// GetUserPasskeys retourne la liste des Passkeys enregistrées par l'utilisateur via la cascade L1 -> L2 -> L3.
func GetUserPasskeys(ctx context.Context, userID int64) (two_factor_models.GetPasskeysOutput, error) {
	if userID <= 0 {
		return two_factor_models.GetPasskeysOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	passkeys, err := object_cache_service.GetUserPasskeysCascade(ctx, userID)
	if err != nil {
		// Error already wrapped by GetUserPasskeysCascade; propagate it without wrapping again.
		return two_factor_models.GetPasskeysOutput{}, err
	}

	views := make([]two_factor_models.PasskeyView, len(passkeys))
	for i := range passkeys {
		pk := &passkeys[i]
		views[i] = two_factor_models.PasskeyView{
			ID:           pk.ID,
			CredentialID: pk.CredentialID,
			DeviceName:   pk.DeviceName,
			Transports:   pk.Transports,
			CreatedAt:    pk.CreatedAt,
			UpdatedAt:    pk.UpdatedAt,
		}
	}

	return two_factor_models.GetPasskeysOutput{Passkeys: views}, nil
}
