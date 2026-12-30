package redis

import (
	"context"
	json "github.com/goccy/go-json"
	"strconv"
	"sync"
	"time"
	"unsafe"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	goredis "github.com/redis/go-redis/v9"
)

var zRevRangeBatchInt64Script = goredis.NewScript(`
local prefix = ARGV[1]
local startIdx = tonumber(ARGV[2])
local stopIdx = tonumber(ARGV[3])
local out = {}
for i = 4, #ARGV do
	local vals = redis.call('ZREVRANGE', prefix .. ':' .. ARGV[i], startIdx, stopIdx)
	if #vals > 0 then
		out[#out+1] = i - 4
		out[#out+1] = #vals
		for j = 1, #vals do
			out[#out+1] = vals[j]
		end
	end
end
return out
`)

// ZRevRangeBatchInt64 exécute ZREVRANGE [start, stop] sur un lot d'identifiants int64
// sans boxing []any. Utilise EVALSHA en 1 commande sur Standalone/Sentinel et un pipeline Cluster-safe sinon.
func (c *Collection) ZRevRangeBatchInt64(ctx context.Context, ids []int64, start, stop int64) ([][]string, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}
	out := make([][]string, len(ids))
	if len(ids) == 0 {
		return out, nil
	}

	if len(ids) > 1 && len(ids) <= defaultBatchChunkSize && !redisgo.IsClusterClient(c.client) {
		args := make([]any, 3+len(ids))
		args[0] = c.Prefix
		args[1] = start
		args[2] = stop
		for i, id := range ids {
			args[3+i] = id
		}
		res, errLua := zRevRangeBatchInt64Script.Run(ctx, c.client, nil, args...).Slice()
		if errLua == nil {
			for pos := 0; pos+1 < len(res); {
				idx64, okIdx := res[pos].(int64)
				cnt64, okCnt := res[pos+1].(int64)
				pos += 2
				if !okIdx || !okCnt || cnt64 < 0 || pos+int(cnt64) > len(res) {
					break
				}
				idx := int(idx64)
				cnt := int(cnt64)
				if idx >= 0 && idx < len(ids) && cnt > 0 {
					members := make([]string, cnt)
					for k := 0; k < cnt; k++ {
						members[k], _ = res[pos+k].(string)
					}
					out[idx] = members
				}
				pos += cnt
			}
			return out, nil
		}
	}

	for offset := 0; offset < len(ids); offset += defaultBatchChunkSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := offset + defaultBatchChunkSize
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[offset:end]
		keys := buildInt64KeysSlab(c.Prefix, chunk)

		pipe := c.client.Pipeline()
		cmds := make([]*goredis.StringSliceCmd, len(chunk))
		for i, k := range keys {
			cmds[i] = pipe.ZRevRange(ctx, k, start, stop)
		}
		if _, err := pipe.Exec(ctx); err != nil && !numan_error.Is(err, goredis.Nil) {
			return nil, err
		}
		for i, cmd := range cmds {
			vals, err := cmd.Result()
			if err != nil {
				if numan_error.Is(err, goredis.Nil) {
					continue
				}
				return nil, err
			}
			out[offset+i] = vals
		}
	}
	return out, nil
}

// ZRevRangeBatch exécute ZREVRANGE [start, stop] en pipeline sur plusieurs clés de la collection (Cluster-safe, chunké).
// Retourne une tranche alignée positionnellement 1:1 avec `ids`.
func (c *Collection) ZRevRangeBatch(ctx context.Context, ids []any, start, stop int64) ([][]string, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}
	out := make([][]string, len(ids))
	if len(ids) == 0 {
		return out, nil
	}

	for offset := 0; offset < len(ids); offset += defaultBatchChunkSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := offset + defaultBatchChunkSize
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[offset:end]

		pipe := c.client.Pipeline()
		cmds := make([]*goredis.StringSliceCmd, len(chunk))
		for i, id := range chunk {
			cmds[i] = pipe.ZRevRange(ctx, c.Key(id), start, stop)
		}
		if _, err := pipe.Exec(ctx); err != nil && !numan_error.Is(err, goredis.Nil) {
			return nil, err
		}
		for i, cmd := range cmds {
			vals, err := cmd.Result()
			if err != nil {
				if numan_error.Is(err, goredis.Nil) {
					continue
				}
				return nil, err
			}
			out[offset+i] = vals
		}
	}
	return out, nil
}

// ZScores abstrait la récupération de plusieurs scores en un seul aller-retour TCP via ZMSCORE (Redis 6.2+).
// Si un membre n'est pas présent dans le ZSET, son score vaut 0 sans interrompre le lot.
func (c *Collection) ZScores(ctx context.Context, id any, members []string) ([]float64, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}
	if len(members) == 0 {
		return nil, nil
	}

	key := c.Key(id)
	scores := make([]float64, len(members))
	args := make([]any, 2+defaultBatchChunkSize)
	args[0] = "ZMSCORE"
	args[1] = key

	for start := 0; start < len(members); start += defaultBatchChunkSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := start + defaultBatchChunkSize
		if end > len(members) {
			end = len(members)
		}
		chunk := members[start:end]
		for i, m := range chunk {
			args[2+i] = m
		}

		vals, err := c.client.Do(ctx, args[:2+len(chunk)]...).Slice()
		if err != nil {
			if numan_error.Is(err, goredis.Nil) {
				continue
			}
			return nil, err
		}
		for i, v := range vals {
			if v == nil {
				continue
			}
			switch s := v.(type) {
			case string:
				if f, errParse := strconv.ParseFloat(s, 64); errParse == nil {
					scores[start+i] = f
				}
			case float64:
				scores[start+i] = s
			case int64:
				scores[start+i] = float64(s)
			}
		}
	}
	return scores, nil
}

var zAddMultipleCSVScript = goredis.NewScript(`
local prefix = ARGV[1] .. ':'
local score = ARGV[2]
local member = ARGV[3]
local ttlMs = tonumber(ARGV[4])
local ids = ARGV[5]
local hasTTL = ttlMs and ttlMs > 0
for id in string.gmatch(ids, '[^,]+') do
	local key = prefix .. id
	redis.call('ZADD', key, score, member)
	if hasTTL then
		redis.call('PEXPIRE', key, ttlMs)
	end
end
return 1
`)

var zAddMultipleCSVBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 4096)
		return &b
	},
}

// ZAddMultiple ajoute plusieurs éléments dans des ZSETs distincts (une clé = un ZSET)
// avec le même membre et le même score, en lots bornés.
// Sur Standalone/Sentinel : 1 seul EVALSHA par lot via un buffer CSV poolé (~10 allocs au lieu de 6000).
// Sur Cluster ou repli FakeRedisServer : Pipeline Cluster-safe utilisant KeyInt64 sans boxing.
func (c *Collection) ZAddMultiple(ctx context.Context, ids []int64, score float64, member string) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}

	isCluster := redisgo.IsClusterClient(c.client)
	ttlMs := c.DefaultTTL.Milliseconds()
	if c.DefaultTTL > 0 && ttlMs == 0 {
		ttlMs = 1
	}

	for start := 0; start < len(ids); start += defaultBatchChunkSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := start + defaultBatchChunkSize
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]

		if !isCluster {
			bufPtr := zAddMultipleCSVBufPool.Get().(*[]byte)
			buf := (*bufPtr)[:0]
			for i, id := range chunk {
				if i > 0 {
					buf = append(buf, ',')
				}
				buf = strconv.AppendInt(buf, id, 10)
			}
			idsCSV := unsafe.String(unsafe.SliceData(buf), len(buf))
			errLua := zAddMultipleCSVScript.Run(ctx, c.client, nil, c.Prefix, score, member, ttlMs, idsCSV).Err()
			if cap(buf) <= 64*1024 {
				*bufPtr = buf
				zAddMultipleCSVBufPool.Put(bufPtr)
			}
			if errLua == nil {
				continue
			}
			if !numan_error.Is(errLua, goredis.Nil) {
				return errLua
			}
		}

		pipe := c.client.Pipeline()
		for _, id := range chunk {
			key := c.KeyInt64(id)
			pipe.ZAdd(ctx, key, goredis.Z{
				Score:  score,
				Member: member,
			})
			if c.DefaultTTL > 0 {
				pipe.Expire(ctx, key, c.DefaultTTL)
			}
		}
		if _, err := pipe.Exec(ctx); err != nil {
			return err
		}
	}
	return nil
}

// ZAddAndTrimBatch ajoute un membre scoré dans un lot de ZSETs puis tronque chacun via ZREMRANGEBYRANK 0 trimStop.
// Utilisé notamment pour le fan-out des boîtes aux lettres (Cluster-safe, lots bornés).
func (c *Collection) ZAddAndTrimBatch(ctx context.Context, ids []int64, score float64, member any, trimStop int64) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}

	for start := 0; start < len(ids); start += defaultBatchChunkSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := start + defaultBatchChunkSize
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]

		pipe := c.client.Pipeline()
		for _, id := range chunk {
			key := c.KeyInt64(id)
			pipe.Do(ctx, "ZADD", key, score, member)
			pipe.Do(ctx, "ZREMRANGEBYRANK", key, 0, trimStop)
			if c.DefaultTTL > 0 {
				pipe.Expire(ctx, key, c.DefaultTTL)
			}
		}
		if _, err := pipe.Exec(ctx); err != nil {
			return err
		}
	}
	return nil
}

// ZAddWithCapBatchItem décrit une insertion atomique ZAddWithCap à exécuter en pipeline.
type ZAddWithCapBatchItem struct {
	Collection *Collection
	ID         any
	Score      float64
	Member     any
	MaxSize    int
}

const zAddWithCapMaxLuaArgs = 4000

var zAddWithCapGroupedScript = goredis.NewScript(`
local i = 1
local n = #ARGV
while i <= n do
	local key = ARGV[i]
	local maxSize = tonumber(ARGV[i+1])
	local ttlSec = tonumber(ARGV[i+2])
	local cnt = tonumber(ARGV[i+3])
	i = i + 4
	if cnt and cnt > 0 then
		local rem = cnt
		while rem > 0 do
			local batch = rem
			if batch > 1000 then
				batch = 1000
			end
			local endIdx = i + batch*2 - 1
			redis.call('ZADD', key, unpack(ARGV, i, endIdx))
			i = endIdx + 1
			rem = rem - batch
		end
		if maxSize and maxSize > 0 then
			redis.call('ZREMRANGEBYRANK', key, 0, -maxSize - 1)
		end
		if ttlSec and ttlSec >= 1 then
			redis.call('EXPIRE', key, ttlSec)
		end
	end
end
return 1
`)

type zAddGroupedKey struct {
	key     string
	offset  int
	count   int
	maxSize int
	ttl     time.Duration
}

func execZAddWithCapGroupedPipeline(ctx context.Context, client goredis.UniversalClient, groups []zAddGroupedKey, slab []goredis.Z) error {
	for start := 0; start < len(groups); start += defaultBatchChunkSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := start + defaultBatchChunkSize
		if end > len(groups) {
			end = len(groups)
		}
		chunk := groups[start:end]

		pipe := client.Pipeline()
		for i := range chunk {
			g := &chunk[i]
			pipe.ZAdd(ctx, g.key, slab[g.offset:g.offset+g.count]...)
			if g.maxSize > 0 {
				pipe.ZRemRangeByRank(ctx, g.key, 0, -int64(g.maxSize)-1)
			}
			if g.ttl >= time.Second {
				pipe.Expire(ctx, g.key, g.ttl)
			}
		}
		cmds, err := pipe.Exec(ctx)
		if err != nil && !goredis.HasErrorPrefix(err, "NOSCRIPT") {
			return err
		}
		for _, cmd := range cmds {
			if cmdErr := cmd.Err(); cmdErr != nil {
				return cmdErr
			}
		}
	}
	return nil
}

// ZAddWithCapBatch exécute un lot d'opérations ZAddWithCap regroupées par clé avant découpage en chunks.
// Utilise un unique slab []goredis.Z par segment client :
// - Sur Standalone/Sentinel : 1 seul EVALSHA par chunk de groupes (élimine les centaines de commandes Cmd/pipe).
// - Sur Cluster ou repli FakeRedisServer : Pipeline regroupé par clé (Cluster-safe).
func ZAddWithCapBatch(ctx context.Context, items []ZAddWithCapBatchItem) error {
	if len(items) == 0 {
		return nil
	}

	// Fast-path zéro-allocation si toutes les collections sont prêtes (cas nominal).
	allReady := true
	for _, it := range items {
		if it.Collection == nil || !it.Collection.IsReady() {
			allReady = false
			break
		}
	}

	readyItems := items
	if !allReady {
		filtered := make([]ZAddWithCapBatchItem, 0, len(items))
		for _, it := range items {
			if it.Collection != nil && it.Collection.IsReady() {
				filtered = append(filtered, it)
			}
		}
		if len(filtered) == 0 {
			return nil
		}
		readyItems = filtered
	}

	type zAddGroupLookupKey struct {
		kind   uint8 // 0=string, 1=int64, 2=fallback full key
		prefix string
		strID  string
		intID  int64
	}

	// Parcours par segments contigus partageant le même client Redis.
	for segStart := 0; segStart < len(readyItems); {
		if err := ctx.Err(); err != nil {
			return err
		}
		client := readyItems[segStart].Collection.client
		segEnd := segStart + 1
		for segEnd < len(readyItems) && readyItems[segEnd].Collection.client == client {
			segEnd++
		}
		seg := readyItems[segStart:segEnd]
		segStart = segEnd

		// 1. Regroupement global de tout le segment par clé Redis AVANT chunking (0 doublon ZADD/EXPIRE entre chunks).
		initCap := len(seg)
		if initCap > 128 {
			initCap = 128
		}
		itemGroup := make([]int, len(seg))
		groupIdx := make(map[zAddGroupLookupKey]int, initCap)
		groups := make([]zAddGroupedKey, 0, initCap)

		for i, it := range seg {
			var lk zAddGroupLookupKey
			var builtKey string
			switch v := it.ID.(type) {
			case string:
				lk = zAddGroupLookupKey{kind: 0, prefix: it.Collection.Prefix, strID: v}
			case int64:
				lk = zAddGroupLookupKey{kind: 1, prefix: it.Collection.Prefix, intID: v}
			case int:
				lk = zAddGroupLookupKey{kind: 1, prefix: it.Collection.Prefix, intID: int64(v)}
			default:
				builtKey = it.Collection.Key(it.ID)
				lk = zAddGroupLookupKey{kind: 2, strID: builtKey}
			}

			ttl := it.Collection.DefaultTTL
			if idx, ok := groupIdx[lk]; ok {
				groups[idx].count++
				if it.MaxSize > 0 && (groups[idx].maxSize == 0 || it.MaxSize < groups[idx].maxSize) {
					groups[idx].maxSize = it.MaxSize
				}
				if ttl > groups[idx].ttl {
					groups[idx].ttl = ttl
				}
				itemGroup[i] = idx
			} else {
				if builtKey == "" {
					switch lk.kind {
					case 0:
						builtKey = lk.prefix + ":" + lk.strID
					case 1:
						builtKey = it.Collection.KeyInt64(lk.intID)
					}
				}
				idx = len(groups)
				groupIdx[lk] = idx
				groups = append(groups, zAddGroupedKey{
					key:     builtKey,
					count:   1,
					maxSize: it.MaxSize,
					ttl:     ttl,
				})
				itemGroup[i] = idx
			}
		}

		// 2. Calcul des offsets et remplissage d'un unique slab contigu []goredis.Z.
		total := 0
		for i := range groups {
			groups[i].offset = total
			total += groups[i].count
		}
		slab := make([]goredis.Z, len(seg))
		for i, it := range seg {
			idx := itemGroup[i]
			pos := groups[idx].offset
			groups[idx].offset = pos + 1
			slab[pos] = goredis.Z{Score: it.Score, Member: it.Member}
		}
		for i := range groups {
			groups[i].offset -= groups[i].count
		}

		// 3. Exécution : 1 EVALSHA par chunk de groupes sur Standalone/Sentinel, pipeline groupé sur Cluster.
		if !redisgo.IsClusterClient(client) {
			for gStart := 0; gStart < len(groups); {
				if err := ctx.Err(); err != nil {
					return err
				}
				gEnd := gStart
				totalArgs := 0
				for gEnd < len(groups) {
					needed := 4 + groups[gEnd].count*2
					if gEnd > gStart && totalArgs+needed > zAddWithCapMaxLuaArgs {
						break
					}
					totalArgs += needed
					gEnd++
				}

				args := make([]any, 0, totalArgs)
				for i := gStart; i < gEnd; i++ {
					g := &groups[i]
					ttlSec := int64(g.ttl / time.Second)
					args = append(args, g.key, g.maxSize, ttlSec, g.count)
					members := slab[g.offset : g.offset+g.count]
					for _, z := range members {
						args = append(args, z.Score, z.Member)
					}
				}

				errLua := zAddWithCapGroupedScript.Run(ctx, client, nil, args...).Err()
				if errLua == nil {
					gStart = gEnd
					continue
				}
				if !numan_error.Is(errLua, goredis.Nil) {
					return errLua
				}

				// Repli FakeRedisServer (EVALSHA inconnu retournant redis.Nil) : pipeline groupé sur ce chunk.
				if errPipe := execZAddWithCapGroupedPipeline(ctx, client, groups[gStart:gEnd], slab); errPipe != nil {
					return errPipe
				}
				gStart = gEnd
			}
			continue
		}

		if err := execZAddWithCapGroupedPipeline(ctx, client, groups, slab); err != nil {
			return err
		}
	}
	return nil
}

// ZRemBatch supprime un membre sur plusieurs clés d'une même collection ZSET en un seul pipeline Redis (Cluster-safe).
func (c *Collection) ZRemBatch(ctx context.Context, ids []string, member string) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}

	for start := 0; start < len(ids); start += defaultBatchChunkSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := start + defaultBatchChunkSize
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]

		pipe := c.client.Pipeline()
		for _, id := range chunk {
			pipe.ZRem(ctx, c.Key(id), member)
		}
		if _, err := pipe.Exec(ctx); err != nil && !numan_error.Is(err, goredis.Nil) {
			return err
		}
	}
	return nil
}

// ZRemBatchItem décrit une suppression ZREM à exécuter en pipeline sur une collection cible.
type ZRemBatchItem struct {
	Collection *Collection
	ID         string
	Member     string
}

// ZRemMultiBatch exécute un lot de ZREM multi-collections via Pipeline Redis (regroupé par client sous-jacent).
func ZRemMultiBatch(ctx context.Context, items []ZRemBatchItem) error {
	if len(items) == 0 {
		return nil
	}

	allReady := true
	for _, it := range items {
		if it.Collection == nil || !it.Collection.IsReady() {
			allReady = false
			break
		}
	}

	readyItems := items
	if !allReady {
		filtered := make([]ZRemBatchItem, 0, len(items))
		for _, it := range items {
			if it.Collection != nil && it.Collection.IsReady() {
				filtered = append(filtered, it)
			}
		}
		if len(filtered) == 0 {
			return nil
		}
		readyItems = filtered
	}

	for segStart := 0; segStart < len(readyItems); {
		client := readyItems[segStart].Collection.client
		segEnd := segStart + 1
		for segEnd < len(readyItems) && readyItems[segEnd].Collection.client == client {
			segEnd++
		}
		seg := readyItems[segStart:segEnd]
		segStart = segEnd

		for start := 0; start < len(seg); start += defaultBatchChunkSize {
			if err := ctx.Err(); err != nil {
				return err
			}
			end := start + defaultBatchChunkSize
			if end > len(seg) {
				end = len(seg)
			}
			chunk := seg[start:end]

			pipe := client.Pipeline()
			for _, it := range chunk {
				pipe.ZRem(ctx, it.Collection.Key(it.ID), it.Member)
			}
			if _, err := pipe.Exec(ctx); err != nil && !numan_error.Is(err, goredis.Nil) {
				return err
			}
		}
	}
	return nil
}

// SRemAndDeleteObject exécute SREM sur bucketCol et DEL sur objCol en un seul pipeline
// lorsqu'ils partagent le même client Redis (fallback séquentiel sinon).
func SRemAndDeleteObject(ctx context.Context, bucketCol *Collection, bucketID any, member any, objCol *Collection, objID any) error {
	if bucketCol != nil && bucketCol.IsReady() && objCol != nil && objCol.IsReady() && bucketCol.client == objCol.client {
		pipe := bucketCol.client.Pipeline()
		pipe.SRem(ctx, bucketCol.Key(bucketID), member)
		pipe.Del(ctx, objCol.Key(objID))
		_, err := pipe.Exec(ctx)
		return err
	}
	if bucketCol != nil && bucketCol.IsReady() {
		if err := bucketCol.SRem(ctx, bucketID, member); err != nil {
			return err
		}
	}
	if objCol != nil && objCol.IsReady() {
		return objCol.DeleteObject(ctx, objID)
	}
	return nil
}

// CleanupModerationTicketPipeline nettoie en un seul pipeline Redis toutes les files, verrous et expirations
// d'un ticket de modération (et supprime optionnellement l'objet ticket si deleteTicketID > 0).
func CleanupModerationTicketPipeline(
	ctx context.Context,
	queueNames []string,
	lockKey string,
	expirationLocksKey string,
	expirationWaitingKey string,
	member string,
	deleteTicketID int64,
) error {
	var client goredis.UniversalClient
	switch {
	case ModerationQueues.IsReady():
		client = ModerationQueues.client
	case ModerationTickets.IsReady():
		client = ModerationTickets.client
	case ModerationExpirations.IsReady():
		client = ModerationExpirations.client
	default:
		return nil
	}

	pipe := client.Pipeline()
	if ModerationQueues.IsReady() && ModerationQueues.client == client {
		for _, q := range queueNames {
			pipe.ZRem(ctx, ModerationQueues.Key(q), member)
		}
	}
	var delTicketCmd *goredis.IntCmd
	if ModerationTickets.IsReady() && ModerationTickets.client == client {
		pipe.Del(ctx, ModerationTickets.Key(lockKey))
		if deleteTicketID > 0 {
			delTicketCmd = pipe.Del(ctx, ModerationTickets.KeyInt64(deleteTicketID))
		}
	}
	if ModerationExpirations.IsReady() && ModerationExpirations.client == client {
		pipe.ZRem(ctx, ModerationExpirations.Key(expirationLocksKey), member)
		pipe.ZRem(ctx, ModerationExpirations.Key(expirationWaitingKey), member)
	}

	_, err := pipe.Exec(ctx)
	if delTicketCmd != nil {
		if delErr := delTicketCmd.Err(); delErr != nil && !numan_error.Is(delErr, goredis.Nil) {
			return delErr
		}
		return nil
	}
	if err != nil && !numan_error.Is(err, goredis.Nil) {
		return err
	}
	return nil
}

// PersistReportAndEnqueue regroupe en un seul pipeline Redis (quand les collections partagent le même client)
// la sauvegarde du ticket de modération, son indexation dans la file ZSET et l'enqueue Write-Behind.
// Conserve strictement les erreurs par étape : ticketErr et queueIndexErr sont non bloquantes pour le caller,
// tandis que enqueueErr reflète l'échec critique de mise en file Write-Behind.
func PersistReportAndEnqueue(
	ctx context.Context,
	reportID int64,
	ticket any,
	queueName string,
	priorityScore float64,
	partitionKey int64,
	entity EntityType,
	action ActionType,
	data any,
	target DBTarget,
) (ticketErr error, queueIndexErr error, enqueueErr error) {
	coreClient := redisgo.CoreClient()
	ticketsReady := ticket != nil && ModerationTickets.IsReady() && ModerationTickets.client == coreClient
	queuesReady := ModerationQueues.IsReady() && ModerationQueues.client == coreClient

	if coreClient == nil || (!ticketsReady && !queuesReady) {
		if ticket != nil && ModerationTickets != nil {
			ticketErr = ModerationTickets.SetObjectInt64(ctx, reportID, ticket)
		}
		if ModerationQueues != nil {
			queueIndexErr = ModerationQueues.ZAdd(ctx, queueName, priorityScore, strconv.FormatInt(reportID, 10))
		}
		enqueueErr = EnqueueDB(ctx, reportID, partitionKey, entity, action, data, target)
		return ticketErr, queueIndexErr, enqueueErr
	}

	now := domain.NowMillis()
	event := AsyncEvent{
		ID:        reportID,
		Type:      entity,
		Action:    action,
		Payload:   data,
		Targets:   target,
		Timestamp: now,
	}
	encoded, err := json.Marshal(event)
	if err != nil {
		return nil, nil, numan_error.NewInternal(err)
	}

	keyForSharding := reportID
	if partitionKey != 0 {
		keyForSharding = partitionKey
	}
	shardID := int(getShardID(keyForSharding))
	queueKey := QueueShardKey(shardID)
	statsKey := StatsShardKey(shardID)

	pipe := coreClient.Pipeline()
	var ticketCmd *goredis.StatusCmd
	if ticketsReady {
		buf, errMarshal := marshalMsgPackToBuf(ticket)
		if errMarshal != nil {
			ticketErr = errMarshal
		} else {
			ticketCmd = pipe.Set(ctx, ModerationTickets.KeyInt64(reportID), buf.Bytes(), ModerationTickets.DefaultTTL)
			defer releaseMsgPackBuf(buf)
		}
	} else if ticket != nil && ModerationTickets != nil {
		ticketErr = ModerationTickets.SetObjectInt64(ctx, reportID, ticket)
	}

	var queueCmd *goredis.IntCmd
	if queuesReady {
		queueCmd = pipe.ZAdd(ctx, ModerationQueues.Key(queueName), goredis.Z{
			Score:  priorityScore,
			Member: strconv.FormatInt(reportID, 10),
		})
	} else if ModerationQueues != nil {
		queueIndexErr = ModerationQueues.ZAdd(ctx, queueName, priorityScore, strconv.FormatInt(reportID, 10))
	}

	rpushCmd := pipe.RPush(ctx, queueKey, encoded)
	hincrCmd := pipe.HIncrBy(ctx, statsKey, "count", 1)
	hsetnxCmd := pipe.HSetNX(ctx, statsKey, "ts", now)

	_, execErr := pipe.Exec(ctx)

	if ticketCmd != nil {
		ticketErr = ticketCmd.Err()
	}
	if queueCmd != nil {
		queueIndexErr = queueCmd.Err()
	}

	switch {
	case rpushCmd.Err() != nil:
		enqueueErr = numan_error.NewInternal(rpushCmd.Err())
	case hincrCmd.Err() != nil:
		enqueueErr = numan_error.NewInternal(hincrCmd.Err())
	case hsetnxCmd.Err() != nil:
		enqueueErr = numan_error.NewInternal(hsetnxCmd.Err())
	case execErr != nil && ticketErr == nil && queueIndexErr == nil:
		enqueueErr = numan_error.NewInternal(execErr)
	}

	return ticketErr, queueIndexErr, enqueueErr
}

// ZAddBatchMembers insère plusieurs membres dans un même ZSET en un seul appel Redis ZADD (1 RTT).
func (c *Collection) ZAddBatchMembers(ctx context.Context, id any, items []ZAddItem) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}
	zMembers := make([]goredis.Z, len(items))
	for i, item := range items {
		zMembers[i] = goredis.Z{
			Score:  item.Score,
			Member: item.Member,
		}
	}
	return c.client.ZAdd(ctx, c.Key(id), zMembers...).Err()
}

// ZSetCapBatchItem représente un lot de membres à insérer dans un ZSET identifié par PostID/KeyID.
type ZSetCapBatchItem struct {
	ID      int64
	Members []ZAddItem
}

// ZAddWithCapBatch insère en 1 seul pipeline Redis (chunké) des membres dans plusieurs ZSETs
// en appliquant le plafonnement `maxSize` et le `DefaultTTL` de la collection.
func (c *Collection) ZAddWithCapBatch(ctx context.Context, items []ZSetCapBatchItem, maxSize int) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}
	for offset := 0; offset < len(items); offset += defaultBatchChunkSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := offset + defaultBatchChunkSize
		if end > len(items) {
			end = len(items)
		}
		pipe := c.client.Pipeline()
		for _, item := range items[offset:end] {
			if len(item.Members) == 0 {
				continue
			}
			key := c.KeyInt64(item.ID)
			zMembers := make([]goredis.Z, len(item.Members))
			for i, m := range item.Members {
				zMembers[i] = goredis.Z{Score: m.Score, Member: m.Member}
			}
			pipe.ZAdd(ctx, key, zMembers...)
			if maxSize > 0 {
				pipe.ZRemRangeByRank(ctx, key, 0, int64(-maxSize-1))
			}
			if c.DefaultTTL > 0 {
				pipe.Expire(ctx, key, c.DefaultTTL)
			}
		}
		if _, err := pipe.Exec(ctx); err != nil {
			return err
		}
	}
	return nil
}
