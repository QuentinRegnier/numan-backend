package redis

import (
	"bytes"
	"context"
	"strconv"
	"sync"
	"time"
	"unsafe"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	goredis "github.com/redis/go-redis/v9"
)

// EncodedStringItem représente une paire (clé relative string, payload MsgPack déjà sérialisé) pour SetManyRawStrings.
type EncodedStringItem struct {
	Key  string
	Data []byte
}

var passkeyPackedSetManyBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 4096))
	},
}

// setManyRawStringsPackedScript exécute un lot de SET [PX ttlMs] à partir d'un unique blob binaire
// préfixé par longueur "<klen>:<vlen>;<key><val>" (vlen = -1 réutilise la dernière valeur).
// Compatible Lua 5.1 (Redis 7 et miniredis) et binaire-safe (MsgPack arbitraire).
var setManyRawStringsPackedScript = goredis.NewScript(`
local prefix = ARGV[1]
local ttlMs = tonumber(ARGV[2])
local blob = ARGV[3]
local n = #blob
local pos = 1
local lastVal = ""
while pos <= n do
	local sep1 = string.find(blob, ':', pos, true)
	local sep2 = string.find(blob, ';', sep1 + 1, true)
	local klen = tonumber(string.sub(blob, pos, sep1 - 1))
	local vlen = tonumber(string.sub(blob, sep1 + 1, sep2 - 1))
	local kstart = sep2 + 1
	local kend = kstart + klen - 1
	local key = prefix .. ':' .. string.sub(blob, kstart, kend)
	local val
	if vlen < 0 then
		val = lastVal
		pos = kend + 1
	else
		local vstart = kend + 1
		local vend = vstart + vlen - 1
		val = string.sub(blob, vstart, vend)
		lastVal = val
		pos = vend + 1
	end
	if ttlMs > 0 then
		redis.call('SET', key, val, 'PX', ttlMs)
	else
		redis.call('SET', key, val)
	end
end
return 1
`)

// SetManyRawStrings enregistre un lot de payloads déjà sérialisés sous des clés string relatives avec le TTL par défaut.
// Utilise EVALSHA packé en 1 commande (3 arguments) sur Standalone/Sentinel et un pipeline Cluster-safe sinon.
func (c *Collection) SetManyRawStrings(ctx context.Context, items []EncodedStringItem) error {
	return c.SetManyRawStringsWithTTL(ctx, items, c.DefaultTTL)
}

// SetManyRawStringsWithTTL enregistre un lot de payloads bruts sous des clés string relatives avec un TTL explicite.
func (c *Collection) SetManyRawStringsWithTTL(ctx context.Context, items []EncodedStringItem, ttl time.Duration) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}
	if len(items) == 1 {
		return c.client.Set(ctx, c.Prefix+":"+items[0].Key, items[0].Data, ttl).Err()
	}

	isCluster := redisgo.IsClusterClient(c.client)
	ttlMs := ttl.Milliseconds()

	for start := 0; start < len(items); start += defaultBatchChunkSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := start + defaultBatchChunkSize
		if end > len(items) {
			end = len(items)
		}
		chunk := items[start:end]

		if !isCluster && len(chunk) > 1 {
			buf := passkeyPackedSetManyBufPool.Get().(*bytes.Buffer)
			buf.Reset()

			var numScratch [24]byte
			var prevPtr *byte
			prevLen := -1
			for i, item := range chunk {
				buf.Write(strconv.AppendInt(numScratch[:0], int64(len(item.Key)), 10))
				buf.WriteByte(':')

				curPtr := unsafe.SliceData(item.Data)
				curLen := len(item.Data)
				if i > 0 && curPtr == prevPtr && curLen == prevLen {
					buf.WriteString("-1;")
					buf.WriteString(item.Key)
				} else {
					buf.Write(strconv.AppendInt(numScratch[:0], int64(curLen), 10))
					buf.WriteByte(';')
					buf.WriteString(item.Key)
					buf.Write(item.Data)
					prevPtr = curPtr
					prevLen = curLen
				}
			}

			raw := buf.Bytes()
			blobStr := unsafe.String(unsafe.SliceData(raw), len(raw))
			errLua := setManyRawStringsPackedScript.Run(ctx, c.client, nil, c.Prefix, ttlMs, blobStr).Err()
			if buf.Cap() <= 1<<20 {
				passkeyPackedSetManyBufPool.Put(buf)
			}
			if errLua == nil {
				continue
			}
			if !numan_error.Is(errLua, goredis.Nil) {
				return errLua
			}
		}

		pipe := c.client.Pipeline()
		cmds := make([]*goredis.StatusCmd, len(chunk))
		for i, item := range chunk {
			cmds[i] = pipe.Set(ctx, c.Prefix+":"+item.Key, item.Data, ttl)
		}
		if _, err := pipe.Exec(ctx); err != nil {
			return err
		}
		for _, cmd := range cmds {
			if err := cmd.Err(); err != nil {
				return err
			}
		}
	}
	return nil
}
