package variables_service

import (
	"context"
	json "github.com/goccy/go-json"
	"sync/atomic"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/variables_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

type cachedVariablesSnapshotJSON struct {
	version int64
	payload []byte
}

var variablesJSONCache atomic.Pointer[cachedVariablesSnapshotJSON]

// InvalidateVariablesJSONCache vide le snapshot JSON pré-sérialisé lors d'une mise à jour ou synchronisation.
func InvalidateVariablesJSONCache() {
	variablesJSONCache.Store(nil)
}

func buildVariablesOutput() variables_models.GetVariablesOutput {
	rawValues, rawDetails, version := variables.GetSnapshot()

	detailsMap := make(map[string]variables_models.VariableDetail, len(rawDetails))
	for k, d := range rawDetails {
		detailsMap[k] = variables_models.VariableDetail{
			Value:        d.Value,
			DefaultValue: d.DefaultValue,
			Type:         d.Type,
			Category:     d.Category,
			IsCustom:     d.IsCustom,
		}
	}

	return variables_models.GetVariablesOutput{
		Version:   version,
		Variables: rawValues,
		Details:   detailsMap,
	}
}

// GetVariables vérifie les droits administrateur, s'assure de la fraîcheur du cache par rapport à Redis,
// et retourne l'intégralité des variables dynamiques avec leurs valeurs actuelles et métadonnées.
func GetVariables(ctx context.Context, callerID int64) (variables_models.GetVariablesOutput, error) {
	// 1. CONTRÔLE D'ACCÈS ZERO-TRUST (Grade Administrateur requis)
	if err := security_service.LeftAdmin(ctx, callerID); err != nil {
		// Error already wrapped by security_service.LeftAdmin; propagate it without wrapping again.
		return variables_models.GetVariablesOutput{}, err
	}

	// 2. VÉRIFICATION DE FRAÎCHEUR AVEC REDIS (Convergence Read-Your-Writes)
	EnsureVariablesFreshness(ctx)

	// 3. LECTURE ATOMIQUE DU SNAPSHOT EN MÉMOIRE
	return buildVariablesOutput(), nil
}

// GetVariablesJSON retourne le snapshot JSON pré-sérialisé des variables dynamiques en zéro-allocation
// sur le chemin chaud (cache atomique indexé par la version globale des variables).
func GetVariablesJSON(ctx context.Context, callerID int64) ([]byte, error) {
	if err := security_service.LeftAdmin(ctx, callerID); err != nil {
		return nil, err
	}

	EnsureVariablesFreshness(ctx)

	currentVersion := variables.GetVersion()
	if cached := variablesJSONCache.Load(); cached != nil && cached.version == currentVersion {
		return cached.payload, nil
	}

	output := buildVariablesOutput()
	raw, err := json.Marshal(output)
	if err != nil {
		return nil, numan_error.NewInternal(err)
	}

	variablesJSONCache.Store(&cachedVariablesSnapshotJSON{
		version: output.Version,
		payload: raw,
	})
	return raw, nil
}
