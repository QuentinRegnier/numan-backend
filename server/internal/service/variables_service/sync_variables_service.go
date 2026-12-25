package variables_service

import (
	"context"
	json "github.com/goccy/go-json"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

const reconciliationInterval = 30 * time.Second

// InitDynamicVariables initialise le système de variables dynamiques au démarrage du serveur.
func InitDynamicVariables(ctx context.Context) {
	cache_service.BindVariablesCacheHooks()

	if !cache_service.IsVariablesCacheReady() {
		numan_log.Warn(ctx).Dep(numan_log.DepRedis).Msg("dynamic_variables_redis_not_ready")
		return
	}

	if err := SyncVariablesFromRedis(ctx); err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Msg("dynamic_variables_initial_sync_failed")
	} else {
		numan_log.Info(ctx).Dep(numan_log.DepRedis).Int64("version", variables.GetVersion()).Msg("dynamic_variables_initial_sync_completed")
	}

	go startVariablesPubSubListener(ctx)
	go startVariablesReconciliationLoop(ctx)
}

// SyncVariablesFromRedis charge de manière atomique le Hash d'overrides et la version depuis le Cache Service
// et met à jour toutes les variables en mémoire locale.
func SyncVariablesFromRedis(ctx context.Context) error {
	readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	overrides, remoteVersion, err := cache_service.LoadDynamicVariablesFromCache(readCtx)
	if err != nil {
		// Error already wrapped by cache_service.LoadDynamicVariablesFromCache; propagate it without wrapping again.
		return err
	}

	if errApply := variables.ApplyRemoteState(overrides, remoteVersion); errApply != nil {
		return numan_error.NewInternal(errApply)
	}
	InvalidateVariablesJSONCache()
	return nil
}

// EnsureVariablesFreshness vérifie en O(1) si la version Redis a évolué par rapport à la mémoire locale
// et déclenche une synchronisation uniquement si nécessaire.
func EnsureVariablesFreshness(ctx context.Context) {
	if !cache_service.IsVariablesCacheReady() {
		return
	}

	checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	remoteVersion, err := cache_service.GetDynamicVariablesRemoteVersion(checkCtx)
	if err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Msg("dynamic_variables_version_check_failed")
		return
	}

	if remoteVersion != variables.GetVersion() {
		if err := SyncVariablesFromRedis(checkCtx); err != nil {
			numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Msg("dynamic_variables_reconciliation_failed")
		}
	}
}

func startVariablesPubSubListener(ctx context.Context) {
	msgChan, cancel := cache_service.SubscribeDynamicVariablesSync(ctx)
	defer cancel()

	numan_log.Info(ctx).Dep(numan_log.DepRedis).Msg("dynamic_variables_pubsub_listener_started")

	for {
		select {
		case <-ctx.Done():
			return
		case payload, ok := <-msgChan:
			if !ok {
				return
			}
			var evt cache_service.VariablesSyncEvent
			if err := json.Unmarshal(payload, &evt); err != nil {
				numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Msg("dynamic_variables_pubsub_event_invalid")
				continue
			}

			if evt.Version <= variables.GetVersion() && evt.Version != 0 {
				continue
			}

			if err := SyncVariablesFromRedis(ctx); err != nil {
				numan_log.Error(ctx).Err(err).Dep(numan_log.DepRedis).Int64("target_version", evt.Version).Msg("dynamic_variables_pubsub_sync_failed")
			} else {
				numan_log.Info(ctx).Dep(numan_log.DepRedis).Int64("version", variables.GetVersion()).Msg("dynamic_variables_updated_via_pubsub")
			}
		}
	}
}

func startVariablesReconciliationLoop(ctx context.Context) {
	ticker := time.NewTicker(reconciliationInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			EnsureVariablesFreshness(ctx)
		}
	}
}
