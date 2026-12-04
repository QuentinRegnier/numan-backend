package sync_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
)

// ############################################################################
// # SERVICE : DELTA SYNC DES CONVERSATIONS (LEDGER)
// ############################################################################

// GetDeltas interroge le Ledger granulaire SQLite (synchronisé via Redis)
// pour récupérer toutes les conversations ayant subi une mutation depuis le timestamp fourni.
func GetDeltas(ctx context.Context, callerID int64, input sync_models.GetDeltasInput) (sync_models.GetDeltasOutput, error) {
	if callerID <= 0 {
		return sync_models.GetDeltasOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by sync_models.GetDeltasInput.Validate; propagate it without wrapping again.
		return sync_models.GetDeltasOutput{}, err
	}

	// ── ÉTAPE 1 : DÉLÉGATION AU CACHE SERVICE (O(log N)) ────────────────────

	modifiedConversationIDs, errCache := cache_service.GetModifiedConversationIDs(ctx, callerID, input.SinceMs)
	if errCache != nil {
		numan_log.Error(ctx).Err(errCache).Int64("user_id", callerID).Msg("Échec L1 lors de la récupération des deltas de conversation")
		// Error already wrapped by cache_service.GetModifiedConversationIDs; propagate it without wrapping again.
		return sync_models.GetDeltasOutput{}, errCache
	}

	// ── ÉTAPE 2 : PRÉVENTION JSON (SÉCURITÉ NULL) ───────────────────────────

	if modifiedConversationIDs == nil {
		modifiedConversationIDs = make([]int64, 0)
	}

	return sync_models.GetDeltasOutput{
		ModifiedConversationIDs: modifiedConversationIDs,
	}, nil
}
