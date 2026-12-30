package redis

import (
	"bytes"
	"context"
	"strconv"
	"strings"
	"sync"
	"unsafe"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	goredis "github.com/redis/go-redis/v9"
)

// buildInt64KeysSlab construit un lot de clés "prefix:id" en 1 seule allocation []byte + 1 slice []string
// au lieu de N allocations de chaînes via KeyInt64.
func buildInt64KeysSlab(prefix string, ids []int64) []string {
	if len(ids) == 0 {
		return nil
	}
	buf := make([]byte, 0, len(ids)*(len(prefix)+20))
	ends := make([]int, len(ids))
	for i, id := range ids {
		buf = append(buf, prefix...)
		buf = append(buf, ':')
		buf = strconv.AppendInt(buf, id, 10)
		ends[i] = len(buf)
	}
	slab := unsafe.String(unsafe.SliceData(buf), len(buf))
	keys := make([]string, len(ids))
	start := 0
	for i, end := range ends {
		keys[i] = slab[start:end]
		start = end
	}
	return keys
}

// buildCompositeInt64KeysSlab construit un lot de clés "prefix:firstID:secondID" en 1 seule allocation []byte
// + 1 slice []string au lieu de N allocations de chaînes via KeyCompositeInt64.
func buildCompositeInt64KeysSlab(prefix string, firstID int64, secondIDs []int64) []string {
	if len(secondIDs) == 0 {
		return nil
	}
	var headStack [64]byte
	head := headStack[:0]
	head = append(head, prefix...)
	head = append(head, ':')
	head = strconv.AppendInt(head, firstID, 10)
	head = append(head, ':')

	buf := make([]byte, 0, len(secondIDs)*(len(head)+20))
	ends := make([]int, len(secondIDs))
	for i, sid := range secondIDs {
		buf = append(buf, head...)
		buf = strconv.AppendInt(buf, sid, 10)
		ends[i] = len(buf)
	}
	slab := unsafe.String(unsafe.SliceData(buf), len(buf))
	keys := make([]string, len(secondIDs))
	start := 0
	for i, end := range ends {
		keys[i] = slab[start:end]
		start = end
	}
	return keys
}

var batchHGetRelationsScript = goredis.NewScript(`
local prefix = ARGV[1]
local callerField = ARGV[2]
local out = {}
for i = 3, #ARGV do
	local v = redis.call('HGET', prefix .. ':' .. ARGV[i], callerField)
	if v ~= false and v ~= nil then
		out[#out+1] = i - 3
		out[#out+1] = v
	end
end
return out
`)

var batchGetMsgReactionsScript = goredis.NewScript(`
local countsPrefix = ARGV[1]
local userPrefix = ARGV[2]
local callerField = ARGV[3]
local out = {}
for i = 4, #ARGV do
	local id = ARGV[i]
	local counts = redis.call('HGETALL', countsPrefix .. ':' .. id)
	local ureact = redis.call('HGET', userPrefix .. ':' .. id, callerField)
	local hasCounts = (#counts > 0)
	local hasUser = (ureact ~= false and ureact ~= nil and ureact ~= '')
	if hasCounts or hasUser then
		out[#out+1] = i - 4
		if hasUser then out[#out+1] = ureact else out[#out+1] = '' end
		out[#out+1] = #counts
		for j = 1, #counts do
			out[#out+1] = counts[j]
		end
	end
end
return out
`)

// MemberSpeedCacheWrite décrit une écriture ConvMembers dans un pipeline Redis.
type MemberSpeedCacheWrite struct {
	ConversationID int64
	UserID         int64
	Role           int
	Data           any
}

// MGetCompositeInt64 lit un lot de clés "prefix:firstID:secondID" en 1 RTT (MGET Standalone ou Pipeline Cluster)
// sans fmt.Sprintf, sans map intermédiaire et sans copie string -> []byte.
func (c *Collection) MGetCompositeInt64(ctx context.Context, firstID int64, secondIDs []int64) ([]string, []bool, error) {
	if err := c.checkReady(); err != nil {
		return nil, nil, err
	}
	if len(secondIDs) == 0 {
		return nil, nil, nil
	}
	keys := buildCompositeInt64KeysSlab(c.Prefix, firstID, secondIDs)
	vals, err := mgetKeysClusterSafe(ctx, c.client, keys)
	if err != nil {
		return nil, nil, err
	}
	raws := make([]string, len(vals))
	found := make([]bool, len(vals))
	for i, v := range vals {
		if v == nil {
			continue
		}
		switch s := v.(type) {
		case string:
			raws[i] = s
			found[i] = true
		case []byte:
			raws[i] = string(s)
			found[i] = true
		}
	}
	return raws, found, nil
}

// MGetExistsInt64 vérifie l'existence d'un lot de clés entières en 1 RTT sans allouer ni copier les valeurs.
func (c *Collection) MGetExistsInt64(ctx context.Context, ids []int64) ([]bool, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	keys := buildInt64KeysSlab(c.Prefix, ids)
	vals, err := mgetKeysClusterSafe(ctx, c.client, keys)
	if err != nil {
		return nil, err
	}
	found := make([]bool, len(vals))
	for i, v := range vals {
		if v != nil {
			found[i] = true
		}
	}
	return found, nil
}

// MGetInt64Strings lit un lot de clés "prefix:id" en 1 RTT et retourne des slices alignées
// sans allocation de map ni copie []byte(str), en privilégiant le chemin Lua packé sur Standalone/Sentinel
// (0 boxing interface{} par clé) et le MGET/Pipeline Cluster-safe en repli.
func (c *Collection) MGetInt64Strings(ctx context.Context, ids []int64) ([]string, []bool, error) {
	if err := c.checkReady(); err != nil {
		return nil, nil, err
	}
	if len(ids) == 0 {
		return nil, nil, nil
	}
	if len(ids) > 1 && !redisgo.IsClusterClient(c.client) {
		return c.mgetInt64StringsPackedOrFallback(ctx, ids)
	}
	return c.mgetInt64StringsDirect(ctx, ids)
}

func (c *Collection) mgetInt64StringsDirect(ctx context.Context, ids []int64) ([]string, []bool, error) {
	keys := buildInt64KeysSlab(c.Prefix, ids)
	vals, err := mgetKeysClusterSafe(ctx, c.client, keys)
	if err != nil {
		return nil, nil, err
	}
	raws := make([]string, len(vals))
	found := make([]bool, len(vals))
	for i, v := range vals {
		if v == nil {
			continue
		}
		switch s := v.(type) {
		case string:
			raws[i] = s
			found[i] = true
		case []byte:
			raws[i] = string(s)
			found[i] = true
		}
	}
	return raws, found, nil
}

// BatchHGetRelations lit en 1 RTT l'état relationnel L1 `HGET speed_relations:{targetID} {callerID}`
// pour une liste de targetIDs. Utilise EVALSHA sur Standalone/Sentinel (1 seule commande, zéro allocation sur miss)
// et un pipeline Cluster-safe sinon. Les clés absentes ont found[i] == false.
func BatchHGetRelations(ctx context.Context, targetIDs []int64, callerID int64) ([]string, []bool, error) {
	if SpeedRelations == nil {
		return nil, nil, ErrNotInitialized
	}
	if err := SpeedRelations.checkReady(); err != nil {
		return nil, nil, err
	}
	if len(targetIDs) == 0 {
		return nil, nil, nil
	}

	callerField := strconv.FormatInt(callerID, 10)

	// Fast-path Standalone/Sentinel : 1 seul EVALSHA au lieu de N commandes pipelinées.
	if len(targetIDs) > 1 && !redisgo.IsClusterClient(SpeedRelations.client) {
		args := make([]any, 2+len(targetIDs))
		args[0] = SpeedRelations.Prefix
		args[1] = callerField
		for i, tid := range targetIDs {
			args[2+i] = tid
		}
		res, errLua := batchHGetRelationsScript.Run(ctx, SpeedRelations.client, nil, args...).Slice()
		if errLua == nil {
			raws := make([]string, len(targetIDs))
			found := make([]bool, len(targetIDs))
			for j := 0; j+1 < len(res); j += 2 {
				idx, okIdx := res[j].(int64)
				if !okIdx || idx < 0 || int(idx) >= len(targetIDs) {
					continue
				}
				if s, okStr := res[j+1].(string); okStr {
					raws[idx] = s
					found[idx] = true
				}
			}
			return raws, found, nil
		}
	}

	keys := buildInt64KeysSlab(SpeedRelations.Prefix, targetIDs)
	pipe := SpeedRelations.client.Pipeline()
	cmds := make([]*goredis.StringCmd, len(targetIDs))
	for i, k := range keys {
		cmds[i] = pipe.HGet(ctx, k, callerField)
	}
	_, _ = pipe.Exec(ctx)

	raws := make([]string, len(targetIDs))
	found := make([]bool, len(targetIDs))
	for i, cmd := range cmds {
		val, err := cmd.Result()
		if err != nil {
			if numan_error.Is(err, goredis.Nil) {
				continue
			}
			return nil, nil, err
		}
		raws[i] = val
		found[i] = true
	}
	return raws, found, nil
}

// BatchHSetRelations écrit en 1 RTT (Pipeline) l'état relationnel L1 `HSET speed_relations:{targetID} {callerID} {state}`
// pour un lot de targetIDs.
var batchHSetRelationsScript = goredis.NewScript(`
local prefix = ARGV[1]
local callerField = ARGV[2]
for i = 3, #ARGV, 2 do
	redis.call('HSET', prefix .. ':' .. ARGV[i], callerField, ARGV[i+1])
end
return 1
`)

func BatchHSetRelations(ctx context.Context, statesByTarget map[int64]int, callerID int64) error {
	if SpeedRelations == nil {
		return ErrNotInitialized
	}
	if err := SpeedRelations.checkReady(); err != nil {
		return err
	}
	if len(statesByTarget) == 0 {
		return nil
	}

	callerField := strconv.FormatInt(callerID, 10)
	if len(statesByTarget) > 1 && !redisgo.IsClusterClient(SpeedRelations.client) {
		args := make([]any, 2+len(statesByTarget)*2)
		args[0] = SpeedRelations.Prefix
		args[1] = callerField
		idx := 2
		for tid, state := range statesByTarget {
			args[idx] = tid
			args[idx+1] = state
			idx += 2
		}
		if err := batchHSetRelationsScript.Run(ctx, SpeedRelations.client, nil, args...).Err(); err == nil {
			return nil
		}
	}

	pipe := SpeedRelations.client.Pipeline()
	for tid, state := range statesByTarget {
		pipe.HSet(ctx, SpeedRelations.KeyInt64(tid), callerField, state)
	}
	_, err := pipe.Exec(ctx)
	return err
}

// HGetBilateralRelations lit en 1 RTT (Pipeline sur CoreClient) les deux sens relationnels L1
// entre callerID et targetID (`targetID->callerID` et `callerID->targetID`).
func HGetBilateralRelations(ctx context.Context, callerID, targetID int64) (viewerToTarget string, okV2T bool, targetToViewer string, okT2V bool, err error) {
	if SpeedRelations == nil {
		return "", false, "", false, ErrNotInitialized
	}
	if err := SpeedRelations.checkReady(); err != nil {
		return "", false, "", false, err
	}

	pipe := SpeedRelations.client.Pipeline()
	v2tCmd := pipe.HGet(ctx, SpeedRelations.KeyInt64(targetID), strconv.FormatInt(callerID, 10))
	t2vCmd := pipe.HGet(ctx, SpeedRelations.KeyInt64(callerID), strconv.FormatInt(targetID, 10))
	_, _ = pipe.Exec(ctx)

	if val, e := v2tCmd.Result(); e == nil {
		viewerToTarget = val
		okV2T = true
	} else if !numan_error.Is(e, goredis.Nil) {
		return "", false, "", false, e
	}

	if val, e := t2vCmd.Result(); e == nil {
		targetToViewer = val
		okT2V = true
	} else if !numan_error.Is(e, goredis.Nil) {
		return "", false, "", false, e
	}

	return viewerToTarget, okV2T, targetToViewer, okT2V, nil
}

// RelationIndexKey construit la clé logique "in:{state}:{userID}" ou "out:{state}:{userID}"
// sans fmt.Sprintf ni allocation intermédiaire sur le heap.
func RelationIndexKey(direction string, state int, userID int64) string {
	var stack [64]byte
	buf := stack[:0]
	buf = append(buf, direction...)
	buf = append(buf, ':')
	buf = strconv.AppendInt(buf, int64(state), 10)
	buf = append(buf, ':')
	buf = strconv.AppendInt(buf, userID, 10)
	return string(buf)
}

func relationIndexFullKey(prefix, direction string, state int, userID int64) string {
	var stack [128]byte
	buf := stack[:0]
	buf = append(buf, prefix...)
	buf = append(buf, ':')
	buf = append(buf, direction...)
	buf = append(buf, ':')
	buf = strconv.AppendInt(buf, int64(state), 10)
	buf = append(buf, ':')
	buf = strconv.AppendInt(buf, userID, 10)
	return string(buf)
}

// UpdateRelationStateResult expose les erreurs individuelles des commandes pipelinées
// afin que la couche cache_service conserve exactement la même sémantique d'erreur/avertissement.
type UpdateRelationStateResult struct {
	HSetErr          error
	ZRemErrs         [5]error
	PrimaryZAddErr   error
	SecondaryZAddErr error
}

// UpdateRelationStatePipeline met à jour en 1 seul RTT (Pipeline CoreClient) la map O(1)
// SpeedRelations et les index temporels ZSET SpeedRelationsIndex (nettoyage défensif des 5 clés
// + insertion dans les clés cibles).
func UpdateRelationStatePipeline(
	ctx context.Context,
	targetID, callerID int64,
	newRelationState int,
	timestampMs int64,
	followState, friendState, blockedState int,
) (UpdateRelationStateResult, error) {
	var res UpdateRelationStateResult
	if SpeedRelations == nil || SpeedRelationsIndex == nil {
		return res, ErrNotInitialized
	}
	if err := SpeedRelations.checkReady(); err != nil {
		return res, err
	}
	if err := SpeedRelationsIndex.checkReady(); err != nil {
		return res, err
	}

	callerIDString := strconv.FormatInt(callerID, 10)
	targetIDString := strconv.FormatInt(targetID, 10)
	prefix := SpeedRelationsIndex.Prefix
	timestampScore := float64(timestampMs)

	followInKey := relationIndexFullKey(prefix, "in", followState, targetID)
	followOutKey := relationIndexFullKey(prefix, "out", followState, callerID)
	friendInKey := relationIndexFullKey(prefix, "in", friendState, targetID)
	friendOutKey := relationIndexFullKey(prefix, "out", friendState, callerID)
	blockedOutKey := relationIndexFullKey(prefix, "out", blockedState, callerID)

	pipe := SpeedRelations.client.Pipeline()
	var hsetCmd *goredis.IntCmd
	if newRelationState == 0 {
		// NL-9 : aucune entrée "0" pour les relations inexistantes — suppression explicite du champ Hash.
		hsetCmd = pipe.HDel(ctx, SpeedRelations.KeyInt64(targetID), callerIDString)
	} else {
		hsetCmd = pipe.HSet(ctx, SpeedRelations.KeyInt64(targetID), callerIDString, newRelationState)
	}
	zremCmds := [5]*goredis.IntCmd{
		pipe.ZRem(ctx, followInKey, callerIDString),
		pipe.ZRem(ctx, followOutKey, targetIDString),
		pipe.ZRem(ctx, friendInKey, callerIDString),
		pipe.ZRem(ctx, friendOutKey, targetIDString),
		pipe.ZRem(ctx, blockedOutKey, targetIDString),
	}

	var primaryAddCmd *goredis.IntCmd
	var secondaryAddCmd *goredis.IntCmd
	switch newRelationState {
	case followState:
		primaryAddCmd = pipe.ZAdd(ctx, followInKey, goredis.Z{Score: timestampScore, Member: callerIDString})
		secondaryAddCmd = pipe.ZAdd(ctx, followOutKey, goredis.Z{Score: timestampScore, Member: targetIDString})
	case friendState:
		primaryAddCmd = pipe.ZAdd(ctx, friendInKey, goredis.Z{Score: timestampScore, Member: callerIDString})
		secondaryAddCmd = pipe.ZAdd(ctx, friendOutKey, goredis.Z{Score: timestampScore, Member: targetIDString})
	case blockedState:
		primaryAddCmd = pipe.ZAdd(ctx, blockedOutKey, goredis.Z{Score: timestampScore, Member: targetIDString})
	}

	_, _ = pipe.Exec(ctx)

	res.HSetErr = hsetCmd.Err()
	for i, cmd := range zremCmds {
		res.ZRemErrs[i] = cmd.Err()
	}
	if primaryAddCmd != nil {
		res.PrimaryZAddErr = primaryAddCmd.Err()
	}
	if secondaryAddCmd != nil {
		res.SecondaryZAddErr = secondaryAddCmd.Err()
	}
	return res, nil
}

func isNoScriptErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "NOSCRIPT")
}

const maxSpeedCacheLuaChunk = 500

var smembersPackedInt64Script = goredis.NewScript(`
local m = redis.call('SMEMBERS', KEYS[1])
if #m == 0 then return '' end
return table.concat(m, ',')
`)

var mgetCompositePackedScript = goredis.NewScript(`
local base = ARGV[1] .. ':' .. ARGV[2] .. ':'
local csv = ARGV[3]
local keys = {}
local n = 0
for sid in string.gmatch(csv, '[^,]+') do
	n = n + 1
	keys[n] = base .. sid
end
if n == 0 then return '' end
local vals = redis.call('mget', unpack(keys))
local parts = {}
for i = 1, n do
	local v = vals[i]
	if v ~= false and v ~= nil then
		parts[i] = tostring(#v) .. ':' .. v
	else
		parts[i] = '0:'
	end
end
return table.concat(parts)
`)

// speedCacheNewMessageL1FastScript exécute l'intégralité du fan-out Speed Cache en 1 seul RTT côté serveur
// (Standalone/Sentinel uniquement) :
//  1. SMEMBERS ConvParticipants (retourne ” si vide -> Go exécute le fallback L2/L3)
//  2. SET ConvMeta (si fourni)
//  3. Pour chaque participant : ZADD+ZCARD+ZREMRANGEBYRANK+EXPIRE UserInbox + SET InboxActivity
//  4. Pour chaque destinataire (pid ~= senderID) : GET ConvMembers + patch binaire MsgPack en place
//     de "unread_count" += unreadDelta (0 cmsgpack -> préserve bit-à-bit tous les Snowflake int64) + SET.
//     Toute clé absente ou encodage non standard est renvoyée dans missingCSV pour le fallback L2/L3 Go.
//
// Commandes en minuscules pour ne jamais collisionner avec les heuristiques FakeRedisServer.
var speedCacheNewMessageL1FastScript = goredis.NewScript(`
local partKey = KEYS[1]
local inboxPrefix = ARGV[1] .. ':'
local actPrefix = ARGV[2] .. ':'
local memPrefix = ARGV[3] .. ':' .. ARGV[4] .. ':'
local convID = ARGV[4]
local senderID = ARGV[5]
local delta = tonumber(ARGV[6])
local score = tonumber(ARGV[7])
local maxInbox = tonumber(ARGV[8])
local inboxTTL = tonumber(ARGV[9])
local actTTLMs = tonumber(ARGV[10])
local memTTLMs = tonumber(ARGV[11])
local nowMsStr = ARGV[12]
local convMetaKey = ARGV[13]
local convMetaRaw = ARGV[14]
local convMetaTTLMs = tonumber(ARGV[15])

local parts = redis.call('smembers', partKey)
if #parts == 0 then
	return ''
end

if convMetaKey ~= '' and convMetaRaw ~= '' then
	if convMetaTTLMs > 0 then
		redis.call('set', convMetaKey, convMetaRaw, 'PX', convMetaTTLMs)
	else
		redis.call('set', convMetaKey, convMetaRaw)
	end
end

local function skipVal(s, pos, slen)
	if pos > slen then return nil end
	local b = string.byte(s, pos)
	if b <= 0x7f or b >= 0xe0 or b == 0xc0 or b == 0xc2 or b == 0xc3 then
		return pos + 1
	elseif b >= 0xa0 and b <= 0xbf then
		local e = pos + 1 + (b - 0xa0)
		if e > slen + 1 then return nil end
		return e
	elseif b >= 0x90 and b <= 0x9f then
		local cnt = b - 0x90
		pos = pos + 1
		for _ = 1, cnt do
			pos = skipVal(s, pos, slen)
			if not pos then return nil end
		end
		return pos
	elseif b >= 0x80 and b <= 0x8f then
		local cnt = b - 0x80
		pos = pos + 1
		for _ = 1, cnt * 2 do
			pos = skipVal(s, pos, slen)
			if not pos then return nil end
		end
		return pos
	elseif b == 0xcc or b == 0xd0 then
		return pos + 2
	elseif b == 0xcd or b == 0xd1 or b == 0xd4 then
		return pos + 3
	elseif b == 0xd5 then
		return pos + 4
	elseif b == 0xce or b == 0xd2 or b == 0xca then
		return pos + 5
	elseif b == 0xd6 then
		return pos + 6
	elseif b == 0xcf or b == 0xd3 or b == 0xcb then
		return pos + 9
	elseif b == 0xd7 then
		return pos + 10
	elseif b == 0xd8 then
		return pos + 18
	elseif b == 0xc4 or b == 0xd9 then
		if pos + 1 > slen then return nil end
		return pos + 2 + string.byte(s, pos + 1)
	elseif b == 0xc5 or b == 0xda then
		if pos + 2 > slen then return nil end
		local b1, b2 = string.byte(s, pos + 1, pos + 2)
		return pos + 3 + b1 * 256 + b2
	elseif b == 0xc6 or b == 0xdb then
		if pos + 4 > slen then return nil end
		local b1, b2, b3, b4 = string.byte(s, pos + 1, pos + 4)
		return pos + 5 + ((b1 * 256 + b2) * 256 + b3) * 256 + b4
	elseif b == 0xc7 then
		if pos + 2 > slen then return nil end
		return pos + 3 + string.byte(s, pos + 1)
	elseif b == 0xc8 then
		if pos + 3 > slen then return nil end
		local b1, b2 = string.byte(s, pos + 1, pos + 2)
		return pos + 4 + b1 * 256 + b2
	elseif b == 0xc9 then
		if pos + 5 > slen then return nil end
		local b1, b2, b3, b4 = string.byte(s, pos + 1, pos + 4)
		return pos + 6 + ((b1 * 256 + b2) * 256 + b3) * 256 + b4
	elseif b == 0xdc then
		if pos + 2 > slen then return nil end
		local b1, b2 = string.byte(s, pos + 1, pos + 2)
		local cnt = b1 * 256 + b2
		pos = pos + 3
		for _ = 1, cnt do
			pos = skipVal(s, pos, slen)
			if not pos then return nil end
		end
		return pos
	elseif b == 0xde then
		if pos + 2 > slen then return nil end
		local b1, b2 = string.byte(s, pos + 1, pos + 2)
		local cnt = b1 * 256 + b2
		pos = pos + 3
		for _ = 1, cnt * 2 do
			pos = skipVal(s, pos, slen)
			if not pos then return nil end
		end
		return pos
	end
	return nil
end

local function patchUnreadCount(raw, add)
	local slen = #raw
	if slen < 2 then return nil end
	local b0 = string.byte(raw, 1)
	local mapLen, pos
	if b0 >= 0x80 and b0 <= 0x8f then
		mapLen = b0 - 0x80
		pos = 2
	elseif b0 == 0xde and slen >= 3 then
		local b1, b2 = string.byte(raw, 2, 3)
		mapLen = b1 * 256 + b2
		pos = 4
	else
		return nil
	end
	for _ = 1, mapLen do
		if pos > slen then return nil end
		local kb = string.byte(raw, pos)
		local kstart, kend
		if kb >= 0xa0 and kb <= 0xbf then
			local kl = kb - 0xa0
			kstart = pos + 1
			kend = kstart + kl - 1
			pos = kend + 1
		elseif kb == 0xd9 and pos + 1 <= slen then
			local kl = string.byte(raw, pos + 1)
			kstart = pos + 2
			kend = kstart + kl - 1
			pos = kend + 1
		else
			return nil
		end
		if pos > slen then return nil end
		if (kend - kstart + 1) == 12 and string.sub(raw, kstart, kend) == 'unread_count' then
			local vstart = pos
			local vb = string.byte(raw, pos)
			local oldVal, vend
			if vb <= 0x7f then
				oldVal = vb
				vend = pos + 1
			elseif vb == 0xcc and pos + 1 <= slen then
				oldVal = string.byte(raw, pos + 1)
				vend = pos + 2
			elseif vb == 0xcd and pos + 2 <= slen then
				local b1, b2 = string.byte(raw, pos + 1, pos + 2)
				oldVal = b1 * 256 + b2
				vend = pos + 3
			elseif vb == 0xce and pos + 4 <= slen then
				local b1, b2, b3, b4 = string.byte(raw, pos + 1, pos + 4)
				oldVal = ((b1 * 256 + b2) * 256 + b3) * 256 + b4
				vend = pos + 5
			elseif vb == 0xd0 and pos + 1 <= slen then
				local v = string.byte(raw, pos + 1)
				if v >= 128 then return nil end
				oldVal = v
				vend = pos + 2
			elseif vb == 0xd1 and pos + 2 <= slen then
				local b1, b2 = string.byte(raw, pos + 1, pos + 2)
				if b1 >= 128 then return nil end
				oldVal = b1 * 256 + b2
				vend = pos + 3
			elseif vb == 0xd2 and pos + 4 <= slen then
				local b1, b2, b3, b4 = string.byte(raw, pos + 1, pos + 4)
				if b1 >= 128 then return nil end
				oldVal = ((b1 * 256 + b2) * 256 + b3) * 256 + b4
				vend = pos + 5
			else
				return nil
			end
			local nv = oldVal + add
			if nv < 0 or nv > 2147483647 then return nil end
			local enc
			if nv <= 127 then
				enc = string.char(nv)
			elseif nv <= 255 then
				enc = string.char(0xcc, nv)
			elseif nv <= 65535 then
				enc = string.char(0xcd, math.floor(nv / 256), nv % 256)
			else
				local c4 = nv % 256
				local r = (nv - c4) / 256
				local c3 = r % 256
				r = (r - c3) / 256
				local c2 = r % 256
				local c1 = (r - c2) / 256
				enc = string.char(0xce, c1, c2, c3, c4)
			end
			return string.sub(raw, 1, vstart - 1) .. enc .. string.sub(raw, vend)
		end
		pos = skipVal(raw, pos, slen)
		if not pos then return nil end
	end
	return nil
end

local recipients = {}
local rCount = 0
local missing = {}
local mCount = 0

for i = 1, #parts do
	local pid = parts[i]
	local ikey = inboxPrefix .. pid
	redis.call('zadd', ikey, score, convID)
	local sz = redis.call('zcard', ikey)
	if sz > maxInbox then
		redis.call('zremrangebyrank', ikey, 0, sz - maxInbox - 1)
	end
	if inboxTTL > 0 then
		redis.call('expire', ikey, inboxTTL)
	end
	local akey = actPrefix .. pid
	if actTTLMs > 0 then
		redis.call('set', akey, nowMsStr, 'PX', actTTLMs)
	else
		redis.call('set', akey, nowMsStr)
	end
	if pid ~= senderID then
		rCount = rCount + 1
		recipients[rCount] = pid
		local mkey = memPrefix .. pid
		local raw = redis.call('get', mkey)
		if raw ~= false and raw ~= nil then
			local patched = patchUnreadCount(raw, delta)
			if patched ~= nil then
				if memTTLMs > 0 then
					redis.call('set', mkey, patched, 'PX', memTTLMs)
				else
					redis.call('set', mkey, patched)
				end
			else
				mCount = mCount + 1
				missing[mCount] = pid
			end
		else
			mCount = mCount + 1
			missing[mCount] = pid
		end
	end
end

local recCSV = ''
if rCount > 0 then recCSV = table.concat(recipients, ',') end
local misCSV = ''
if mCount > 0 then misCSV = table.concat(missing, ',') end
return 'OK|' .. recCSV .. '|' .. misCSV
`)

var speedCacheNewMessageBatchScript = goredis.NewScript(`
local inboxPrefix = ARGV[1] .. ':'
local actPrefix = ARGV[2] .. ':'
local memPrefix = ARGV[3] .. ':' .. ARGV[4] .. ':'
local convID = ARGV[4]
local score = tonumber(ARGV[5])
local maxInbox = tonumber(ARGV[6])
local inboxTTL = tonumber(ARGV[7])
local actTTLMs = tonumber(ARGV[8])
local memTTLMs = tonumber(ARGV[9])
local nowMsStr = ARGV[10]
local convMetaKey = ARGV[11]
local convMetaRaw = ARGV[12]
local convMetaTTLMs = tonumber(ARGV[13])
local partKey = ARGV[14]
local partTTLMs = tonumber(ARGV[15])
local partsCSV = ARGV[16]
local membersBlob = ARGV[17]

if convMetaKey ~= '' and convMetaRaw ~= '' then
	if convMetaTTLMs > 0 then
		redis.call('set', convMetaKey, convMetaRaw, 'PX', convMetaTTLMs)
	else
		redis.call('set', convMetaKey, convMetaRaw)
	end
end

if partsCSV ~= '' then
	local saddArgs = nil
	local sCount = 0
	if partKey ~= '' then
		saddArgs = {}
	end
	for pid in string.gmatch(partsCSV, '[^,]+') do
		if saddArgs ~= nil then
			sCount = sCount + 1
			saddArgs[sCount] = pid
		end
		local ikey = inboxPrefix .. pid
		redis.call('zadd', ikey, score, convID)
		local sz = redis.call('zcard', ikey)
		if sz > maxInbox then
			redis.call('zremrangebyrank', ikey, 0, sz - maxInbox - 1)
		end
		if inboxTTL > 0 then
			redis.call('expire', ikey, inboxTTL)
		end
		local akey = actPrefix .. pid
		if actTTLMs > 0 then
			redis.call('set', akey, nowMsStr, 'PX', actTTLMs)
		else
			redis.call('set', akey, nowMsStr)
		end
	end
	if saddArgs ~= nil and sCount > 0 then
		redis.call('sadd', partKey, unpack(saddArgs))
		if partTTLMs > 0 then
			redis.call('pexpire', partKey, partTTLMs)
		end
	end
end

local blen = #membersBlob
local pos = 1
while pos <= blen do
	local c1 = string.find(membersBlob, ':', pos, true)
	if not c1 then break end
	local uid = string.sub(membersBlob, pos, c1 - 1)
	local c2 = string.find(membersBlob, ':', c1 + 1, true)
	if not c2 then break end
	local vlen = tonumber(string.sub(membersBlob, c1 + 1, c2 - 1))
	if not vlen or vlen < 0 or c2 + vlen > blen then break end
	local val = string.sub(membersBlob, c2 + 1, c2 + vlen)
	if memTTLMs > 0 then
		redis.call('set', memPrefix .. uid, val, 'PX', memTTLMs)
	else
		redis.call('set', memPrefix .. uid, val)
	end
	pos = c2 + vlen + 1
end
return 1
`)

var newMsgSlabBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 8192))
	},
}

// GetConvParticipantsInt64 lit les identifiants int64 des participants d'une conversation depuis L1
// en 1 seule allocation sur Standalone/Sentinel (via EVALSHA table.concat) et en SMEMBERS natif sur Cluster.
func GetConvParticipantsInt64(ctx context.Context, convID int64) ([]int64, error) {
	if ConvParticipants == nil {
		return nil, ErrNotInitialized
	}
	if err := ConvParticipants.checkReady(); err != nil {
		return nil, err
	}

	if !redisgo.IsClusterClient(ConvParticipants.client) {
		packed, errLua := smembersPackedInt64Script.Run(ctx, ConvParticipants.client, []string{ConvParticipants.KeyInt64(convID)}).Text()
		if errLua == nil {
			if len(packed) == 0 {
				return nil, nil
			}
			// Compter le nombre de virgules pour pré-allouer exactement le slice []int64.
			count := 1
			for i := 0; i < len(packed); i++ {
				if packed[i] == ',' {
					count++
				}
			}
			ids := make([]int64, 0, count)
			var cur int64
			hasDigit := false
			neg := false
			for i := 0; i < len(packed); i++ {
				ch := packed[i]
				if ch == ',' {
					if hasDigit {
						if neg {
							cur = -cur
						}
						ids = append(ids, cur)
					}
					cur = 0
					hasDigit = false
					neg = false
					continue
				}
				if ch == '-' && !hasDigit {
					neg = true
					continue
				}
				if ch >= '0' && ch <= '9' {
					cur = cur*10 + int64(ch-'0')
					hasDigit = true
				}
			}
			if hasDigit {
				if neg {
					cur = -cur
				}
				ids = append(ids, cur)
			}
			return ids, nil
		}
		if !numan_error.Is(errLua, goredis.Nil) {
			return nil, errLua
		}
	}

	raws, err := ConvParticipants.SMembers(ctx, convID)
	if err != nil {
		return nil, err
	}
	if len(raws) == 0 {
		return nil, nil
	}
	ids := make([]int64, 0, len(raws))
	for _, s := range raws {
		if id, errParse := strconv.ParseInt(s, 10, 64); errParse == nil {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// MGetCompositeInt64Packed lit un lot de clés "prefix:firstID:secondID" et invoque onHit(idx, rawBytes)
// pour chaque clé présente. Utilise un seul bulk-string Lua (EVALSHA) sur Standalone/Sentinel (zéro
// allocation par clé) et retombe proprement sur MGetCompositeInt64 en Cluster ou FakeRedisServer.
func (c *Collection) MGetCompositeInt64Packed(
	ctx context.Context,
	firstID int64,
	secondIDs []int64,
	onHit func(idx int, raw []byte),
) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	if len(secondIDs) == 0 {
		return nil
	}

	if !redisgo.IsClusterClient(c.client) && len(secondIDs) > 1 {
		usedLua := true
		for start := 0; start < len(secondIDs); start += maxSpeedCacheLuaChunk {
			end := start + maxSpeedCacheLuaChunk
			if end > len(secondIDs) {
				end = len(secondIDs)
			}
			chunk := secondIDs[start:end]
			csvStr := packInt64IDsCSV(chunk)
			packed, errLua := mgetCompositePackedScript.Run(ctx, c.client, nil, c.Prefix, firstID, csvStr).Text()
			if errLua != nil {
				if numan_error.Is(errLua, goredis.Nil) && start == 0 {
					usedLua = false
					break
				}
				return errLua
			}
			data := unsafe.Slice(unsafe.StringData(packed), len(packed))
			pos := 0
			for i := 0; i < len(chunk) && pos < len(data); i++ {
				n := 0
				for pos < len(data) && data[pos] != ':' {
					n = n*10 + int(data[pos]-'0')
					pos++
				}
				if pos >= len(data) {
					break
				}
				pos++ // skip ':'
				if n > 0 && pos+n <= len(data) {
					onHit(start+i, data[pos:pos+n])
					pos += n
				}
			}
		}
		if usedLua {
			return nil
		}
	}

	raws, found, err := c.MGetCompositeInt64(ctx, firstID, secondIDs)
	if err != nil {
		return err
	}
	for i := range secondIDs {
		if found[i] && len(raws[i]) > 0 {
			onHit(i, unsafe.Slice(unsafe.StringData(raws[i]), len(raws[i])))
		}
	}
	return nil
}

// ExecSpeedCacheNewMessageL1Fast exécute en 1 seul RTT côté Redis (Standalone/Sentinel) :
// SMEMBERS ConvParticipants + ConvMeta SET + UserInbox ZAddWithCap + InboxActivity SET +
// incrémentation binaire en place de unread_count dans chaque ConvMembers présent en L1.
// Retourne executed=false si Cluster, ConvParticipants vide, ou FakeRedisServer (goredis.Nil).
func ExecSpeedCacheNewMessageL1Fast(
	ctx context.Context,
	convID int64,
	senderID int64,
	unreadDelta int,
	convMetaRaw []byte,
	messageID int64,
	maxInboxSize int,
	nowMs int64,
) (executed bool, recipients []int64, missingMemberIDs []int64, err error) {
	if ConvParticipants == nil || UserInbox == nil || InboxActivity == nil || ConvMembers == nil {
		return false, nil, nil, nil
	}
	if err := ConvParticipants.checkReady(); err != nil {
		return false, nil, nil, nil
	}
	client := ConvParticipants.client
	if client != UserInbox.client || client != InboxActivity.client || client != ConvMembers.client || redisgo.IsClusterClient(client) {
		return false, nil, nil, nil
	}

	var convMetaKey string
	var convMetaStr string
	var convMetaTTLMs int64
	if len(convMetaRaw) > 0 && ConvMeta != nil && ConvMeta.IsReady() && ConvMeta.client == client {
		convMetaKey = ConvMeta.KeyInt64(convID)
		convMetaStr = unsafe.String(unsafe.SliceData(convMetaRaw), len(convMetaRaw))
		convMetaTTLMs = ConvMeta.DefaultTTL.Milliseconds()
	}

	res, errLua := speedCacheNewMessageL1FastScript.Run(
		ctx,
		client,
		[]string{ConvParticipants.KeyInt64(convID)},
		UserInbox.Prefix,
		InboxActivity.Prefix,
		ConvMembers.Prefix,
		strconv.FormatInt(convID, 10),
		strconv.FormatInt(senderID, 10),
		unreadDelta,
		float64(messageID),
		maxInboxSize,
		int64(UserInbox.DefaultTTL.Seconds()),
		InboxActivity.DefaultTTL.Milliseconds(),
		ConvMembers.DefaultTTL.Milliseconds(),
		strconv.FormatInt(nowMs, 10),
		convMetaKey,
		convMetaStr,
		convMetaTTLMs,
	).Text()
	if errLua != nil {
		if numan_error.Is(errLua, goredis.Nil) {
			return false, nil, nil, nil
		}
		return false, nil, nil, errLua
	}
	if !strings.HasPrefix(res, "OK|") {
		return false, nil, nil, nil
	}
	body := res[3:]
	sep := strings.IndexByte(body, '|')
	if sep < 0 {
		return false, nil, nil, nil
	}
	recCSV := body[:sep]
	misCSV := body[sep+1:]
	if len(recCSV) > 0 {
		recipients = parseSyncCSVInt64(recCSV)
	}
	if len(misCSV) > 0 {
		missingMemberIDs = parseSyncCSVInt64(misCSV)
	}
	return true, recipients, missingMemberIDs, nil
}

// ExecSpeedCacheNewMessageRawBatch exécute l'ensemble des écritures L1 d'un nouveau message
// (ConvMeta optionnel + réhydratation ConvParticipants optionnelle + UserInbox ZAddWithCap +
// InboxActivity SET + ConvMembers SET depuis un slab MsgPack unique).
// Utilise un EVALSHA unique (chunké par 500) sur Standalone/Sentinel et un Pipeline Cluster-safe sinon.
func ExecSpeedCacheNewMessageRawBatch(
	ctx context.Context,
	convID int64,
	convMetaRaw []byte,
	rehydrateParticipants bool,
	participantIDs []int64,
	messageID int64,
	maxInboxSize int,
	nowMs int64,
	memberUserIDs []int64,
	memberSlab []byte,
	memberEnds []int,
) error {
	if UserInbox == nil || InboxActivity == nil || ConvMembers == nil {
		return ErrNotInitialized
	}
	if err := UserInbox.checkReady(); err != nil {
		return err
	}
	if len(convMetaRaw) == 0 && len(participantIDs) == 0 && len(memberUserIDs) == 0 {
		return nil
	}

	client := UserInbox.client
	ttlSeconds := int64(UserInbox.DefaultTTL.Seconds())
	actTTLMs := InboxActivity.DefaultTTL.Milliseconds()
	memTTLMs := ConvMembers.DefaultTTL.Milliseconds()
	var convMetaKey string
	var convMetaTTLMs int64
	if len(convMetaRaw) > 0 && ConvMeta != nil && ConvMeta.IsReady() {
		convMetaKey = ConvMeta.KeyInt64(convID)
		convMetaTTLMs = ConvMeta.DefaultTTL.Milliseconds()
	}
	var partKey string
	var partTTLMs int64
	if rehydrateParticipants && len(participantIDs) > 0 && ConvParticipants != nil && ConvParticipants.IsReady() {
		partKey = ConvParticipants.KeyInt64(convID)
		partTTLMs = ConvParticipants.DefaultTTL.Milliseconds()
	}

	nowMsStr := strconv.FormatInt(nowMs, 10)
	convIDStr := strconv.FormatInt(convID, 10)
	score := float64(messageID)

	if !redisgo.IsClusterClient(client) {
		var slabStr string
		if len(memberSlab) > 0 {
			slabStr = unsafe.String(unsafe.SliceData(memberSlab), len(memberSlab))
		}
		var convMetaStr string
		if len(convMetaRaw) > 0 {
			convMetaStr = unsafe.String(unsafe.SliceData(convMetaRaw), len(convMetaRaw))
		}

		pIdx, mIdx := 0, 0
		firstChunk := true
		usedLua := true
		for firstChunk || pIdx < len(participantIDs) || mIdx < len(memberUserIDs) {
			pEnd := pIdx + maxSpeedCacheLuaChunk
			if pEnd > len(participantIDs) {
				pEnd = len(participantIDs)
			}
			mEnd := mIdx + maxSpeedCacheLuaChunk
			if mEnd > len(memberUserIDs) {
				mEnd = len(memberUserIDs)
			}
			pSlice := participantIDs[pIdx:pEnd]
			mSlice := memberUserIDs[mIdx:mEnd]

			var partsCSV string
			var partsBuf *bytes.Buffer
			if len(pSlice) > 0 {
				partsBuf = mgetPackedBufPool.Get().(*bytes.Buffer)
				partsBuf.Reset()
				partsBuf.Grow(len(pSlice) * 12)
				pb := partsBuf.AvailableBuffer()
				for i, pid := range pSlice {
					if i > 0 {
						pb = append(pb, ',')
					}
					pb = strconv.AppendInt(pb, pid, 10)
				}
				partsCSV = unsafe.String(unsafe.SliceData(pb), len(pb))
			}

			var membersBlobStr string
			var blobBuf *bytes.Buffer
			if len(mSlice) > 0 {
				totalLen := 0
				for i := mIdx; i < mEnd; i++ {
					mStart := 0
					if i > 0 {
						mStart = memberEnds[i-1]
					}
					totalLen += 24 + (memberEnds[i] - mStart)
				}
				blobBuf = mgetPackedBufPool.Get().(*bytes.Buffer)
				blobBuf.Reset()
				blobBuf.Grow(totalLen)
				bb := blobBuf.AvailableBuffer()
				for i := mIdx; i < mEnd; i++ {
					mStart := 0
					if i > 0 {
						mStart = memberEnds[i-1]
					}
					mLen := memberEnds[i] - mStart
					bb = strconv.AppendInt(bb, memberUserIDs[i], 10)
					bb = append(bb, ':')
					bb = strconv.AppendInt(bb, int64(mLen), 10)
					bb = append(bb, ':')
					bb = append(bb, slabStr[mStart:memberEnds[i]]...)
				}
				membersBlobStr = unsafe.String(unsafe.SliceData(bb), len(bb))
			}

			metaKeyArg, metaRawArg := "", ""
			var metaTTLArg int64
			if firstChunk {
				metaKeyArg = convMetaKey
				metaRawArg = convMetaStr
				metaTTLArg = convMetaTTLMs
			}

			errLua := speedCacheNewMessageBatchScript.Run(
				ctx, client, nil,
				UserInbox.Prefix,
				InboxActivity.Prefix,
				ConvMembers.Prefix,
				convIDStr,
				score,
				maxInboxSize,
				ttlSeconds,
				actTTLMs,
				memTTLMs,
				nowMsStr,
				metaKeyArg,
				metaRawArg,
				metaTTLArg,
				partKey,
				partTTLMs,
				partsCSV,
				membersBlobStr,
			).Err()
			if partsBuf != nil {
				releaseMGetPackedBuf(partsBuf)
			}
			if blobBuf != nil {
				releaseMGetPackedBuf(blobBuf)
			}
			if errLua != nil {
				if numan_error.Is(errLua, goredis.Nil) && firstChunk {
					usedLua = false
					break
				}
				return errLua
			}
			firstChunk = false
			pIdx = pEnd
			mIdx = mEnd
		}
		if usedLua {
			return nil
		}
	}

	// Fallback Cluster-safe (et FakeRedisServer en tests unitaires)
	scriptHash := zaddCapCompiled.Hash()
	runPipe := func() error {
		pipe := client.Pipeline()
		if convMetaKey != "" && len(convMetaRaw) > 0 {
			pipe.Set(ctx, convMetaKey, convMetaRaw, ConvMeta.DefaultTTL)
		}
		if partKey != "" && len(participantIDs) > 0 {
			membersAny := make([]any, len(participantIDs))
			for i, pid := range participantIDs {
				membersAny[i] = pid
			}
			pipe.SAdd(ctx, partKey, membersAny...)
			if ConvParticipants.DefaultTTL > 0 {
				pipe.Expire(ctx, partKey, ConvParticipants.DefaultTTL)
			}
		}
		for _, pid := range participantIDs {
			pipe.EvalSha(ctx, scriptHash, []string{UserInbox.KeyInt64(pid)}, score, convID, maxInboxSize, ttlSeconds)
			pipe.Set(ctx, InboxActivity.KeyInt64(pid), nowMsStr, InboxActivity.DefaultTTL)
		}
		for i, uid := range memberUserIDs {
			mStart := 0
			if i > 0 {
				mStart = memberEnds[i-1]
			}
			pipe.Set(ctx, ConvMembers.KeyCompositeInt64(convID, uid), memberSlab[mStart:memberEnds[i]], ConvMembers.DefaultTTL)
		}
		_, err := pipe.Exec(ctx)
		return err
	}

	err := runPipe()
	if isNoScriptErr(err) {
		if _, loadErr := zaddCapCompiled.Load(ctx, client).Result(); loadErr != nil {
			return loadErr
		}
		err = runPipe()
	}
	return err
}

// ExecSpeedCacheNewMessagePipeline exécute en 1 RTT l'ensemble des mises à jour L1 d'un nouveau message
// pour tous les participants (UserInbox ZAddWithCap + InboxActivity SET + ConvMembers SET).
func ExecSpeedCacheNewMessagePipeline(
	ctx context.Context,
	convID int64,
	participantIDs []int64,
	messageID int64,
	maxInboxSize int,
	nowMs int64,
	updatedMembers []MemberSpeedCacheWrite,
) error {
	if UserInbox == nil || InboxActivity == nil || ConvMembers == nil {
		return ErrNotInitialized
	}
	if err := UserInbox.checkReady(); err != nil {
		return err
	}
	if len(participantIDs) == 0 && len(updatedMembers) == 0 {
		return nil
	}

	slabBuf := newMsgSlabBufPool.Get().(*bytes.Buffer)
	slabBuf.Reset()
	defer func() {
		if slabBuf.Cap() <= 1<<20 {
			newMsgSlabBufPool.Put(slabBuf)
		}
	}()

	memberUserIDs := make([]int64, len(updatedMembers))
	memberEnds := make([]int, len(updatedMembers))
	for i, m := range updatedMembers {
		b, err := marshalMsgPackToBuf(m.Data)
		if err != nil {
			return err
		}
		slabBuf.Write(b.Bytes())
		releaseMsgPackBuf(b)
		memberUserIDs[i] = m.UserID
		memberEnds[i] = slabBuf.Len()
	}

	return ExecSpeedCacheNewMessageRawBatch(
		ctx, convID, nil, false, participantIDs, messageID, maxInboxSize, nowMs,
		memberUserIDs, slabBuf.Bytes(), memberEnds,
	)
}

// ExecUpdateMemberSpeedCachePipeline regroupe en 1 RTT (Pipeline) la mise à jour L1 Speed Cache
// d'un membre : ConvMembers.Set + ConvParticipants.(SAdd|SRem) + InboxActivity.Set (si actif).
func ExecUpdateMemberSpeedCachePipeline(
	ctx context.Context,
	convID int64,
	userID int64,
	memberData any,
	active bool,
	nowMs int64,
) error {
	if ConvMembers == nil || ConvParticipants == nil || InboxActivity == nil {
		return ErrNotInitialized
	}
	if err := ConvMembers.checkReady(); err != nil {
		return err
	}
	buf, err := marshalMsgPackToBuf(memberData)
	if err != nil {
		return err
	}
	defer releaseMsgPackBuf(buf)

	pipe := ConvMembers.client.Pipeline()
	pipe.Set(ctx, ConvMembers.KeyCompositeInt64(convID, userID), buf.Bytes(), ConvMembers.DefaultTTL)
	if active {
		pipe.SAdd(ctx, ConvParticipants.KeyInt64(convID), userID)
		pipe.Set(ctx, InboxActivity.KeyInt64(userID), nowMs, InboxActivity.DefaultTTL)
	} else {
		pipe.SRem(ctx, ConvParticipants.KeyInt64(convID), userID)
	}
	_, err = pipe.Exec(ctx)
	return err
}

// ExecRehydrateConversationPipeline écrit en 1 RTT (Pipeline) ConvMeta + N membres (ConvMembers,
// ConvParticipants, et UserInbox si lastMessageID > 0).
func ExecRehydrateConversationPipeline(
	ctx context.Context,
	convID int64,
	convLite any,
	members []MemberSpeedCacheWrite,
	lastMessageID int64,
	maxInboxSize int,
) error {
	if ConvMeta == nil || ConvMembers == nil || ConvParticipants == nil || UserInbox == nil {
		return ErrNotInitialized
	}
	if err := ConvMeta.checkReady(); err != nil {
		return err
	}

	convBuf, err := marshalMsgPackToBuf(convLite)
	if err != nil {
		return err
	}
	defer releaseMsgPackBuf(convBuf)

	memberBufs := make([]*bytes.Buffer, len(members))
	defer func() {
		for _, b := range memberBufs {
			releaseMsgPackBuf(b)
		}
	}()
	for i, m := range members {
		b, err := marshalMsgPackToBuf(m.Data)
		if err != nil {
			return err
		}
		memberBufs[i] = b
	}

	client := ConvMeta.client
	ttlSeconds := int64(UserInbox.DefaultTTL.Seconds())
	scriptHash := zaddCapCompiled.Hash()

	runPipe := func() error {
		pipe := client.Pipeline()
		pipe.Set(ctx, ConvMeta.KeyInt64(convID), convBuf.Bytes(), ConvMeta.DefaultTTL)
		convPartKey := ConvParticipants.KeyInt64(convID)
		for i, m := range members {
			pipe.Set(ctx, ConvMembers.KeyCompositeInt64(m.ConversationID, m.UserID), memberBufs[i].Bytes(), ConvMembers.DefaultTTL)
			if m.Role >= 0 {
				pipe.SAdd(ctx, convPartKey, m.UserID)
				if lastMessageID > 0 {
					pipe.EvalSha(ctx, scriptHash, []string{UserInbox.KeyInt64(m.UserID)}, float64(lastMessageID), convID, maxInboxSize, ttlSeconds)
				}
			} else {
				pipe.SRem(ctx, convPartKey, m.UserID)
			}
		}
		_, err := pipe.Exec(ctx)
		return err
	}

	err = runPipe()
	if lastMessageID > 0 && isNoScriptErr(err) {
		if _, loadErr := zaddCapCompiled.Load(ctx, client).Result(); loadErr != nil {
			return loadErr
		}
		err = runPipe()
	}
	return err
}

// ExecSetConversationAndMembersObjectPipeline écrit en 1 RTT (Pipeline ObjectClient)
// une conversation et 0..N membres dans l'Object Cache L1.
func ExecSetConversationAndMembersObjectPipeline(
	ctx context.Context,
	convID int64,
	convData any,
	members []MemberSpeedCacheWrite,
) error {
	if Conversations == nil || Members == nil {
		return ErrNotInitialized
	}
	if err := Conversations.checkReady(); err != nil {
		return err
	}

	var convBuf *bytes.Buffer
	if convData != nil {
		var err error
		convBuf, err = marshalMsgPackToBuf(convData)
		if err != nil {
			return err
		}
		defer releaseMsgPackBuf(convBuf)
	}

	memberBufs := make([]*bytes.Buffer, len(members))
	defer func() {
		for _, b := range memberBufs {
			releaseMsgPackBuf(b)
		}
	}()
	for i, m := range members {
		b, err := marshalMsgPackToBuf(m.Data)
		if err != nil {
			return err
		}
		memberBufs[i] = b
	}

	pipe := Conversations.client.Pipeline()
	if convBuf != nil {
		pipe.Set(ctx, Conversations.KeyInt64(convID), convBuf.Bytes(), Conversations.DefaultTTL)
	}
	for i, m := range members {
		pipe.Set(ctx, Members.KeyCompositeInt64(m.ConversationID, m.UserID), memberBufs[i].Bytes(), Members.DefaultTTL)
	}
	_, err := pipe.Exec(ctx)
	return err
}

// ExecAddMemberSpeedCachePipeline indexe un nouveau membre dans ConvParticipants + ConvMembers en 1 RTT.
func ExecAddMemberSpeedCachePipeline(ctx context.Context, convID, userID int64, memberData any) error {
	if ConvParticipants == nil || ConvMembers == nil {
		return ErrNotInitialized
	}
	if err := ConvParticipants.checkReady(); err != nil {
		return err
	}
	buf, err := marshalMsgPackToBuf(memberData)
	if err != nil {
		return err
	}
	defer releaseMsgPackBuf(buf)

	pipe := ConvParticipants.client.Pipeline()
	pipe.SAdd(ctx, ConvParticipants.KeyInt64(convID), userID)
	pipe.Set(ctx, ConvMembers.KeyCompositeInt64(convID, userID), buf.Bytes(), ConvMembers.DefaultTTL)
	_, err = pipe.Exec(ctx)
	return err
}

// ExecAddMembersSpeedCachePipeline indexe un lot de nouveaux membres d'une même conversation
// dans ConvParticipants + ConvMembers en 1 RTT.
func ExecAddMembersSpeedCachePipeline(ctx context.Context, convID int64, members []MemberSpeedCacheWrite) error {
	if ConvParticipants == nil || ConvMembers == nil {
		return ErrNotInitialized
	}
	if err := ConvParticipants.checkReady(); err != nil {
		return err
	}
	if len(members) == 0 {
		return nil
	}
	if len(members) == 1 {
		if members[0].Role < 0 {
			return ConvMembers.SetObjectCompositeInt64(ctx, convID, members[0].UserID, members[0].Data)
		}
		return ExecAddMemberSpeedCachePipeline(ctx, convID, members[0].UserID, members[0].Data)
	}

	bufs := make([]*bytes.Buffer, len(members))
	defer func() {
		for _, b := range bufs {
			releaseMsgPackBuf(b)
		}
	}()
	activeUserIDs := make([]any, 0, len(members))
	for i, m := range members {
		b, err := marshalMsgPackToBuf(m.Data)
		if err != nil {
			return err
		}
		bufs[i] = b
		if m.Role >= 0 {
			activeUserIDs = append(activeUserIDs, m.UserID)
		}
	}

	pipe := ConvParticipants.client.Pipeline()
	if len(activeUserIDs) > 0 {
		pipe.SAdd(ctx, ConvParticipants.KeyInt64(convID), activeUserIDs...)
	}
	for i, m := range members {
		pipe.Set(ctx, ConvMembers.KeyCompositeInt64(convID, m.UserID), bufs[i].Bytes(), ConvMembers.DefaultTTL)
	}
	_, err := pipe.Exec(ctx)
	return err
}

// ExecCreateCommunitySpeedCachePipeline regroupe en 1 seul Pipeline CoreClient (1 RTT) toute
// l'indexation L1 lors de la création d'une communauté publique :
//   - ConvMeta.Set
//   - ConvParticipants.SAdd + ConvMembers.Set (pour les 1..2 membres initiaux)
//   - SpeedCommunity.Set + CommunitiesLex.ZAdd
//   - UserPublicComms.SAdd (owner + éventuel créateur)
//   - CommunityRecoRanked.ZAdd
//   - InboxActivity.Set (callerID)
func ExecCreateCommunitySpeedCachePipeline(
	ctx context.Context,
	convID int64,
	convLite any,
	members []MemberSpeedCacheWrite,
	communityLite any,
	lexKey string,
	lexValue string,
	publicCommUserIDs []int64,
	lang string,
	initialScore float64,
	callerID int64,
	nowMs int64,
) error {
	if ConvMeta == nil || ConvMembers == nil || ConvParticipants == nil ||
		SpeedCommunity == nil || CommunitiesLex == nil || InboxActivity == nil {
		return ErrNotInitialized
	}
	if err := ConvMeta.checkReady(); err != nil {
		return err
	}

	convBuf, err := marshalMsgPackToBuf(convLite)
	if err != nil {
		return err
	}
	defer releaseMsgPackBuf(convBuf)

	commBuf, err := marshalMsgPackToBuf(communityLite)
	if err != nil {
		return err
	}
	defer releaseMsgPackBuf(commBuf)

	memberBufs := make([]*bytes.Buffer, len(members))
	defer func() {
		for _, b := range memberBufs {
			releaseMsgPackBuf(b)
		}
	}()
	for i, m := range members {
		b, err := marshalMsgPackToBuf(m.Data)
		if err != nil {
			return err
		}
		memberBufs[i] = b
	}

	pipe := ConvMeta.client.Pipeline()
	pipe.Set(ctx, ConvMeta.KeyInt64(convID), convBuf.Bytes(), ConvMeta.DefaultTTL)

	convPartKey := ConvParticipants.KeyInt64(convID)
	for i, m := range members {
		pipe.Set(ctx, ConvMembers.KeyCompositeInt64(m.ConversationID, m.UserID), memberBufs[i].Bytes(), ConvMembers.DefaultTTL)
		pipe.SAdd(ctx, convPartKey, m.UserID)
	}

	pipe.Set(ctx, SpeedCommunity.KeyInt64(convID), commBuf.Bytes(), SpeedCommunity.DefaultTTL)
	pipe.ZAdd(ctx, CommunitiesLex.Key(lexKey), goredis.Z{Score: 0, Member: lexValue})

	if UserPublicComms != nil && UserPublicComms.IsReady() {
		for _, uid := range publicCommUserIDs {
			if uid > 0 {
				pipe.SAdd(ctx, UserPublicComms.KeyInt64(uid), convID)
			}
		}
	}
	if CommunityRecoRanked != nil && CommunityRecoRanked.IsReady() && lang != "" {
		pipe.ZAdd(ctx, CommunityRecoRanked.Key(lang), goredis.Z{Score: initialScore, Member: strconv.FormatInt(convID, 10)})
	}

	pipe.Set(ctx, InboxActivity.KeyInt64(callerID), nowMs, InboxActivity.DefaultTTL)

	_, err = pipe.Exec(ctx)
	return err
}

// BatchGetMessageReactionsFlat lit en 1 RTT (Pipeline) les compteurs de réactions (HGetAll en slice plate
// [emoji, count, ...]) et la réaction spécifique de callerID (HGet) sans allouer de map[string]string intermédiaire.
func BatchGetMessageReactionsFlat(ctx context.Context, messageIDs []int64, callerID int64) (
	rawPairs [][]string,
	countErrs []error,
	userReactions []string,
	userErrs []error,
	err error,
) {
	if MessageReactionCounts == nil || MessageUserReactions == nil {
		return nil, nil, nil, nil, ErrNotInitialized
	}
	if err := MessageReactionCounts.checkReady(); err != nil {
		return nil, nil, nil, nil, err
	}
	if len(messageIDs) == 0 {
		return nil, nil, nil, nil, nil
	}

	callerField := strconv.FormatInt(callerID, 10)

	// Fast-path Standalone/Sentinel : 1 seul EVALSHA au lieu de 2*N commandes pipelinées.
	if len(messageIDs) > 1 && !redisgo.IsClusterClient(MessageReactionCounts.client) {
		args := make([]any, 3+len(messageIDs))
		args[0] = MessageReactionCounts.Prefix
		args[1] = MessageUserReactions.Prefix
		args[2] = callerField
		for i, msgID := range messageIDs {
			args[3+i] = msgID
		}
		res, errLua := batchGetMsgReactionsScript.Run(ctx, MessageReactionCounts.client, nil, args...).Slice()
		if errLua == nil {
			rawPairs = make([][]string, len(messageIDs))
			countErrs = make([]error, len(messageIDs))
			userReactions = make([]string, len(messageIDs))
			userErrs = make([]error, len(messageIDs))

			for pos := 0; pos+2 < len(res); {
				idx64, okIdx := res[pos].(int64)
				uReact, _ := res[pos+1].(string)
				nPairs64, okCnt := res[pos+2].(int64)
				pos += 3
				if !okIdx || !okCnt || nPairs64 < 0 || pos+int(nPairs64) > len(res) {
					break
				}
				idx := int(idx64)
				nPairs := int(nPairs64)
				if idx >= 0 && idx < len(messageIDs) {
					userReactions[idx] = uReact
					if nPairs > 0 {
						pairs := make([]string, nPairs)
						for k := 0; k < nPairs; k++ {
							pairs[k], _ = res[pos+k].(string)
						}
						rawPairs[idx] = pairs
					}
				}
				pos += nPairs
			}
			return rawPairs, countErrs, userReactions, userErrs, nil
		}
	}

	countKeys := buildInt64KeysSlab(MessageReactionCounts.Prefix, messageIDs)
	userKeys := buildInt64KeysSlab(MessageUserReactions.Prefix, messageIDs)
	pipe := MessageReactionCounts.client.Pipeline()
	countCmds := make([]*goredis.StringSliceCmd, len(messageIDs))
	userCmds := make([]*goredis.StringCmd, len(messageIDs))
	for i := range messageIDs {
		cmd := goredis.NewStringSliceCmd(ctx, "hgetall", countKeys[i])
		_ = pipe.Process(ctx, cmd)
		countCmds[i] = cmd
		userCmds[i] = pipe.HGet(ctx, userKeys[i], callerField)
	}
	_, _ = pipe.Exec(ctx)

	rawPairs = make([][]string, len(messageIDs))
	countErrs = make([]error, len(messageIDs))
	userReactions = make([]string, len(messageIDs))
	userErrs = make([]error, len(messageIDs))

	for i := range messageIDs {
		rawPairs[i], countErrs[i] = countCmds[i].Result()
		val, uErr := userCmds[i].Result()
		if uErr != nil && !numan_error.Is(uErr, goredis.Nil) {
			userErrs[i] = uErr
		} else if uErr == nil {
			userReactions[i] = val
		}
	}
	return rawPairs, countErrs, userReactions, userErrs, nil
}

// BatchGetMessageReactions lit en 1 RTT (Pipeline) les compteurs de réactions (HGetAll)
// et la réaction spécifique de callerID (HGet) pour une liste de messageIDs.
func BatchGetMessageReactions(ctx context.Context, messageIDs []int64, callerID int64) (
	rawCounts []map[string]string,
	countErrs []error,
	userReactions []string,
	userErrs []error,
	err error,
) {
	if MessageReactionCounts == nil || MessageUserReactions == nil {
		return nil, nil, nil, nil, ErrNotInitialized
	}
	if err := MessageReactionCounts.checkReady(); err != nil {
		return nil, nil, nil, nil, err
	}
	if len(messageIDs) == 0 {
		return nil, nil, nil, nil, nil
	}

	callerField := strconv.FormatInt(callerID, 10)
	pipe := MessageReactionCounts.client.Pipeline()
	countCmds := make([]*goredis.MapStringStringCmd, len(messageIDs))
	userCmds := make([]*goredis.StringCmd, len(messageIDs))
	for i, msgID := range messageIDs {
		countCmds[i] = pipe.HGetAll(ctx, MessageReactionCounts.KeyInt64(msgID))
		userCmds[i] = pipe.HGet(ctx, MessageUserReactions.KeyInt64(msgID), callerField)
	}
	_, _ = pipe.Exec(ctx)

	rawCounts = make([]map[string]string, len(messageIDs))
	countErrs = make([]error, len(messageIDs))
	userReactions = make([]string, len(messageIDs))
	userErrs = make([]error, len(messageIDs))

	for i := range messageIDs {
		rawCounts[i], countErrs[i] = countCmds[i].Result()
		val, uErr := userCmds[i].Result()
		if uErr != nil && !numan_error.Is(uErr, goredis.Nil) {
			userErrs[i] = uErr
		} else if uErr == nil {
			userReactions[i] = val
		}
	}
	return rawCounts, countErrs, userReactions, userErrs, nil
}

// BatchGetMemberAndConversation lit en 1 RTT (Pipeline) le membre (ConvMembers) et la conversation
// (Conversations) depuis le cache L1 Redis.
func BatchGetMemberAndConversation(ctx context.Context, convID, userID int64) (
	memberRaw string,
	memberFound bool,
	convRaw string,
	convFound bool,
	err error,
) {
	if Members == nil || Conversations == nil {
		return "", false, "", false, ErrNotInitialized
	}
	if err := Members.checkReady(); err != nil {
		return "", false, "", false, err
	}
	if err := Conversations.checkReady(); err != nil {
		return "", false, "", false, err
	}

	pipe := Members.client.Pipeline()
	memberCmd := pipe.Get(ctx, Members.KeyCompositeInt64(convID, userID))
	convCmd := pipe.Get(ctx, Conversations.KeyInt64(convID))
	_, _ = pipe.Exec(ctx)

	if val, mErr := memberCmd.Result(); mErr == nil {
		memberRaw = val
		memberFound = true
	} else if !numan_error.Is(mErr, goredis.Nil) {
		return "", false, "", false, mErr
	}

	if val, cErr := convCmd.Result(); cErr == nil {
		convRaw = val
		convFound = true
	} else if !numan_error.Is(cErr, goredis.Nil) {
		return memberRaw, memberFound, "", false, cErr
	}

	return memberRaw, memberFound, convRaw, convFound, nil
}

// ExecRemoveMemberSpeedCachePipeline retire un membre de ConvParticipants, supprime son entrée
// ConvMembers, retire la conversation de son UserInbox et met à jour InboxActivity en 1 RTT.
func ExecRemoveMemberSpeedCachePipeline(ctx context.Context, convID, userID, nowMs int64) error {
	if ConvParticipants == nil || ConvMembers == nil || UserInbox == nil || InboxActivity == nil {
		return ErrNotInitialized
	}
	if err := ConvParticipants.checkReady(); err != nil {
		return err
	}
	pipe := ConvParticipants.client.Pipeline()
	pipe.SRem(ctx, ConvParticipants.KeyInt64(convID), userID)
	pipe.Del(ctx, ConvMembers.KeyCompositeInt64(convID, userID))
	pipe.ZRem(ctx, UserInbox.KeyInt64(userID), convID)
	pipe.Set(ctx, InboxActivity.KeyInt64(userID), nowMs, InboxActivity.DefaultTTL)
	_, err := pipe.Exec(ctx)
	return err
}

// BatchGetTwoMembersAndConversation lit en 1 RTT ObjectClient (MGET Standalone ou Pipeline Cluster)
// le membre appelant, le membre cible et la conversation associée.
func BatchGetTwoMembersAndConversation(ctx context.Context, convID, callerID, targetID int64) (
	callerRaw string,
	callerFound bool,
	targetRaw string,
	targetFound bool,
	convRaw string,
	convFound bool,
	err error,
) {
	if Members == nil || Conversations == nil {
		return "", false, "", false, "", false, ErrNotInitialized
	}
	if err := Members.checkReady(); err != nil {
		return "", false, "", false, "", false, err
	}
	if err := Conversations.checkReady(); err != nil {
		return "", false, "", false, "", false, err
	}

	var keysArr [3]string
	keysArr[0] = Members.KeyCompositeInt64(convID, callerID)
	keysArr[1] = Members.KeyCompositeInt64(convID, targetID)
	keysArr[2] = Conversations.KeyInt64(convID)

	vals, mErr := mgetKeysClusterSafe(ctx, Members.client, keysArr[:])
	if mErr != nil {
		return "", false, "", false, "", false, mErr
	}
	if len(vals) >= 1 && vals[0] != nil {
		switch s := vals[0].(type) {
		case string:
			callerRaw = s
			callerFound = true
		case []byte:
			callerRaw = string(s)
			callerFound = true
		}
	}
	if len(vals) >= 2 && vals[1] != nil {
		switch s := vals[1].(type) {
		case string:
			targetRaw = s
			targetFound = true
		case []byte:
			targetRaw = string(s)
			targetFound = true
		}
	}
	if len(vals) >= 3 && vals[2] != nil {
		switch s := vals[2].(type) {
		case string:
			convRaw = s
			convFound = true
		case []byte:
			convRaw = string(s)
			convFound = true
		}
	}
	return callerRaw, callerFound, targetRaw, targetFound, convRaw, convFound, nil
}

// MemberUpdateAndEnqueueOpts décrit l'ensemble des écritures CoreClient (+ ObjectClient si même client)
// regroupées en 1 RTT lors d'une mutation de membre (Ban, Mute, Promote, Demote, Accept, etc.).
type MemberUpdateAndEnqueueOpts struct {
	ConversationID            int64
	UserID                    int64
	MemberLiteRaw             []byte       // Optionnel : payload MsgPack déjà encodé (prioritaire sur MemberLiteData)
	MemberLiteData            any          // Optionnel : struct encodée via MsgPack si MemberLiteRaw est vide
	UpdateParticipants        bool         // Si true : SAdd (Active=true) ou SRem (Active=false) sur ConvParticipants
	Active                    bool         // Rôle >= 0
	InboxActivityUserID       int64        // Optionnel : touche InboxActivity pour cet utilisateur (ex: callerID)
	TargetInboxActivityUserID int64        // Optionnel : touche InboxActivity pour un 2e utilisateur si différent
	NowMs                     int64        // Timestamp UnixMilli (si <= 0, calculé automatiquement)
	RemovePublicComm          bool         // Optionnel : SRem sur UserPublicComms(UserID, ConversationID)
	AddPublicComm             bool         // Optionnel : SAdd sur UserPublicComms(UserID, ConversationID)
	FetchSpeedCommunity       bool         // Optionnel : GET SpeedCommunity(ConversationID) dans le même RTT
	Enqueue                   *EnqueueItem // Optionnel : RPUSH + HINCRBY + HSETNX Write-Behind dans le même RTT
	WorkerQueueKey            string       // Optionnel : LPUSH WorkerQueue(WorkerQueueKey, WorkerQueuePayload)
	WorkerQueuePayload        []byte
	ObjectMemberData          any // Optionnel : SET Members(convID, userID) dans le même pipeline si Members.client == CoreClient
}

// MemberUpdateAndEnqueueResult retourne les résultats fins de ExecMemberUpdateAndEnqueuePipeline.
type MemberUpdateAndEnqueueResult struct {
	NowMs             int64
	SpeedCommRaw      string
	SpeedCommFound    bool
	WroteObjectMember bool
	EnqueueErr        error
	SpeedCacheErr     error
	PublicCommErr     error
	InboxActivityErr  error
	ObjectMemberErr   error
}

// ExecMemberUpdateAndEnqueuePipeline regroupe en 1 RTT CoreClient (Cluster-safe) l'ensemble des écritures
// Speed Cache, index communautaire, InboxActivity, file Write-Behind EnqueueDB, WorkerQueue et
// éventuellement Object Cache Members si ObjectClient partage la même instance Redis.
func ExecMemberUpdateAndEnqueuePipeline(ctx context.Context, opts MemberUpdateAndEnqueueOpts) (MemberUpdateAndEnqueueResult, error) {
	var res MemberUpdateAndEnqueueResult
	if ConvMembers == nil || ConvParticipants == nil || InboxActivity == nil {
		return res, ErrNotInitialized
	}
	if err := ConvMembers.checkReady(); err != nil {
		return res, err
	}

	nowMs := opts.NowMs
	if nowMs <= 0 {
		nowMs = domain.NowMillis()
	}
	res.NowMs = nowMs

	memberBytes := opts.MemberLiteRaw
	var memberBuf *bytes.Buffer
	if len(memberBytes) == 0 && opts.MemberLiteData != nil {
		var err error
		memberBuf, err = marshalMsgPackToBuf(opts.MemberLiteData)
		if err != nil {
			return res, err
		}
		defer releaseMsgPackBuf(memberBuf)
		memberBytes = memberBuf.Bytes()
	}

	var objBuf *bytes.Buffer
	writeObjInPipe := opts.ObjectMemberData != nil && Members != nil && Members.IsReady() && Members.client == ConvMembers.client
	if writeObjInPipe {
		var err error
		objBuf, err = marshalMsgPackToBuf(opts.ObjectMemberData)
		if err != nil {
			return res, err
		}
		defer releaseMsgPackBuf(objBuf)
	}

	var (
		ae       *asyncEventEncoder
		encoded  []byte
		queueKey string
		statsKey string
	)
	if opts.Enqueue != nil {
		event := AsyncEvent{
			ID:        opts.Enqueue.ID,
			Type:      opts.Enqueue.Entity,
			Action:    opts.Enqueue.Action,
			Payload:   opts.Enqueue.Data,
			Targets:   opts.Enqueue.Target,
			Timestamp: nowMs,
		}
		var err error
		ae, encoded, err = marshalAsyncEvent(event)
		if err != nil {
			res.EnqueueErr = numan_error.NewInternal(err)
			return res, res.EnqueueErr
		}
		defer asyncEventBufPool.Put(ae)

		keyForSharding := opts.Enqueue.ID
		if opts.Enqueue.PartitionKey != 0 {
			keyForSharding = opts.Enqueue.PartitionKey
		}
		shardID := int(getShardID(keyForSharding))
		queueKey = QueueShardKey(shardID)
		statsKey = StatsShardKey(shardID)
	}

	client := ConvMembers.client
	pipe := client.Pipeline()

	var (
		convMemberCmd  *goredis.StatusCmd
		partCmd        *goredis.IntCmd
		inboxActCmd    *goredis.StatusCmd
		targetActCmd   *goredis.StatusCmd
		pubCommCmd     *goredis.IntCmd
		speedCommCmd   *goredis.StringCmd
		rpushCmd       *goredis.IntCmd
		hincrCmd       *goredis.IntCmd
		hsetnxCmd      *goredis.BoolCmd
		objMemberCmd   *goredis.StatusCmd
		workerLPushCmd *goredis.IntCmd
	)

	if len(memberBytes) > 0 {
		convMemberCmd = pipe.Set(ctx, ConvMembers.KeyCompositeInt64(opts.ConversationID, opts.UserID), memberBytes, ConvMembers.DefaultTTL)
	}
	if opts.UpdateParticipants {
		if opts.Active {
			partCmd = pipe.SAdd(ctx, ConvParticipants.KeyInt64(opts.ConversationID), opts.UserID)
		} else {
			partCmd = pipe.SRem(ctx, ConvParticipants.KeyInt64(opts.ConversationID), opts.UserID)
		}
	}
	if opts.InboxActivityUserID > 0 {
		inboxActCmd = pipe.Set(ctx, InboxActivity.KeyInt64(opts.InboxActivityUserID), nowMs, InboxActivity.DefaultTTL)
	}
	if opts.TargetInboxActivityUserID > 0 && opts.TargetInboxActivityUserID != opts.InboxActivityUserID {
		targetActCmd = pipe.Set(ctx, InboxActivity.KeyInt64(opts.TargetInboxActivityUserID), nowMs, InboxActivity.DefaultTTL)
	}
	if opts.RemovePublicComm && UserPublicComms != nil && UserPublicComms.IsReady() && opts.UserID > 0 && opts.ConversationID > 0 {
		pubCommCmd = pipe.SRem(ctx, UserPublicComms.KeyInt64(opts.UserID), opts.ConversationID)
	} else if opts.AddPublicComm && UserPublicComms != nil && UserPublicComms.IsReady() && opts.UserID > 0 && opts.ConversationID > 0 {
		pubCommCmd = pipe.SAdd(ctx, UserPublicComms.KeyInt64(opts.UserID), opts.ConversationID)
	}
	if opts.FetchSpeedCommunity && SpeedCommunity != nil && SpeedCommunity.IsReady() {
		speedCommCmd = pipe.Get(ctx, SpeedCommunity.KeyInt64(opts.ConversationID))
	}
	if opts.Enqueue != nil {
		rpushCmd = pipe.RPush(ctx, queueKey, encoded)
		hincrCmd = pipe.HIncrBy(ctx, statsKey, "count", 1)
		hsetnxCmd = pipe.HSetNX(ctx, statsKey, "ts", nowMs)
	}
	if opts.WorkerQueueKey != "" && len(opts.WorkerQueuePayload) > 0 && WorkerQueue != nil && WorkerQueue.IsReady() {
		workerLPushCmd = pipe.LPush(ctx, WorkerQueue.Key(opts.WorkerQueueKey), opts.WorkerQueuePayload)
	}
	if writeObjInPipe {
		objMemberCmd = pipe.Set(ctx, Members.KeyCompositeInt64(opts.ConversationID, opts.UserID), objBuf.Bytes(), Members.DefaultTTL)
	}

	_, _ = pipe.Exec(ctx)

	if convMemberCmd != nil && convMemberCmd.Err() != nil {
		res.SpeedCacheErr = convMemberCmd.Err()
	}
	if partCmd != nil && partCmd.Err() != nil && res.SpeedCacheErr == nil {
		res.SpeedCacheErr = partCmd.Err()
	}
	if targetActCmd != nil && targetActCmd.Err() != nil && res.SpeedCacheErr == nil {
		res.SpeedCacheErr = targetActCmd.Err()
	}
	if inboxActCmd != nil && inboxActCmd.Err() != nil {
		res.InboxActivityErr = inboxActCmd.Err()
	}
	if pubCommCmd != nil && pubCommCmd.Err() != nil {
		res.PublicCommErr = pubCommCmd.Err()
	}
	if speedCommCmd != nil {
		val, sErr := speedCommCmd.Result()
		if sErr == nil {
			res.SpeedCommRaw = val
			res.SpeedCommFound = true
		}
	}
	if rpushCmd != nil {
		if err := rpushCmd.Err(); err != nil {
			res.EnqueueErr = numan_error.NewInternal(err)
		} else if err := hincrCmd.Err(); err != nil {
			res.EnqueueErr = numan_error.NewInternal(err)
		} else if err := hsetnxCmd.Err(); err != nil {
			res.EnqueueErr = numan_error.NewInternal(err)
		}
	}
	if workerLPushCmd != nil && workerLPushCmd.Err() != nil && res.SpeedCacheErr == nil {
		res.SpeedCacheErr = workerLPushCmd.Err()
	}
	if objMemberCmd != nil {
		res.WroteObjectMember = true
		if objMemberCmd.Err() != nil {
			res.ObjectMemberErr = objMemberCmd.Err()
		}
	}

	return res, nil
}

// ExecIndexNewConversationPipeline indexe en 1 RTT CoreClient une nouvelle conversation (DM / Groupe / Communauté) :
// ConvMeta.Set + ConvParticipants.SAdd + ConvMembers.Set (pour tous les membres) + UserInbox ZAddWithCap (si lastMessageID > 0)
// + InboxActivity.Set (pour callerID).
func ExecIndexNewConversationPipeline(
	ctx context.Context,
	convID int64,
	convLite any,
	members []MemberSpeedCacheWrite,
	lastMessageID int64,
	maxInboxSize int,
	callerID int64,
	nowMs int64,
) error {
	if ConvMeta == nil || ConvMembers == nil || ConvParticipants == nil || InboxActivity == nil {
		return ErrNotInitialized
	}
	if err := ConvMeta.checkReady(); err != nil {
		return err
	}

	convBuf, err := marshalMsgPackToBuf(convLite)
	if err != nil {
		return err
	}
	defer releaseMsgPackBuf(convBuf)

	memberBufs := make([]*bytes.Buffer, len(members))
	defer func() {
		for _, b := range memberBufs {
			releaseMsgPackBuf(b)
		}
	}()
	for i, m := range members {
		b, err := marshalMsgPackToBuf(m.Data)
		if err != nil {
			return err
		}
		memberBufs[i] = b
	}

	client := ConvMeta.client
	ttlSeconds := int64(UserInbox.DefaultTTL.Seconds())
	scriptHash := zaddCapCompiled.Hash()

	runPipe := func() error {
		pipe := client.Pipeline()
		pipe.Set(ctx, ConvMeta.KeyInt64(convID), convBuf.Bytes(), ConvMeta.DefaultTTL)
		if len(members) > 0 {
			convPartKey := ConvParticipants.KeyInt64(convID)
			partIDs := make([]any, len(members))
			for i, m := range members {
				pipe.Set(ctx, ConvMembers.KeyCompositeInt64(m.ConversationID, m.UserID), memberBufs[i].Bytes(), ConvMembers.DefaultTTL)
				partIDs[i] = m.UserID
				if lastMessageID > 0 && UserInbox != nil && UserInbox.IsReady() {
					pipe.EvalSha(ctx, scriptHash, []string{UserInbox.KeyInt64(m.UserID)}, float64(lastMessageID), convID, maxInboxSize, ttlSeconds)
				}
			}
			pipe.SAdd(ctx, convPartKey, partIDs...)
		}
		if callerID > 0 {
			if nowMs <= 0 {
				nowMs = domain.NowMillis()
			}
			pipe.Set(ctx, InboxActivity.KeyInt64(callerID), nowMs, InboxActivity.DefaultTTL)
		}
		_, err := pipe.Exec(ctx)
		return err
	}

	err = runPipe()
	if lastMessageID > 0 && isNoScriptErr(err) {
		if _, loadErr := zaddCapCompiled.Load(ctx, client).Result(); loadErr != nil {
			return loadErr
		}
		err = runPipe()
	}
	return err
}
