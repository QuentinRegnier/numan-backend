package cache_service

import (
	"context"
	json "github.com/goccy/go-json"
	"net/http"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

const (
	variablesOverridesKey = "overrides"
	variablesVersionKey   = "version"
)

// VariablesSyncEvent est l'événement léger diffusé sur le flux Pub/Sub inter-serveurs.
type VariablesSyncEvent struct {
	Version   int64 `json:"version"`
	UpdatedAt int64 `json:"updated_at"`
}

// BindVariablesCacheHooks enregistre les callbacks de rafraîchissement du cache Redis
// et la propagation à chaud des politiques métier (dont BILLING_SUBSCRIPTION_GRACE_PERIOD).
func BindVariablesCacheHooks() {
	variables.SetStandardTTLHook(redis.RefreshStandardTTL)
	variables.SetBillingSubscriptionGracePeriodHook(func(d time.Duration) {
		if err := billing_models.SetSubscriptionGracePeriod(d); err != nil {
			_ = billing_models.SetSubscriptionGracePeriod(0)
			numan_log.Warn(context.Background()).
				Err(err).
				Str("variable", "BILLING_SUBSCRIPTION_GRACE_PERIOD").
				Msg("billing_subscription_grace_period_hook_reset_to_zero")
		}
	})
}

// IsVariablesCacheReady vérifie si le client Redis sous-jacent est prêt.
func IsVariablesCacheReady() bool {
	return redis.IsReady()
}

// LoadDynamicVariablesFromCache récupère de manière atomique l'état de référence des variables personnalisées et leur version depuis Redis.
func LoadDynamicVariablesFromCache(ctx context.Context) (map[string]string, int64, error) {
	overrides, ver, err := redis.DynamicVariables.LoadVariablesStateAtomic(ctx, variablesOverridesKey, variablesVersionKey)
	if err != nil {
		if appErr, ok := numan_error.AsAppError(err); ok {
			// Error already wrapped by LoadVariablesStateAtomic; propagate it without wrapping again.
			return nil, 0, appErr
		}
		return nil, 0, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de charger l'état des variables dynamiques depuis le cache.",
			err,
		)
	}
	return overrides, ver, nil
}

// SaveDynamicVariablesPatchInCache persiste de manière atomique un lot de variables modifiées dans Redis et retourne la nouvelle version.
func SaveDynamicVariablesPatchInCache(ctx context.Context, toSet map[string]string, toDelete []string) (int64, error) {
	ver, err := redis.DynamicVariables.ApplyVariablesPatchAtomic(ctx, variablesOverridesKey, variablesVersionKey, toSet, toDelete)
	if err != nil {
		if appErr, ok := numan_error.AsAppError(err); ok {
			// Error already wrapped by ApplyVariablesPatchAtomic; propagate it without wrapping again.
			return 0, appErr
		}
		return 0, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible d'enregistrer le patch de variables dynamiques dans le cache.",
			err,
		)
	}
	return ver, nil
}

// GetDynamicVariablesRemoteVersion lit en O(1) le numéro de version global des variables dans Redis.
func GetDynamicVariablesRemoteVersion(ctx context.Context) (int64, error) {
	ver, err := redis.DynamicVariables.GetInt64(ctx, variablesVersionKey)
	if err != nil {
		if numan_error.Is(err, redis.ErrNotFound) {
			return 0, nil
		}
		return 0, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de lire la version distante des variables dynamiques depuis le cache.",
			err,
		)
	}
	return ver, nil
}

// PublishDynamicVariablesSync notifie toutes les instances Go d'une mise à jour de configuration via le pattern Claim-Check Flux.
func PublishDynamicVariablesSync(ctx context.Context, event VariablesSyncEvent) error {
	payload, err := json.Marshal(event)
	if err != nil {
		return numan_error.NewInternal(err)
	}
	if err := redis.DynamicVariablesSync.PushFlux(ctx, payload); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de publier l'événement de synchronisation des variables dynamiques.",
			err,
		)
	}
	return nil
}

// SubscribeDynamicVariablesSync ouvre un canal d'écoute sur le flux de synchronisation des variables dynamiques.
func SubscribeDynamicVariablesSync(ctx context.Context) (<-chan []byte, context.CancelFunc) {
	return redis.DynamicVariablesSync.SubscribeFlux(ctx)
}

// ApplyAndBroadcastDynamicVariablesPatch exécute la persistance atomique dans Redis (SaveDynamicVariablesPatchInCache)
// puis diffuse immédiatement l'événement de synchronisation inter-serveurs (PublishDynamicVariablesSync).
func ApplyAndBroadcastDynamicVariablesPatch(ctx context.Context, preparedPatch *variables.PreparedPatch) (int64, error) {
	if !IsVariablesCacheReady() {
		return 0, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Connexion Redis indisponible pour la mise à jour des variables",
			numan_error.New("connexion Redis indisponible"),
		)
	}

	newVersion, errSave := SaveDynamicVariablesPatchInCache(ctx, preparedPatch.ToSet, preparedPatch.ToDelete)
	if errSave != nil {
		// Error already wrapped by SaveDynamicVariablesPatchInCache; propagate it without wrapping again.
		return 0, errSave
	}

	syncEvt := VariablesSyncEvent{
		Version:   newVersion,
		UpdatedAt: domain.NowMillis(),
	}
	if errPub := PublishDynamicVariablesSync(ctx, syncEvt); errPub != nil {
		numan_log.Warn(ctx).Err(errPub).Dep(numan_log.DepRedis).Int64("version", newVersion).Msg("dynamic_variables_pubsub_publish_failed")
	}

	return newVersion, nil
}
