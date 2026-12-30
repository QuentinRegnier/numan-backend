package redis

import (
	"context"
	"strconv"

	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	goredis "github.com/redis/go-redis/v9"
)

var sIsMemberSameMemberBatchInt64Script = goredis.NewScript(`
local prefix = ARGV[1]
local member = ARGV[2]
local out = {}
for i = 3, #ARGV do
	if redis.call('SISMEMBER', prefix .. ':' .. ARGV[i], member) == 1 then
		out[#out+1] = i - 3
	end
end
return out
`)

// SIsMemberSameMemberBatchInt64 vérifie en lot l'appartenance d'un même membre int64
// dans plusieurs SETs identifiés par `ids` (clé `prefix:id`).
// Retourne une tranche []bool alignée 1:1 avec `ids`.
// Utilise EVALSHA en 1 commande (retour creux des indices trouvés) sur Standalone/Sentinel,
// avec repli systématique vers un pipeline Cluster-safe (slab de clés) en mode Cluster ou si
// le script Lua échoue (ex: FakeRedisServer retournant redis.Nil).
func (c *Collection) SIsMemberSameMemberBatchInt64(ctx context.Context, ids []int64, member int64) ([]bool, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}
	n := len(ids)
	if n == 0 {
		return nil, nil
	}

	memberField := strconv.FormatInt(member, 10)
	if n == 1 {
		ok, err := c.client.SIsMember(ctx, c.KeyInt64(ids[0]), memberField).Result()
		if err != nil {
			return nil, err
		}
		return []bool{ok}, nil
	}

	results := make([]bool, n)

	// Fast-path Standalone/Sentinel : 1 seul EVALSHA (zéro allocation sur résultat creux).
	if n <= defaultBatchChunkSize && !redisgo.IsClusterClient(c.client) {
		args := make([]any, 2+n)
		args[0] = c.Prefix
		args[1] = memberField
		for i, id := range ids {
			args[2+i] = id
		}
		res, errLua := sIsMemberSameMemberBatchInt64Script.Run(ctx, c.client, nil, args...).Slice()
		if errLua == nil {
			for _, rawIdx := range res {
				if idx, ok := rawIdx.(int64); ok && idx >= 0 && int(idx) < n {
					results[idx] = true
				}
			}
			return results, nil
		}
		// Fallback propre vers le pipeline Go sur toute erreur Lua (ex: goredis.Nil sur FakeRedisServer).
	}

	for offset := 0; offset < n; offset += defaultBatchChunkSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := offset + defaultBatchChunkSize
		if end > n {
			end = n
		}
		chunk := ids[offset:end]
		keys := buildInt64KeysSlab(c.Prefix, chunk)

		pipe := c.client.Pipeline()
		cmds := make([]*goredis.BoolCmd, len(chunk))
		for i, k := range keys {
			cmds[i] = pipe.SIsMember(ctx, k, memberField)
		}
		if _, err := pipe.Exec(ctx); err != nil {
			return nil, err
		}
		for i, cmd := range cmds {
			val, err := cmd.Result()
			if err != nil {
				return nil, err
			}
			if val {
				results[offset+i] = true
			}
		}
	}

	return results, nil
}
