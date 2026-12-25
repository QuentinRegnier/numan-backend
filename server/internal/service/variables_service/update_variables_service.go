package variables_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/variables_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// UpdateVariables valide un lot partiel de variables, délègue au Cache Service la persistance atomique Redis
// et la diffusion Pub/Sub, puis actualise la mémoire locale.
func UpdateVariables(
	ctx context.Context,
	callerID int64,
	input variables_models.UpdateVariablesInput,
) (variables_models.UpdateVariablesOutput, error) {
	// 1. CONTRÔLE D'ACCÈS ZERO-TRUST (Grade Administrateur requis)
	if err := security_service.LeftAdmin(ctx, callerID); err != nil {
		// Error already wrapped by security_service.LeftAdmin; propagate it without wrapping again.
		return variables_models.UpdateVariablesOutput{}, err
	}

	// 2. PHASE 1 : VALIDATION STRICTE EN MÉMOIRE (Zéro effet de bord si une clé ou un type est invalide)
	preparedPatch, errValidation := variables.ValidateAndPreparePatch(input)
	if errValidation != nil {
		// Error already wrapped by variables.ValidateAndPreparePatch; propagate it without wrapping again.
		return variables_models.UpdateVariablesOutput{}, errValidation
	}

	// 3. PHASE 2 : PERSISTANCE ATOMIQUE REDIS + DIFFUSION PUB/SUB VIA LE CACHE SERVICE
	newVersion, errCache := cache_service.ApplyAndBroadcastDynamicVariablesPatch(ctx, preparedPatch)
	if errCache != nil {
		// Error already wrapped by cache_service.ApplyAndBroadcastDynamicVariablesPatch; propagate it without wrapping again.
		return variables_models.UpdateVariablesOutput{}, errCache
	}

	// 4. MISE À JOUR LOCALE COHÉRENTE
	if errSync := SyncVariablesFromRedis(ctx); errSync != nil {
		numan_log.Warn(ctx).Err(errSync).Dep(numan_log.DepRedis).Int64("admin_id", callerID).Int64("version", newVersion).Msg("dynamic_variables_resync_after_write_failed")
		variables.ApplyPreparedPatchInMemory(preparedPatch, newVersion)
		InvalidateVariablesJSONCache()
	}

	// 5. JOURNALISATION D'AUDIT SÉCURISÉE
	modifiedKeys := make([]string, 0, len(preparedPatch.Changes))
	for _, ch := range preparedPatch.Changes {
		modifiedKeys = append(modifiedKeys, ch.CanonicalName)
	}
	numan_log.Info(ctx).
		Int64("admin_id", callerID).
		Int64("version", newVersion).
		Interface("modified_keys", modifiedKeys).
		Action(numan_log.ActionUpdate).
		Msg("dynamic_variables_updated")

	return variables_models.UpdateVariablesOutput{
		Message:          "Variables mises à jour et synchronisées avec succès.",
		Version:          newVersion,
		UpdatedVariables: preparedPatch.Updated,
	}, nil
}
