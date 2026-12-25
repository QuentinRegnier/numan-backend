package redis

import (
	"context"
	"fmt"
	json "github.com/goccy/go-json"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
)

const (
	clusterDatacentersKey = "cluster:datacenters"
	clusterNodesIndexFmt  = "cluster:nodes:%s"
	clusterNodeEntryFmt   = "cluster:node:%s:%s"
)

// RegisterClusterNode enregistre ou renouvelle la fiche d'un nœud dans Redis Core L1 avec un TTL strict.
func RegisterClusterNode(ctx context.Context, datacenter, memberID string, payload any, ttl time.Duration) error {
	client := redisgo.CoreClient()
	if client == nil {
		return numan_error.New("redis client not initialized")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	indexKey := fmt.Sprintf(clusterNodesIndexFmt, datacenter)
	entryKey := fmt.Sprintf(clusterNodeEntryFmt, datacenter, memberID)

	pipe := client.Pipeline()
	pipe.SAdd(ctx, clusterDatacentersKey, datacenter)
	pipe.SAdd(ctx, indexKey, memberID)
	pipe.Set(ctx, entryKey, raw, ttl)
	_, err = pipe.Exec(ctx)
	return err
}

// UnregisterClusterNode retire immédiatement un nœud du registre (appelé au Graceful Shutdown).
func UnregisterClusterNode(ctx context.Context, datacenter, memberID string) error {
	client := redisgo.CoreClient()
	if client == nil {
		return nil
	}
	indexKey := fmt.Sprintf(clusterNodesIndexFmt, datacenter)
	entryKey := fmt.Sprintf(clusterNodeEntryFmt, datacenter, memberID)

	pipe := client.Pipeline()
	pipe.Del(ctx, entryKey)
	pipe.SRem(ctx, indexKey, memberID)
	_, err := pipe.Exec(ctx)
	return err
}

// ListClusterNodePayloads retourne les fiches JSON actives d'un datacenter et purge automatiquement les entrées expirées (Cluster-safe).
func ListClusterNodePayloads(ctx context.Context, datacenter string) ([][]byte, error) {
	client := redisgo.CoreClient()
	if client == nil {
		return nil, numan_error.New("redis client not initialized")
	}
	indexKey := fmt.Sprintf(clusterNodesIndexFmt, datacenter)
	members, err := client.SMembers(ctx, indexKey).Result()
	if err != nil {
		return nil, err
	}
	if len(members) == 0 {
		return nil, nil
	}

	keys := make([]string, len(members))
	for i, m := range members {
		keys[i] = fmt.Sprintf(clusterNodeEntryFmt, datacenter, m)
	}

	values, err := mgetKeysClusterSafe(ctx, client, keys)
	if err != nil {
		return nil, err
	}

	payloads := make([][]byte, 0, len(values))
	var stale []any
	for i, v := range values {
		if v == nil {
			stale = append(stale, members[i])
			continue
		}
		if s, ok := v.(string); ok {
			payloads = append(payloads, []byte(s))
		}
	}

	if len(stale) > 0 {
		if errRem := client.SRem(ctx, indexKey, stale...).Err(); errRem != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepRedis).Operation("srem").Str("index_key", indexKey).Count(len(stale)).Err(errRem).Msg("redis_cluster_stale_nodes_purge_failed")
		}
	}

	return payloads, nil
}

// ListRegisteredDatacenters retourne les identifiants de datacenters enregistrés dans ce Redis.
func ListRegisteredDatacenters(ctx context.Context) ([]string, error) {
	client := redisgo.CoreClient()
	if client == nil {
		return nil, numan_error.New("redis client not initialized")
	}
	return client.SMembers(ctx, clusterDatacentersKey).Result()
}
