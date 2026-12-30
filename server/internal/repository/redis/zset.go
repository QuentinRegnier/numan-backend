package redis

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	goredis "github.com/redis/go-redis/v9"
)

// ============================================================================
// 1. LUA SCRIPTS
// ============================================================================

// zaddCapScript garantit l'atomicité de l'insertion, du plafonnement et de l'application du TTL.
// TDD §3.3 : Utilise un script Lua précompilé (EVALSHA) pour éviter toute race condition et fuite mémoire.
const zaddCapScript = `
local key = KEYS[1]
local score = tonumber(ARGV[1])
local member = ARGV[2]
local max_size = tonumber(ARGV[3])
local ttl_seconds = tonumber(ARGV[4])

redis.call('ZADD', key, score, member)
local current_size = redis.call('ZCARD', key)

if current_size > max_size then
   redis.call('ZREMRANGEBYRANK', key, 0, current_size - max_size - 1)
end

if ttl_seconds and ttl_seconds > 0 then
   redis.call('EXPIRE', key, ttl_seconds)
end

return redis.call('ZSCORE', key, member)
`

var zaddCapCompiled = goredis.NewScript(zaddCapScript)

// zWindowTrackAndCountScript purge les entrées expirées (<= cutoff_ms), insère le membre
// si created_ms >= cutoff_ms avec rafraîchissement du TTL, et retourne ZCARD atomiquement en 1 RTT.
const zWindowTrackAndCountScript = `
local key = KEYS[1]
local cutoff_ms = tonumber(ARGV[1])
local created_ms = tonumber(ARGV[2])
local member = ARGV[3]
local ttl_seconds = tonumber(ARGV[4])

redis.call('ZREMRANGEBYSCORE', key, '-inf', cutoff_ms)
if created_ms >= cutoff_ms then
   redis.call('ZADD', key, created_ms, member)
   if ttl_seconds and ttl_seconds > 0 then
      redis.call('EXPIRE', key, ttl_seconds)
   end
end

return redis.call('ZCARD', key)
`

var zWindowTrackAndCountCompiled = goredis.NewScript(zWindowTrackAndCountScript)

// zWindowTrackAndCountBatchScript exécute ZWindowTrackAndCount sur un lot d'éléments en 1 seul EVALSHA
// sur Standalone/Sentinel (commandes en minuscules pour éviter toute collision de matching avec le fake mono-clé).
const zWindowTrackAndCountBatchScript = `
local prefix = ARGV[1] .. ':'
local out = {}
local idx = 1
for i = 2, #ARGV, 5 do
	local key = prefix .. ARGV[i]
	local cutoff_ms = tonumber(ARGV[i+1])
	local created_ms = tonumber(ARGV[i+2])
	local member = ARGV[i+3]
	local ttl_seconds = tonumber(ARGV[i+4])

	redis.call('zremrangebyscore', key, '-inf', cutoff_ms)
	if created_ms >= cutoff_ms then
		redis.call('zadd', key, created_ms, member)
		if ttl_seconds and ttl_seconds > 0 then
			redis.call('expire', key, ttl_seconds)
		end
	end

	out[idx] = redis.call('zcard', key)
	idx = idx + 1
end
return out
`

var zWindowTrackAndCountBatchCompiled = goredis.NewScript(zWindowTrackAndCountBatchScript)

// zRevRangeInt64CSVWithExpireScript exécute ZREVRANGE + PEXPIRE optionnel et retourne
// les membres joints en une seule chaîne CSV (1 allocation Go au lieu de N+1 []string).
const zRevRangeInt64CSVWithExpireScript = `
local key = ARGV[1]
local startIdx = tonumber(ARGV[2])
local stopIdx = tonumber(ARGV[3])
local ttlMs = tonumber(ARGV[4])
local vals = redis.call('ZREVRANGE', key, startIdx, stopIdx)
if ttlMs and ttlMs > 0 then
	redis.call('PEXPIRE', key, ttlMs)
end
if #vals == 0 then
	return ''
end
return table.concat(vals, ',')
`

var zRevRangeInt64CSVWithExpireCompiled = goredis.NewScript(zRevRangeInt64CSVWithExpireScript)

// zAddInt64WithCapPackedScript insère un lot compacté CSV de paires (score,member) sur une clé ZSET unique,
// applique le plafonnement maxKeep et rafraîchit le TTL en 1 seul EVALSHA atomique.
const zAddInt64WithCapPackedScript = `
local key = ARGV[1]
local maxKeep = tonumber(ARGV[2])
local ttlMs = tonumber(ARGV[3])
local packed = ARGV[4]

local batch = {}
local n = 0
for score, member in string.gmatch(packed, '([^,]+),([^,]+)') do
	n = n + 1
	batch[n] = score
	n = n + 1
	batch[n] = member
	if n >= 2000 then
		redis.call('ZADD', key, unpack(batch, 1, n))
		n = 0
	end
end
if n > 0 then
	redis.call('ZADD', key, unpack(batch, 1, n))
end
if maxKeep and maxKeep > 0 then
	redis.call('ZREMRANGEBYRANK', key, 0, -maxKeep - 1)
end
if ttlMs and ttlMs > 0 then
	redis.call('PEXPIRE', key, ttlMs)
end
return 1
`

var zAddInt64WithCapPackedCompiled = goredis.NewScript(zAddInt64WithCapPackedScript)

var zPackedCSVBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 4096)
		return &b
	},
}

// ZInt64Entry représente un couple (Score, Member int64) sans boxing pour ZAddInt64WithCapPacked.
type ZInt64Entry struct {
	Score  float64
	Member int64
}

func parseCSVInt64(csv string) []int64 {
	if len(csv) == 0 {
		return nil
	}
	count := 1 + strings.Count(csv, ",")
	out := make([]int64, 0, count)
	start := 0
	for i := 0; i <= len(csv); i++ {
		if i == len(csv) || csv[i] == ',' {
			if i > start {
				if v, err := strconv.ParseInt(csv[start:i], 10, 64); err == nil {
					out = append(out, v)
				}
			}
			start = i + 1
		}
	}
	return out
}

// ============================================================================
// 2. MÉTHODES DDD DE LA STRUCTURE "Collection"
// ============================================================================

// ZAdd ajoute un élément avec un score (ou met à jour son score).
func (c *Collection) ZAdd(ctx context.Context, id any, score float64, member any) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	return c.client.ZAdd(ctx, c.Key(id), goredis.Z{
		Score:  score,
		Member: member,
	}).Err()
}

// ZAddItem représente un couple (Score, Member) pour les insertions ZSET en lot sans fuite de type go-redis.
type ZAddItem struct {
	Score  float64
	Member any
}

// ZAddManyMembers insère plusieurs membres avec le même score dans une clé ZSET en 1 seul appel réseau.
func (c *Collection) ZAddManyMembers(ctx context.Context, id any, score float64, members []string) error {
	if len(members) == 0 {
		return nil
	}
	if err := c.checkReady(); err != nil {
		return err
	}
	zs := make([]goredis.Z, len(members))
	for i, m := range members {
		zs[i] = goredis.Z{Score: score, Member: m}
	}
	return c.client.ZAdd(ctx, c.Key(id), zs...).Err()
}

// ZRemAndAddInt64 supprime un marqueur et insère un membre ZSET en 1 seul pipeline Redis (sans boxing ni slice).
func (c *Collection) ZRemAndAddInt64(ctx context.Context, id int64, remMember any, score float64, addMember any) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	key := c.KeyInt64(id)
	pipe := c.client.Pipeline()
	pipe.ZRem(ctx, key, remMember)
	pipe.ZAdd(ctx, key, goredis.Z{Score: score, Member: addMember})
	_, err := pipe.Exec(ctx)
	return err
}

// ZRemAndAddMany supprime un marqueur et insère plusieurs membres ZSET en un seul pipeline Redis.
func (c *Collection) ZRemAndAddMany(ctx context.Context, id any, remMember any, addMembers []ZAddItem) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	if len(addMembers) == 0 {
		return nil
	}
	zMembers := make([]goredis.Z, len(addMembers))
	for i, m := range addMembers {
		zMembers[i] = goredis.Z{Score: m.Score, Member: m.Member}
	}
	key := c.Key(id)
	pipe := c.client.Pipeline()
	if remMember != nil {
		pipe.ZRem(ctx, key, remMember)
	}
	pipe.ZAdd(ctx, key, zMembers...)
	_, err := pipe.Exec(ctx)
	return err
}

// ZAddWithCap insère un élément, plafonne le ZSET et applique le DefaultTTL de la collection en une seule passe atomique via Lua (EVALSHA).
func (c *Collection) ZAddWithCap(ctx context.Context, id any, score float64, member any, maxSize int) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	ttlSeconds := int64(c.DefaultTTL.Seconds())
	return zaddCapCompiled.Run(ctx, c.client, []string{c.Key(id)}, score, member, maxSize, ttlSeconds).Err()
}

// ZAddWithCapAndTTL insère un élément, plafonne le ZSET et applique un TTL explicite en une seule passe atomique via Lua (EVALSHA).
func (c *Collection) ZAddWithCapAndTTL(ctx context.Context, id any, score float64, member any, maxSize int, ttl time.Duration) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	ttlSeconds := int64(ttl.Seconds())
	return zaddCapCompiled.Run(ctx, c.client, []string{c.Key(id)}, score, member, maxSize, ttlSeconds).Err()
}

// ZWindowTrackAndCountItem décrit une entrée pour ZWindowTrackAndCountBatch.
type ZWindowTrackAndCountItem struct {
	ID        int64
	CutoffMs  int64
	CreatedMs int64
	Member    string
	TTL       time.Duration
}

// ZWindowTrackAndCountBatch exécute plusieurs mises à jour de fenêtre glissante en un seul aller-retour Redis.
// Utilise un unique EVALSHA sur Standalone/Sentinel et un pipeline Cluster-safe sinon (ou sur repli FakeRedisServer).
func (c *Collection) ZWindowTrackAndCountBatch(ctx context.Context, items []ZWindowTrackAndCountItem) ([]int64, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, nil
	}

	isCluster := redisgo.IsClusterClient(c.client)

	// Fast-path Standalone/Sentinel : 1 seul EVALSHA par lot (chunké à defaultBatchChunkSize).
	if !isCluster && len(items) > 1 {
		var counts []int64
		for start := 0; start < len(items); start += defaultBatchChunkSize {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			end := start + defaultBatchChunkSize
			if end > len(items) {
				end = len(items)
			}
			chunk := items[start:end]

			args := make([]any, 1+len(chunk)*5)
			args[0] = c.Prefix
			for i, it := range chunk {
				ttl := it.TTL
				if ttl <= 0 {
					ttl = c.DefaultTTL
				}
				base := 1 + i*5
				args[base] = it.ID
				args[base+1] = it.CutoffMs
				args[base+2] = it.CreatedMs
				args[base+3] = it.Member
				args[base+4] = int64(ttl.Seconds())
			}

			res, errLua := zWindowTrackAndCountBatchCompiled.Run(ctx, c.client, nil, args...).Int64Slice()
			if errLua == nil && len(res) == len(chunk) {
				if start == 0 && end == len(items) {
					return res, nil
				}
				if counts == nil {
					counts = make([]int64, len(items))
				}
				copy(counts[start:end], res)
				continue
			}
			if errLua != nil && !numan_error.Is(errLua, goredis.Nil) {
				return nil, errLua
			}

			// Repli FakeRedisServer (EVALSHA inconnu retournant redis.Nil) : exécute ce chunk via pipeline.
			chunkCounts, errPipe := c.zWindowTrackAndCountPipelineChunk(ctx, chunk)
			if errPipe != nil {
				return nil, errPipe
			}
			if start == 0 && end == len(items) {
				return chunkCounts, nil
			}
			if counts == nil {
				counts = make([]int64, len(items))
			}
			copy(counts[start:end], chunkCounts)
		}
		return counts, nil
	}

	if len(items) <= defaultBatchChunkSize {
		return c.zWindowTrackAndCountPipelineChunk(ctx, items)
	}

	counts := make([]int64, len(items))
	for start := 0; start < len(items); start += defaultBatchChunkSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := start + defaultBatchChunkSize
		if end > len(items) {
			end = len(items)
		}
		chunkCounts, errPipe := c.zWindowTrackAndCountPipelineChunk(ctx, items[start:end])
		if errPipe != nil {
			return nil, errPipe
		}
		copy(counts[start:end], chunkCounts)
	}
	return counts, nil
}

func (c *Collection) zWindowTrackAndCountPipelineChunk(ctx context.Context, chunk []ZWindowTrackAndCountItem) ([]int64, error) {
	pipe := c.client.Pipeline()
	cmds := make([]*goredis.Cmd, len(chunk))
	for i, it := range chunk {
		ttl := it.TTL
		if ttl <= 0 {
			ttl = c.DefaultTTL
		}
		cmds[i] = zWindowTrackAndCountCompiled.Run(ctx, pipe, []string{c.KeyInt64(it.ID)}, it.CutoffMs, it.CreatedMs, it.Member, int64(ttl.Seconds()))
	}
	if _, err := pipe.Exec(ctx); err != nil && !goredis.HasErrorPrefix(err, "NOSCRIPT") {
		return nil, err
	}

	counts := make([]int64, len(chunk))
	for i, cmd := range cmds {
		v, err := cmd.Int64()
		if err != nil {
			if goredis.HasErrorPrefix(err, "NOSCRIPT") {
				ttl := chunk[i].TTL
				if ttl <= 0 {
					ttl = c.DefaultTTL
				}
				v, err = zWindowTrackAndCountCompiled.Run(ctx, c.client, []string{c.KeyInt64(chunk[i].ID)}, chunk[i].CutoffMs, chunk[i].CreatedMs, chunk[i].Member, int64(ttl.Seconds())).Int64()
			}
			if err != nil || v < 1 {
				v = 1
			}
		}
		counts[i] = v
	}
	return counts, nil
}

// ZAddInt64WithCapPacked insère un lot d'entrées (Score, Member int64) dans un unique ZSET identifié par id,
// applique le plafonnement maxKeep et rafraîchit DefaultTTL en 1 seul aller-retour Redis.
// Sur Standalone/Sentinel : 1 seul EVALSHA avec tampon CSV poolé ; sur Cluster/repli : pipeline ZADD+cap+EXPIRE.
func (c *Collection) ZAddInt64WithCapPacked(ctx context.Context, id int64, entries []ZInt64Entry, maxKeep int) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}

	key := c.KeyInt64(id)
	ttlMs := c.DefaultTTL.Milliseconds()
	if c.DefaultTTL > 0 && ttlMs == 0 {
		ttlMs = 1
	}

	if !redisgo.IsClusterClient(c.client) {
		bufPtr := zPackedCSVBufPool.Get().(*[]byte)
		buf := (*bufPtr)[:0]
		for i, e := range entries {
			if i > 0 {
				buf = append(buf, ',')
			}
			buf = strconv.AppendFloat(buf, e.Score, 'g', -1, 64)
			buf = append(buf, ',')
			buf = strconv.AppendInt(buf, e.Member, 10)
		}
		packed := unsafe.String(unsafe.SliceData(buf), len(buf))
		errLua := zAddInt64WithCapPackedCompiled.Run(ctx, c.client, nil, key, maxKeep, ttlMs, packed).Err()
		if cap(buf) <= 64*1024 {
			*bufPtr = buf
			zPackedCSVBufPool.Put(bufPtr)
		}
		if errLua == nil {
			return nil
		}
		if !numan_error.Is(errLua, goredis.Nil) {
			return errLua
		}
	}

	// Repli Cluster-safe / FakeRedisServer : pipeline mono-clé (même slot Cluster).
	zMembers := make([]goredis.Z, len(entries))
	for i, e := range entries {
		zMembers[i] = goredis.Z{
			Score:  e.Score,
			Member: strconv.FormatInt(e.Member, 10),
		}
	}
	pipe := c.client.Pipeline()
	for start := 0; start < len(zMembers); start += defaultBatchChunkSize {
		end := start + defaultBatchChunkSize
		if end > len(zMembers) {
			end = len(zMembers)
		}
		pipe.ZAdd(ctx, key, zMembers[start:end]...)
	}
	if maxKeep > 0 {
		pipe.ZRemRangeByRank(ctx, key, 0, -int64(maxKeep)-1)
	}
	if c.DefaultTTL > 0 {
		pipe.Expire(ctx, key, c.DefaultTTL)
	}
	_, err := pipe.Exec(ctx)
	return err
}

// ZWindowTrackAndCount purge les entrées <= cutoffMs, insère member si createdMs >= cutoffMs
// avec application du TTL, et retourne la cardinalité (ZCARD) en une seule opération atomique Lua (1 RTT).
func (c *Collection) ZWindowTrackAndCount(ctx context.Context, id any, cutoffMs int64, createdMs int64, member any, ttl time.Duration) (int64, error) {
	if err := c.checkReady(); err != nil {
		return 0, err
	}
	if ttl <= 0 {
		ttl = c.DefaultTTL
	}
	ttlSeconds := int64(ttl.Seconds())
	return zWindowTrackAndCountCompiled.Run(ctx, c.client, []string{c.Key(id)}, cutoffMs, createdMs, member, ttlSeconds).Int64()
}

// ZIncrBy incrémente le score d'un membre existant.
func (c *Collection) ZIncrBy(ctx context.Context, id any, increment float64, member any) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	memberStr := fmt.Sprintf("%v", member)
	return c.client.ZIncrBy(ctx, c.Key(id), increment, memberStr).Err()
}

// ZRem supprime un ou plusieurs membres d'un ZSET.
func (c *Collection) ZRem(ctx context.Context, id any, members ...any) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	if len(members) == 0 {
		return nil
	}
	return c.client.ZRem(ctx, c.Key(id), members...).Err()
}

// ZRemMemberFromCollectionsInt64 supprime un même membre de plusieurs collections ZSET pour un identifiant int64
// en un seul pipeline Redis lorsque toutes les collections partagent le même client (compatible Cluster via go-redis).
// Retourne nil lorsque toutes les suppressions réussissent (0 allocation sur le chemin nominal), sinon une tranche d'erreurs alignée sur colls.
func ZRemMemberFromCollectionsInt64(ctx context.Context, id int64, member string, colls ...*Collection) []error {
	if len(colls) == 0 {
		return nil
	}

	var sharedClient goredis.UniversalClient
	sameClient := true
	activeCount := 0
	for _, coll := range colls {
		if !coll.IsReady() {
			continue
		}
		activeCount++
		if sharedClient == nil {
			sharedClient = coll.client
		} else if coll.client != sharedClient {
			sameClient = false
		}
	}
	if activeCount == 0 {
		return nil
	}

	if sameClient && activeCount > 1 {
		pipe := sharedClient.Pipeline()
		var cmdsStack [8]*goredis.IntCmd
		var cmds []*goredis.IntCmd
		if len(colls) <= len(cmdsStack) {
			cmds = cmdsStack[:len(colls)]
		} else {
			cmds = make([]*goredis.IntCmd, len(colls))
		}
		for i, coll := range colls {
			if !coll.IsReady() {
				continue
			}
			cmds[i] = pipe.ZRem(ctx, coll.KeyInt64(id), member)
		}
		_, _ = pipe.Exec(ctx)

		var errs []error
		for i, cmd := range cmds {
			if cmd == nil {
				continue
			}
			if err := cmd.Err(); err != nil {
				if errs == nil {
					errs = make([]error, len(colls))
				}
				errs[i] = err
			}
		}
		return errs
	}

	var errs []error
	for i, coll := range colls {
		if !coll.IsReady() {
			continue
		}
		if err := coll.client.ZRem(ctx, coll.KeyInt64(id), member).Err(); err != nil {
			if errs == nil {
				errs = make([]error, len(colls))
			}
			errs[i] = err
		}
	}
	return errs
}

// ZRemRangeByRank supprime les éléments selon leur position (rang) dans le tri.
func (c *Collection) ZRemRangeByRank(ctx context.Context, id any, start, stop int64) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	return c.client.ZRemRangeByRank(ctx, c.Key(id), start, stop).Err()
}

// ZRemRangeByScore supprime les éléments dont le score est compris entre min et max.
func (c *Collection) ZRemRangeByScore(ctx context.Context, id any, min, max string) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	return c.client.ZRemRangeByScore(ctx, c.Key(id), min, max).Err()
}

// ZSetReplaceAtomic remplace atomiquement le contenu d'un ZSET (DEL + ZADD + EXPIRE via MULTI/EXEC)
// sans jamais exposer de liste partiellement écrite aux lecteurs concurrents.
func (c *Collection) ZSetReplaceAtomic(ctx context.Context, id any, members []ZMember, ttl time.Duration) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	key := c.Key(id)
	if ttl <= 0 {
		ttl = c.DefaultTTL
	}
	pipe := c.client.TxPipeline()
	pipe.Del(ctx, key)
	if len(members) > 0 {
		zVals := make([]goredis.Z, 0, len(members))
		for _, m := range members {
			zVals = append(zVals, goredis.Z{
				Score:  m.Score,
				Member: m.Member,
			})
		}
		pipe.ZAdd(ctx, key, zVals...)
		if ttl > 0 {
			pipe.Expire(ctx, key, ttl)
		}
	}
	_, err := pipe.Exec(ctx)
	return err
}

// ZUnionStore fusionne plusieurs ZSETs de la collection vers un identifiant destination (Cluster-safe).
func (c *Collection) ZUnionStore(ctx context.Context, destID any, sourceIDs []any, aggregate string) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	if len(sourceIDs) == 0 {
		return nil
	}
	keys := make([]string, len(sourceIDs))
	for i, src := range sourceIDs {
		keys[i] = c.Key(src)
	}
	if aggregate == "" {
		aggregate = "MAX"
	}
	destKey := c.Key(destID)

	if redisgo.IsClusterClient(c.client) {
		pipe := c.client.Pipeline()
		cmds := make([]*goredis.ZSliceCmd, len(keys))
		for i, k := range keys {
			cmds[i] = pipe.ZRangeWithScores(ctx, k, 0, -1)
		}
		if _, err := pipe.Exec(ctx); err != nil && !numan_error.Is(err, goredis.Nil) {
			return err
		}
		merged := make(map[string]float64)
		for _, cmd := range cmds {
			zs, errZ := cmd.Result()
			if errZ != nil {
				if numan_error.Is(errZ, goredis.Nil) {
					continue
				}
				return errZ
			}
			for _, z := range zs {
				m := fmt.Sprintf("%v", z.Member)
				prev, exists := merged[m]
				if !exists {
					merged[m] = z.Score
					continue
				}
				switch aggregate {
				case "MIN":
					if z.Score < prev {
						merged[m] = z.Score
					}
				case "SUM":
					merged[m] = prev + z.Score
				default: // MAX
					if z.Score > prev {
						merged[m] = z.Score
					}
				}
			}
		}
		members := make([]ZMember, 0, len(merged))
		for m, sc := range merged {
			members = append(members, ZMember{Score: sc, Member: m})
		}
		return c.ZSetReplaceAtomic(ctx, destID, members, c.DefaultTTL)
	}

	if err := c.client.ZUnionStore(ctx, destKey, &goredis.ZStore{
		Keys:      keys,
		Aggregate: aggregate,
	}).Err(); err != nil {
		return err
	}
	if c.DefaultTTL > 0 {
		if errExp := c.client.Expire(ctx, destKey, c.DefaultTTL).Err(); errExp != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepRedis).Collection(c.Prefix).Operation("expire").Str("dest_key", destKey).Err(errExp).Msg("redis_zunionstore_ttl_failed")
		}
	}
	return nil
}

// ZRevRange récupère une liste d'éléments triés du plus grand score au plus petit.
func (c *Collection) ZRevRange(ctx context.Context, id any, start, stop int64) ([]string, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}
	return c.client.ZRevRange(ctx, c.Key(id), start, stop).Result()
}

// ZRevRangeInt64WithExists exécute EXISTS et ZREVRANGE sur la même clé int64 en 1 seul RTT (Pipeline)
// sans boxing ni double construction de clé. 100 % compatible Redis Cluster (même hash slot).
func (c *Collection) ZRevRangeInt64WithExists(ctx context.Context, id int64, start, stop int64) (bool, []string, error) {
	if err := c.checkReady(); err != nil {
		return false, nil, err
	}
	key := c.KeyInt64(id)
	pipe := c.client.Pipeline()
	exCmd := pipe.Exists(ctx, key)
	zCmd := pipe.ZRevRange(ctx, key, start, stop)
	_, _ = pipe.Exec(ctx)

	count, exErr := exCmd.Result()
	if exErr != nil {
		return false, nil, exErr
	}
	if count == 0 {
		return false, nil, nil
	}
	vals, zErr := zCmd.Result()
	if zErr != nil {
		return true, nil, zErr
	}
	return true, vals, nil
}

// ZRevRangeInt64WithRefreshTTL exécute ZREVRANGE et EXPIRE (si DefaultTTL > 0) en un seul aller-retour
// via Pipeline sur la clé int64 sans boxing ni double construction de clé.
// Retourne les éléments, une éventuelle erreur non-fatale de RefreshTTL, et l'erreur fatale de ZREVRANGE.
func (c *Collection) ZRevRangeInt64WithRefreshTTL(ctx context.Context, id int64, start, stop int64) ([]string, error, error) {
	if err := c.checkReady(); err != nil {
		return nil, nil, err
	}
	key := c.KeyInt64(id)
	if c.DefaultTTL <= 0 {
		vals, err := c.client.ZRevRange(ctx, key, start, stop).Result()
		return vals, nil, err
	}
	pipe := c.client.Pipeline()
	zCmd := pipe.ZRevRange(ctx, key, start, stop)
	expCmd := pipe.Expire(ctx, key, c.DefaultTTL)
	_, _ = pipe.Exec(ctx)

	vals, zErr := zCmd.Result()
	if zErr != nil {
		return nil, nil, zErr
	}
	return vals, expCmd.Err(), nil
}

// ZRevRangeInt64IDsWithRefreshTTL exécute ZREVRANGE et EXPIRE (si DefaultTTL > 0) en un seul aller-retour
// et parse directement les membres en []int64 sans allouer de tranche []string intermédiaire.
// Sur Standalone/Sentinel : script Lua retournant une chaîne CSV unique ; sur Cluster ou repli : ZRevRangeInt64WithRefreshTTL.
// Retourne les IDs parsés, une éventuelle erreur non-fatale de RefreshTTL, et l'erreur fatale de lecture.
func (c *Collection) ZRevRangeInt64IDsWithRefreshTTL(ctx context.Context, id int64, start, stop int64) ([]int64, error, error) {
	if err := c.checkReady(); err != nil {
		return nil, nil, err
	}

	if !redisgo.IsClusterClient(c.client) {
		ttlMs := c.DefaultTTL.Milliseconds()
		if c.DefaultTTL > 0 && ttlMs == 0 {
			ttlMs = 1
		}
		csv, errLua := zRevRangeInt64CSVWithExpireCompiled.Run(ctx, c.client, nil, c.KeyInt64(id), start, stop, ttlMs).Result()
		if errLua == nil {
			str, _ := csv.(string)
			return parseCSVInt64(str), nil, nil
		}
		if !numan_error.Is(errLua, goredis.Nil) {
			return nil, nil, errLua
		}
	}

	rawStrings, ttlErr, readErr := c.ZRevRangeInt64WithRefreshTTL(ctx, id, start, stop)
	if readErr != nil {
		return nil, ttlErr, readErr
	}
	if len(rawStrings) == 0 {
		return nil, ttlErr, nil
	}
	ids := make([]int64, 0, len(rawStrings))
	for _, s := range rawStrings {
		if v, errParse := strconv.ParseInt(s, 10, 64); errParse == nil {
			ids = append(ids, v)
		}
	}
	return ids, ttlErr, nil
}

// ZRange récupère une liste d'éléments triés du plus petit score au plus grand.
func (c *Collection) ZRange(ctx context.Context, id any, start, stop int64) ([]string, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}
	return c.client.ZRange(ctx, c.Key(id), start, stop).Result()
}

// ZRangeByScoreWithLimit extrait les membres dont le score est inférieur ou égal à un seuil maximum (Batching).
func (c *Collection) ZRangeByScoreWithLimit(ctx context.Context, id any, maxScore int64, limit int64) ([]string, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}
	return c.client.ZRangeByScore(ctx, c.Key(id), &goredis.ZRangeBy{
		Min:    "-inf",
		Max:    strconv.FormatInt(maxScore, 10),
		Offset: 0,
		Count:  limit,
	}).Result()
}

// ZRevRangeByScore extrait les membres triés par score décroissant avec limite.
func (c *Collection) ZRevRangeByScore(ctx context.Context, id any, max string, min string, limit int64) ([]string, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}
	return c.client.ZRevRangeByScore(ctx, c.Key(id), &goredis.ZRangeBy{
		Max:    max,
		Min:    min,
		Offset: 0,
		Count:  limit,
	}).Result()
}

// ZRangeByScoreInt64 extrait les membres triés par score croissant avec limite sans boxing d'ID.
func (c *Collection) ZRangeByScoreInt64(ctx context.Context, id int64, min string, max string, limit int64) ([]string, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}
	return c.client.ZRangeByScore(ctx, c.KeyInt64(id), &goredis.ZRangeBy{
		Min:    min,
		Max:    max,
		Offset: 0,
		Count:  limit,
	}).Result()
}

// ZRangeByScore extrait les membres triés par score croissant avec limite.
func (c *Collection) ZRangeByScore(ctx context.Context, id any, min string, max string, limit int64) ([]string, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}
	return c.client.ZRangeByScore(ctx, c.Key(id), &goredis.ZRangeBy{
		Min:    min,
		Max:    max,
		Offset: 0,
		Count:  limit,
	}).Result()
}

// ZAddLex ajoute un élément avec un score absolu de 0 pour un tri purement lexicographique.
func (c *Collection) ZAddLex(ctx context.Context, id any, member any) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	return c.client.ZAdd(ctx, c.Key(id), goredis.Z{
		Score:  0,
		Member: member,
	}).Err()
}

// ZRangeByLex cherche des éléments par préfixe (Auto-complétion).
func (c *Collection) ZRangeByLex(ctx context.Context, id any, prefix string, offset, limit int64) ([]string, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}
	if prefix == "" {
		return []string{}, nil
	}
	opt := &goredis.ZRangeBy{
		Min:    "[" + prefix,
		Max:    "[" + prefix + "\xff",
		Offset: offset,
		Count:  limit,
	}
	return c.client.ZRangeByLex(ctx, c.Key(id), opt).Result()
}

// ZScore récupère le score actuel d'un membre.
func (c *Collection) ZScore(ctx context.Context, id any, member any) (float64, error) {
	if err := c.checkReady(); err != nil {
		return 0, err
	}
	return c.client.ZScore(ctx, c.Key(id), fmt.Sprintf("%v", member)).Result()
}

// ZCount compte le nombre d'éléments entre min et max score.
func (c *Collection) ZCount(ctx context.Context, id any, min, max string) (int64, error) {
	if err := c.checkReady(); err != nil {
		return 0, err
	}
	return c.client.ZCount(ctx, c.Key(id), min, max).Result()
}

// ZCard donne la taille totale du set (nombre d'éléments).
func (c *Collection) ZCard(ctx context.Context, id any) (int64, error) {
	if err := c.checkReady(); err != nil {
		return 0, err
	}
	return c.client.ZCard(ctx, c.Key(id)).Result()
}

// ZRevRangeByRanks utilise un Pipeline Redis pour récupérer une liste de rangs spécifiques.
func (c *Collection) ZRevRangeByRanks(ctx context.Context, id any, ranks []int64) ([]string, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}
	if len(ranks) == 0 {
		return nil, nil
	}

	pipe := c.client.Pipeline()
	cmds := make([]*goredis.StringSliceCmd, 0, len(ranks))
	key := c.Key(id)

	for _, rank := range ranks {
		cmds = append(cmds, pipe.ZRevRange(ctx, key, rank, rank))
	}

	_, err := pipe.Exec(ctx)
	if err != nil && !numan_error.Is(err, goredis.Nil) {
		return nil, err
	}

	results := make([]string, 0, len(ranks))
	for _, cmd := range cmds {
		res, err := cmd.Result()
		if err != nil {
			if numan_error.Is(err, goredis.Nil) {
				continue
			}
			return nil, err
		}
		if len(res) > 0 {
			results = append(results, res[0])
		}
	}
	return results, nil
}

// ZRevRangeTopWithScoreInt64 retourne uniquement le membre ayant le score le plus élevé (index 0)
// sans boxing d'ID ni allocation de slice intermédiaire de ZMember.
func (c *Collection) ZRevRangeTopWithScoreInt64(ctx context.Context, id int64) (member any, score float64, found bool, err error) {
	if err := c.checkReady(); err != nil {
		return nil, 0, false, err
	}
	raw, err := c.client.ZRevRangeWithScores(ctx, c.KeyInt64(id), 0, 0).Result()
	if err != nil {
		return nil, 0, false, err
	}
	if len(raw) == 0 {
		return nil, 0, false, nil
	}
	return raw[0].Member, raw[0].Score, true, nil
}

// ZRevRangeWithScores récupère une liste d'éléments triés avec leurs scores respectifs (sans fuiter go-redis.Z).
func (c *Collection) ZRevRangeWithScores(ctx context.Context, id any, start, stop int64) ([]ZMember, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}
	raw, err := c.client.ZRevRangeWithScores(ctx, c.Key(id), start, stop).Result()
	if err != nil {
		return nil, err
	}
	out := make([]ZMember, len(raw))
	for i, z := range raw {
		out[i] = ZMember{
			Score:  z.Score,
			Member: z.Member,
		}
	}
	return out, nil
}
