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

const maxPooledMGetPackedBufCap = 256 * 1024

var mgetPackedBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 2048))
	},
}

func releaseMGetPackedBuf(buf *bytes.Buffer) {
	if buf != nil && buf.Cap() <= maxPooledMGetPackedBufCap {
		buf.Reset()
		mgetPackedBufPool.Put(buf)
	}
}

// mgetInt64StringsPackedScript exécute MGET sur un lot d'IDs encodés en CSV dans ARGV[2]
// et renvoie un unique blob binaire-safe encodé par préfixe de longueur :
//   - clé absente : "-1:"
//   - clé présente de longueur L : "<L>:<L octets bruts>"
//
// Compatibilité Lua 5.1 stricte (Redis 7 + miniredis).
var mgetInt64StringsPackedScript = goredis.NewScript(`
local prefix = ARGV[1] .. ':'
local csv = ARGV[2]
local keys = {}
local n = 0
for id in string.gmatch(csv, '[^,]+') do
	n = n + 1
	keys[n] = prefix .. id
end
if n == 0 then
	return ''
end
local vals = redis.call('MGET', unpack(keys))
local out = {}
for i = 1, n do
	local v = vals[i]
	if v == false or v == nil then
		out[i] = '-1:'
	else
		out[i] = tostring(#v) .. ':' .. v
	end
end
return table.concat(out)
`)

// setManyRawInt64PackedScript dépaquette un unique blob "<id>:<len>:<bytes>..." dans ARGV[3]
// et exécute SET (avec PX si ttlMs > 0) pour chaque paire en 1 seul appel EVALSHA.
// Compatibilité Lua 5.1 stricte (Redis 7 + miniredis).
var setManyRawInt64PackedScript = goredis.NewScript(`
local prefix = ARGV[1] .. ':'
local ttlMs = tonumber(ARGV[2])
local blob = ARGV[3]
local blen = #blob
local pos = 1
while pos <= blen do
	local c1 = string.find(blob, ':', pos, true)
	if not c1 then
		return redis.error_reply('ERR malformed packed payload (id)')
	end
	local id = string.sub(blob, pos, c1 - 1)
	local c2 = string.find(blob, ':', c1 + 1, true)
	if not c2 then
		return redis.error_reply('ERR malformed packed payload (len)')
	end
	local vlen = tonumber(string.sub(blob, c1 + 1, c2 - 1))
	if not vlen or vlen < 0 or c2 + vlen > blen then
		return redis.error_reply('ERR malformed packed payload (bounds)')
	end
	local val = string.sub(blob, c2 + 1, c2 + vlen)
	if ttlMs > 0 then
		redis.call('SET', prefix .. id, val, 'PX', ttlMs)
	else
		redis.call('SET', prefix .. id, val)
	end
	pos = c2 + vlen + 1
end
return 1
`)

// MGetInt64StringsPacked lit un lot de clés "prefix:id" en 1 RTT avec un minimum d'allocations :
// sur Standalone/Sentinel (> 1 ID), utilise un script Lua renvoyant un unique bulk string
// longueur-préfixé (évite les ~3*N allocations de boxing interface{} de go-redis MGet).
// Bascule automatiquement sur MGetInt64Strings (Cluster-safe / FakeRedisServer) en cas de Cluster
// ou d'indisponibilité EVALSHA (y compris goredis.Nil sur FakeRedisServer).
func (c *Collection) MGetInt64StringsPacked(ctx context.Context, ids []int64) ([]string, []bool, error) {
	if err := c.checkReady(); err != nil {
		return nil, nil, err
	}
	if len(ids) == 0 {
		return nil, nil, nil
	}
	if len(ids) == 1 || redisgo.IsClusterClient(c.client) {
		return c.mgetInt64StringsDirect(ctx, ids)
	}
	return c.mgetInt64StringsPackedOrFallback(ctx, ids)
}

func (c *Collection) mgetInt64StringsPackedOrFallback(ctx context.Context, ids []int64) ([]string, []bool, error) {
	raws := make([]string, len(ids))
	found := make([]bool, len(ids))

	for start := 0; start < len(ids); start += defaultBatchChunkSize {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		end := start + defaultBatchChunkSize
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]

		buf := mgetPackedBufPool.Get().(*bytes.Buffer)
		buf.Reset()
		buf.Grow(len(chunk) * 20)
		csvBytes := buf.AvailableBuffer()
		for i, id := range chunk {
			if i > 0 {
				csvBytes = append(csvBytes, ',')
			}
			csvBytes = strconv.AppendInt(csvBytes, id, 10)
		}
		csvStr := unsafe.String(unsafe.SliceData(csvBytes), len(csvBytes))

		packed, errLua := mgetInt64StringsPackedScript.Run(ctx, c.client, nil, c.Prefix, csvStr).Text()
		releaseMGetPackedBuf(buf)

		if errLua != nil {
			if numan_error.Is(errLua, goredis.Nil) || goredis.HasErrorPrefix(errLua, "NOSCRIPT") || goredis.HasErrorPrefix(errLua, "ERR unknown command") {
				return c.mgetInt64StringsDirect(ctx, ids)
			}
			// Repli sûr sur mgetInt64StringsDirect pour tout autre mode fake/non-Lua tant que le contexte est valide.
			if ctx.Err() == nil {
				return c.mgetInt64StringsDirect(ctx, ids)
			}
			return nil, nil, errLua
		}

		if !unpackMGetStringsInto(packed, raws[start:end], found[start:end]) {
			return c.mgetInt64StringsDirect(ctx, ids)
		}
	}

	return raws, found, nil
}

// unpackMGetStringsInto décode un blob "<len>:<bytes>..." (ou "-1:" pour absent) en sous-tranches
// zéro-allocation de `packed`. Retourne false si le flux est tronqué ou incohérent.
func unpackMGetStringsInto(packed string, dstRaws []string, dstFound []bool) bool {
	pos := 0
	plen := len(packed)
	for i := range dstRaws {
		if pos >= plen {
			return false
		}
		if pos+3 <= plen && packed[pos] == '-' && packed[pos+1] == '1' && packed[pos+2] == ':' {
			dstRaws[i] = ""
			dstFound[i] = false
			pos += 3
			continue
		}
		colon := pos
		for colon < plen && packed[colon] != ':' {
			colon++
		}
		if colon == pos || colon >= plen {
			return false
		}
		vlen := 0
		for j := pos; j < colon; j++ {
			ch := packed[j]
			if ch < '0' || ch > '9' {
				return false
			}
			vlen = vlen*10 + int(ch-'0')
		}
		vstart := colon + 1
		vend := vstart + vlen
		if vend > plen {
			return false
		}
		dstRaws[i] = packed[vstart:vend]
		dstFound[i] = true
		pos = vend
	}
	return pos == plen
}

// SetManyRawPacked enregistre un lot de payloads déjà sérialisés avec le TTL par défaut de la collection.
func (c *Collection) SetManyRawPacked(ctx context.Context, items []EncodedInt64Item) error {
	return c.SetManyRawWithTTLPacked(ctx, items, c.DefaultTTL)
}

// SetManyRawWithTTLPacked enregistre un lot de payloads bruts avec un TTL explicite en 1 RTT :
// sur Standalone/Sentinel (> 1 item), compresse tous les (ID, Data) dans un unique argument string
// pour EVALSHA (3 args fixes au lieu de 2 + 2*N arguments interface{} boxés).
// Bascule automatiquement sur SetManyRawWithTTL (pipeline Cluster-safe / FakeRedisServer) en cas de Cluster
// ou d'erreur EVALSHA (y compris goredis.Nil sur FakeRedisServer).
func (c *Collection) SetManyRawWithTTLPacked(ctx context.Context, items []EncodedInt64Item, ttl time.Duration) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}
	if len(items) == 1 || redisgo.IsClusterClient(c.client) {
		return c.setManyRawWithTTLDirect(ctx, items, ttl)
	}
	return c.setManyRawWithTTLPackedOrFallback(ctx, items, ttl)
}

func (c *Collection) setManyRawWithTTLPackedOrFallback(ctx context.Context, items []EncodedInt64Item, ttl time.Duration) error {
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

		totalLen := 0
		for _, it := range chunk {
			totalLen += 24 + len(it.Data)
		}

		buf := mgetPackedBufPool.Get().(*bytes.Buffer)
		buf.Reset()
		buf.Grow(totalLen)
		blob := buf.AvailableBuffer()
		for _, it := range chunk {
			blob = strconv.AppendInt(blob, it.ID, 10)
			blob = append(blob, ':')
			blob = strconv.AppendInt(blob, int64(len(it.Data)), 10)
			blob = append(blob, ':')
			blob = append(blob, it.Data...)
		}
		blobStr := unsafe.String(unsafe.SliceData(blob), len(blob))

		errLua := setManyRawInt64PackedScript.Run(ctx, c.client, nil, c.Prefix, ttlMs, blobStr).Err()
		releaseMGetPackedBuf(buf)

		if errLua != nil {
			if numan_error.Is(errLua, goredis.Nil) || goredis.HasErrorPrefix(errLua, "NOSCRIPT") || goredis.HasErrorPrefix(errLua, "ERR unknown command") {
				return c.setManyRawWithTTLDirect(ctx, items[start:], ttl)
			}
			if ctx.Err() == nil {
				return c.setManyRawWithTTLDirect(ctx, items[start:], ttl)
			}
			return errLua
		}
	}

	return nil
}
