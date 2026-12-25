package redis

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	goredis "github.com/redis/go-redis/v9"
)

// CFExists vérifie l'appartenance d'un élément dans un Cuckoo Filter RedisBloom.
func (c *Collection) CFExists(ctx context.Context, id any, item any) (bool, error) {
	if err := c.checkReady(); err != nil {
		return false, err
	}
	return c.client.Do(ctx, "CF.EXISTS", c.Key(id), item).Bool()
}

// CFAdd insère un élément dans un Cuckoo Filter RedisBloom.
func (c *Collection) CFAdd(ctx context.Context, id any, item any) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	return c.client.Do(ctx, "CF.ADD", c.Key(id), item).Err()
}

// CFAddInt64WithRefreshTTL insère un seul élément int64 et rafraîchit le TTL en 1 seul RTT (Pipeline),
// sans allocation de slice []any ni boxing de la clé.
func (c *Collection) CFAddInt64WithRefreshTTL(ctx context.Context, id int64, item int64) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	key := c.KeyInt64(id)
	if c.DefaultTTL <= 0 {
		return c.client.Do(ctx, "CF.ADD", key, item).Err()
	}
	pipe := c.client.Pipeline()
	pipe.Do(ctx, "CF.ADD", key, item)
	pipe.Expire(ctx, key, c.DefaultTTL)
	_, err := pipe.Exec(ctx)
	return err
}

// CFReserve initialise un Cuckoo Filter dans Redis avec la capacité et les paramètres configurés.
func (c *Collection) CFReserve(ctx context.Context, id any, capacity int) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	if capacity <= 0 {
		capacity = variables.UserRecoCuckooCapacity
	}
	key := c.Key(id)
	err := c.client.Do(
		ctx,
		"CF.RESERVE",
		key,
		capacity,
		"BUCKETSIZE",
		variables.UserRecoCuckooBucketSize,
		"MAXITERATIONS",
		variables.UserRecoCuckooMaxIterations,
		"EXPANSION",
		variables.UserRecoCuckooExpansionFactor,
	).Err()
	if err != nil {
		return err
	}
	if c.DefaultTTL > 0 {
		if errExp := c.client.Expire(ctx, key, c.DefaultTTL).Err(); errExp != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepRedis).Collection(c.Prefix).Operation("expire").Str("key", key).Err(errExp).Msg("redis_cf_reserve_ttl_failed")
		}
	}
	return nil
}

// CFAddItems insère un lot d'éléments dans un Cuckoo Filter par lots bornés via Pipeline.
func (c *Collection) CFAddItems(ctx context.Context, id any, items []any) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}
	key := c.Key(id)

	for start := 0; start < len(items); start += defaultBatchChunkSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := start + defaultBatchChunkSize
		if end > len(items) {
			end = len(items)
		}
		chunk := items[start:end]

		pipe := c.client.Pipeline()
		for _, it := range chunk {
			pipe.Do(ctx, "CF.ADD", key, it)
		}
		if end == len(items) && c.DefaultTTL > 0 {
			pipe.Expire(ctx, key, c.DefaultTTL)
		}
		if _, err := pipe.Exec(ctx); err != nil {
			return err
		}
	}
	return nil
}

// CFExistsMany vérifie en lots bornés quels candidats sont présents dans le Cuckoo Filter.
// Utilise prioritairement la commande native CF.MEXISTS (1 seule commande pour tout le lot)
// avec fallback automatique en pipeline CF.EXISTS si le serveur ne supporte pas CF.MEXISTS (ex: miniredis).
func (c *Collection) CFExistsMany(ctx context.Context, id any, items []int64) (map[int64]bool, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}
	res := make(map[int64]bool, len(items))
	if len(items) == 0 {
		return res, nil
	}
	key := c.Key(id)

	// Fast-path : CF.MEXISTS (1 commande par chunk au lieu de len(chunk) commandes CF.EXISTS).
	args := make([]any, 2+defaultBatchChunkSize)
	args[0] = "CF.MEXISTS"
	args[1] = key
	mexistsSupported := true

	for start := 0; start < len(items); start += defaultBatchChunkSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := start + defaultBatchChunkSize
		if end > len(items) {
			end = len(items)
		}
		chunk := items[start:end]
		for i, item := range chunk {
			args[2+i] = item
		}

		vals, err := c.client.Do(ctx, args[:2+len(chunk)]...).Slice()
		if err != nil {
			if numan_error.Is(err, goredis.Nil) {
				continue
			}
			mexistsSupported = false
			break
		}
		for i, v := range vals {
			if i >= len(chunk) {
				break
			}
			switch b := v.(type) {
			case int64:
				if b != 0 {
					res[chunk[i]] = true
				}
			case bool:
				if b {
					res[chunk[i]] = true
				}
			}
		}
	}
	if mexistsSupported {
		return res, nil
	}

	// Fallback pipeline CF.EXISTS (compatibilité miniredis / anciens serveurs).
	clear(res)
	for start := 0; start < len(items); start += defaultBatchChunkSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := start + defaultBatchChunkSize
		if end > len(items) {
			end = len(items)
		}
		chunk := items[start:end]

		pipe := c.client.Pipeline()
		cmds := make([]*goredis.Cmd, len(chunk))
		for i, item := range chunk {
			cmds[i] = pipe.Do(ctx, "CF.EXISTS", key, item)
		}
		_, err := pipe.Exec(ctx)
		if err != nil && !numan_error.Is(err, goredis.Nil) {
			return nil, err
		}
		for i, cmd := range cmds {
			exists, errBool := cmd.Bool()
			if errBool == nil && exists {
				res[chunk[i]] = true
			}
		}
	}
	return res, nil
}
