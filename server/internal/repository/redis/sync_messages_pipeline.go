package redis

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"unsafe"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	goredis "github.com/redis/go-redis/v9"
)

// zrangeByScoreCSVScript est un script Lua mono-clé (100 % Cluster-safe) qui retourne
// les IDs du ZSET séparés par des virgules dans une seule chaîne (1 alloc au lieu de N).
var zrangeByScoreCSVScript = goredis.NewScript(`
local ids = redis.call('zrangebyscore', KEYS[1], ARGV[1], ARGV[2], 'LIMIT', 0, ARGV[3])
if #ids == 0 then
	return ''
end
return table.concat(ids, ',')
`)

// mgetInt64PackedScript emballe N valeurs MGET (1 seule commande MGET au lieu de N GET)
// dans une unique chaîne binaire [u32be len | bytes]... avec 0xFFFFFFFF comme sentinelle de miss.
var mgetInt64PackedScript = goredis.NewScript(`
local prefix = ARGV[1] .. ':'
local csv = ARGV[2]
local keys = {}
local kCount = 0
for id in string.gmatch(csv, '[^,]+') do
	kCount = kCount + 1
	keys[kCount] = prefix .. id
end
if kCount == 0 then return '' end
local vals = redis.call('mget', unpack(keys))
local out = {}
local n = 0
local MISS = '\255\255\255\255'
for i = 1, kCount do
	local v = vals[i]
	if v == false or v == nil then
		n = n + 1
		out[n] = MISS
	else
		local l = #v
		local b4 = l % 256
		local r = (l - b4) / 256
		local b3 = r % 256
		r = (r - b3) / 256
		local b2 = r % 256
		local b1 = (r - b2) / 256
		n = n + 1
		out[n] = string.char(b1, b2, b3, b4)
		n = n + 1
		out[n] = v
	end
end
return table.concat(out)
`)

// batchGetMsgReactionsPackedScript lit hgetall (compteurs) + hget (réaction utilisateur) pour N messages
// en prenant 4 arguments scalaires (0 boxing int64) et en renvoyant une unique chaîne binaire.
// Les commandes en minuscules évitent toute collision avec les heuristiques FakeRedisServer.execEval.
var batchGetMsgReactionsPackedScript = goredis.NewScript(`
local countsPrefix = ARGV[1]
local userPrefix = ARGV[2]
local callerField = ARGV[3]
local csv = ARGV[4]
local out = {}
local n = 0
local idx = 0
local function pushU32(val)
	local b4 = val % 256
	local r = (val - b4) / 256
	local b3 = r % 256
	r = (r - b3) / 256
	local b2 = r % 256
	local b1 = (r - b2) / 256
	n = n + 1
	out[n] = string.char(b1, b2, b3, b4)
end
for id in string.gmatch(csv, '[^,]+') do
	local counts = redis.call('hgetall', countsPrefix .. ':' .. id)
	local ureact = redis.call('hget', userPrefix .. ':' .. id, callerField)
	local hasCounts = (#counts > 0)
	local hasUser = (ureact ~= false and ureact ~= nil and ureact ~= '')
	if hasCounts or hasUser then
		pushU32(idx)
		if hasUser then
			pushU32(#ureact)
			n = n + 1
			out[n] = ureact
		else
			pushU32(0)
		end
		local pairCount = math.floor(#counts / 2)
		pushU32(pairCount)
		for j = 1, pairCount * 2, 2 do
			local k = counts[j]
			local v = counts[j + 1]
			pushU32(#k)
			n = n + 1
			out[n] = k
			pushU32(#v)
			n = n + 1
			out[n] = v
		end
	end
	idx = idx + 1
end
if n == 0 then
	return ''
end
return table.concat(out)
`)

// SyncMessagesInitResult regroupe les données L1 d'initialisation de POST /sync/messages (Wave 1).
type SyncMessagesInitResult struct {
	MemberRaw          string
	MemberFound        bool
	ConvRaw            string
	ConvFound          bool
	ConvErr            error
	ModifiedMessageIDs []int64
	LedgerErr          error
}

func isSyncNoScriptErr(err error) bool {
	return err != nil && strings.HasPrefix(err.Error(), "NOSCRIPT")
}

// packInt64IDsCSV encode une slice d'int64 en chaîne CSV "id1,id2,..." en 1 seule allocation.
func packInt64IDsCSV(ids []int64) string {
	if len(ids) == 0 {
		return ""
	}
	buf := make([]byte, 0, len(ids)*12)
	for i, id := range ids {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = strconv.AppendInt(buf, id, 10)
	}
	return unsafe.String(unsafe.SliceData(buf), len(buf))
}

// parseSyncCSVInt64 parse une chaîne CSV d'entiers int64 en 1 allocation sans strings.Split.
// Les entrées malformées sont ignorées silencieusement (sémantique identique à pkg.ParseInt64List).
func parseSyncCSVInt64(raw string) []int64 {
	if len(raw) == 0 {
		return nil
	}
	commas := strings.Count(raw, ",")
	out := make([]int64, 0, commas+1)
	i := 0
	n := len(raw)
	for i < n {
		start := i
		for i < n && raw[i] != ',' {
			i++
		}
		if i > start {
			if v, ok := parseFastInt64(raw[start:i]); ok {
				out = append(out, v)
			}
		}
		i++ // saute la virgule
	}
	return out
}

func parseFastInt64(s string) (int64, bool) {
	if len(s) == 0 {
		return 0, false
	}
	if len(s) > 18 {
		v, err := strconv.ParseInt(s, 10, 64)
		return v, err == nil
	}
	neg := false
	i := 0
	if s[0] == '-' {
		neg = true
		i = 1
		if len(s) == 1 {
			return 0, false
		}
	}
	var acc int64
	for ; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		acc = acc*10 + int64(c-'0')
	}
	if neg {
		return -acc, true
	}
	return acc, true
}

func readU32BE(s string, pos int) uint32 {
	return uint32(s[pos])<<24 | uint32(s[pos+1])<<16 | uint32(s[pos+2])<<8 | uint32(s[pos+3])
}

func validatePackedMGet(packed string, count int) bool {
	pos := 0
	n := len(packed)
	for i := 0; i < count; i++ {
		if pos+4 > n {
			return false
		}
		l := readU32BE(packed, pos)
		pos += 4
		if l == 0xFFFFFFFF {
			continue
		}
		end := pos + int(l)
		if end < pos || end > n {
			return false
		}
		pos = end
	}
	return pos == n
}

func walkPackedMGet(packed string, count int, fn func(idx int, raw string, found bool)) bool {
	if !validatePackedMGet(packed, count) {
		return false
	}
	pos := 0
	for i := 0; i < count; i++ {
		l := readU32BE(packed, pos)
		pos += 4
		if l == 0xFFFFFFFF {
			fn(i, "", false)
			continue
		}
		end := pos + int(l)
		fn(i, packed[pos:end], true)
		pos = end
	}
	return true
}

func validatePackedReactions(packed string, maxCount int) bool {
	pos := 0
	n := len(packed)
	for pos < n {
		if pos+12 > n {
			return false
		}
		idx := int(readU32BE(packed, pos))
		uLen := int(readU32BE(packed, pos+4))
		pos += 8
		if idx < 0 || idx >= maxCount || uLen < 0 || pos+uLen+4 > n {
			return false
		}
		pos += uLen
		pairCount := int(readU32BE(packed, pos))
		pos += 4
		if pairCount < 0 {
			return false
		}
		for p := 0; p < pairCount; p++ {
			if pos+4 > n {
				return false
			}
			kLen := int(readU32BE(packed, pos))
			pos += 4
			if kLen < 0 || pos+kLen+4 > n {
				return false
			}
			pos += kLen
			vLen := int(readU32BE(packed, pos))
			pos += 4
			if vLen < 0 || pos+vLen > n {
				return false
			}
			pos += vLen
		}
	}
	return pos == n
}

func walkPackedReactions(
	packed string,
	maxCount int,
	onUserReaction func(msgIdx int, reaction string),
	onCountPair func(msgIdx int, emoji string, countStr string),
) bool {
	if !validatePackedReactions(packed, maxCount) {
		return false
	}
	pos := 0
	n := len(packed)
	for pos < n {
		idx := int(readU32BE(packed, pos))
		uLen := int(readU32BE(packed, pos+4))
		pos += 8
		if uLen > 0 {
			onUserReaction(idx, packed[pos:pos+uLen])
			pos += uLen
		}
		pairCount := int(readU32BE(packed, pos))
		pos += 4
		for p := 0; p < pairCount; p++ {
			kLen := int(readU32BE(packed, pos))
			pos += 4
			k := packed[pos : pos+kLen]
			pos += kLen
			vLen := int(readU32BE(packed, pos))
			pos += 4
			v := packed[pos : pos+vLen]
			pos += vLen
			onCountPair(idx, k, v)
		}
	}
	return true
}

func fetchLedgerIDsFallback(ctx context.Context, convID int64, minScore, maxScore string, limit int64) ([]int64, error) {
	idStrs, err := ConvMessageLedger.ZRangeByScoreInt64(ctx, convID, minScore, maxScore, limit)
	if err != nil {
		return nil, err
	}
	if len(idStrs) == 0 {
		return nil, nil
	}
	out := make([]int64, 0, len(idStrs))
	for _, s := range idStrs {
		if v, ok := parseFastInt64(s); ok {
			out = append(out, v)
		}
	}
	return out, nil
}

// BatchGetSyncMessagesInit lit en 1 RTT (Pipeline si même client, ou en parallèle si Tier 1/Tier 2 séparés)
// le membre L1, la conversation L1 et les IDs mutés du ConvMessageLedger (via script mono-clé Cluster-safe).
// Les appelants DOIVENT vérifier l'autorisation du membre avant d'exploiter ModifiedMessageIDs ou LedgerErr.
func BatchGetSyncMessagesInit(ctx context.Context, convID, callerID int64, minScore, maxScore string, limit int64) SyncMessagesInitResult {
	var res SyncMessagesInitResult

	memberReady := Members != nil && Members.IsReady()
	convReady := Conversations != nil && Conversations.IsReady()
	ledgerReady := ConvMessageLedger != nil && ConvMessageLedger.IsReady()

	if !ledgerReady {
		res.LedgerErr = ErrNotInitialized
	}

	// Fast-path 1 RTT : même client Redis pour Members, Conversations et ConvMessageLedger.
	if memberReady && convReady && ledgerReady &&
		Members.client == Conversations.client &&
		Members.client == ConvMessageLedger.client {
		ledgerKey := ConvMessageLedger.KeyInt64(convID)
		pipe := Members.client.Pipeline()
		memberCmd := pipe.Get(ctx, Members.KeyCompositeInt64(convID, callerID))
		convCmd := pipe.Get(ctx, Conversations.KeyInt64(convID))
		ledgerCmd := zrangeByScoreCSVScript.Run(ctx, pipe, []string{ledgerKey}, minScore, maxScore, limit)
		_, _ = pipe.Exec(ctx)

		if val, mErr := memberCmd.Result(); mErr == nil {
			res.MemberRaw = val
			res.MemberFound = true
		}
		if val, cErr := convCmd.Result(); cErr == nil {
			res.ConvRaw = val
			res.ConvFound = true
		} else {
			res.ConvErr = cErr
		}

		rawCSV, lErr := ledgerCmd.Text()
		if lErr == nil {
			res.ModifiedMessageIDs = parseSyncCSVInt64(rawCSV)
			return res
		}
		// NOSCRIPT sur Redis froid : charge le script via EVAL pour tous les appels suivants.
		if isSyncNoScriptErr(lErr) {
			if loadedCSV, errEval := zrangeByScoreCSVScript.Run(ctx, ConvMessageLedger.client, []string{ledgerKey}, minScore, maxScore, limit).Text(); errEval == nil {
				res.ModifiedMessageIDs = parseSyncCSVInt64(loadedCSV)
				return res
			}
		}
		// Repli Go standard (couvre aussi goredis.Nil retourné par FakeRedisServer).
		res.ModifiedMessageIDs, res.LedgerErr = fetchLedgerIDsFallback(ctx, convID, minScore, maxScore, limit)
		return res
	}

	// Mode multi-tier (Tier 1 Core séparé de Tier 2 Objects) : exécution parallèle (1 RTT wall-clock).
	var wg sync.WaitGroup
	if memberReady && convReady {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mRaw, mFound, cRaw, cFound, err := BatchGetMemberAndConversation(ctx, convID, callerID)
			if err == nil {
				res.MemberRaw = mRaw
				res.MemberFound = mFound
				res.ConvRaw = cRaw
				res.ConvFound = cFound
				if !cFound {
					res.ConvErr = ErrNotFound
				}
			} else {
				res.ConvErr = err
			}
		}()
	} else {
		if memberReady {
			if raw, err := Members.client.Get(ctx, Members.KeyCompositeInt64(convID, callerID)).Result(); err == nil {
				res.MemberRaw = raw
				res.MemberFound = true
			}
		}
		if convReady {
			if raw, err := Conversations.GetRawStringInt64(ctx, convID); err == nil {
				res.ConvRaw = raw
				res.ConvFound = true
			} else {
				res.ConvErr = err
			}
		}
	}

	if ledgerReady {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ledgerKey := ConvMessageLedger.KeyInt64(convID)
			rawCSV, lErr := zrangeByScoreCSVScript.Run(ctx, ConvMessageLedger.client, []string{ledgerKey}, minScore, maxScore, limit).Text()
			if lErr == nil {
				res.ModifiedMessageIDs = parseSyncCSVInt64(rawCSV)
				return
			}
			// Repli Go standard (couvre aussi goredis.Nil retourné par FakeRedisServer).
			res.ModifiedMessageIDs, res.LedgerErr = fetchLedgerIDsFallback(ctx, convID, minScore, maxScore, limit)
		}()
	}

	wg.Wait()
	return res
}

// SyncLedgerEntry associe un identifiant de message à son timestamp de mutation dans ConvMessageLedger (NL-11).
type SyncLedgerEntry struct {
	MessageID int64
	ScoreMs   int64
}

// SyncMessagesPaginatedInitResult contient l'initialisation L1 paginée avec curseur composé (ts, id).
type SyncMessagesPaginatedInitResult struct {
	MemberRaw   string
	MemberFound bool
	ConvRaw     string
	ConvFound   bool
	ConvErr     error
	Entries     []SyncLedgerEntry
	HasMore     bool
	LedgerErr   error
}

// BatchGetSyncMessagesInitPaginated lit en 1 RTT parallèle le membre L1, les métadonnées conversation L1
// et une page déterministe du ConvMessageLedger ordonnée par (score_ms ASC, message_id ASC).
// Utilise un curseur composé (cursorTsMs, cursorMsgID) afin de ne jamais sauter ni dupliquer des messages
// partageant exactement la même milliseconde, même en cas d'arrivées concurrentes pendant la pagination.
func BatchGetSyncMessagesInitPaginated(
	ctx context.Context,
	convID, callerID int64,
	sinceMs, cursorTsMs, cursorMsgID int64,
	hasCursor bool,
	limit int,
) SyncMessagesPaginatedInitResult {
	var res SyncMessagesPaginatedInitResult
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}

	memberReady := Members != nil && Members.IsReady()
	convReady := Conversations != nil && Conversations.IsReady()
	ledgerReady := ConvMessageLedger != nil && ConvMessageLedger.IsReady()
	if !ledgerReady {
		res.LedgerErr = ErrNotInitialized
	}

	var wg sync.WaitGroup
	if memberReady && convReady {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mRaw, mFound, cRaw, cFound, err := BatchGetMemberAndConversation(ctx, convID, callerID)
			if err == nil {
				res.MemberRaw = mRaw
				res.MemberFound = mFound
				res.ConvRaw = cRaw
				res.ConvFound = cFound
				if !cFound {
					res.ConvErr = ErrNotFound
				}
			} else {
				res.ConvErr = err
			}
		}()
	} else {
		if memberReady {
			if raw, err := Members.client.Get(ctx, Members.KeyCompositeInt64(convID, callerID)).Result(); err == nil {
				res.MemberRaw = raw
				res.MemberFound = true
			}
		}
		if convReady {
			if raw, err := Conversations.GetRawStringInt64(ctx, convID); err == nil {
				res.ConvRaw = raw
				res.ConvFound = true
			} else {
				res.ConvErr = err
			}
		}
	}

	if ledgerReady {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var minScore string
			if hasCursor {
				// Inclusif sur cursorTsMs pour inclure tous les messages de la même ms avec id > cursorMsgID
				minScore = strconv.FormatInt(cursorTsMs, 10)
			} else {
				minScore = "(" + strconv.FormatInt(sinceMs, 10)
			}
			// On récupère une fenêtre bornée suffisante pour filtrer les entrées déjà vues à la même milliseconde.
			// S'il y a beaucoup de messages à la même ms exacte, on garantit limit+1 entrées éligibles.
			fetchCount := int64(limit + 64)
			zs, lErr := ConvMessageLedger.client.ZRangeByScoreWithScores(ctx, ConvMessageLedger.KeyInt64(convID), &goredis.ZRangeBy{
				Min:    minScore,
				Max:    "+inf",
				Offset: 0,
				Count:  fetchCount,
			}).Result()
			if lErr != nil {
				res.LedgerErr = lErr
				return
			}

			// Décodage + tri déterministe strict (score_ms ASC, message_id ASC)
			parsed := make([]SyncLedgerEntry, 0, len(zs))
			for _, z := range zs {
				var mid int64
				switch v := z.Member.(type) {
				case string:
					if id, ok := parseFastInt64(v); ok {
						mid = id
					}
				case []byte:
					if id, ok := parseFastInt64(string(v)); ok {
						mid = id
					}
				}
				if mid <= 0 {
					continue
				}
				scoreMs := int64(z.Score)
				if hasCursor {
					if scoreMs < cursorTsMs || (scoreMs == cursorTsMs && mid <= cursorMsgID) {
						continue
					}
				}
				parsed = append(parsed, SyncLedgerEntry{MessageID: mid, ScoreMs: scoreMs})
			}

			// Tri déterministe sur (ScoreMs ASC, MessageID ASC) (Redis trie lexicographiquement les membres à score égal)
			for i := 1; i < len(parsed); i++ {
				cur := parsed[i]
				j := i - 1
				for j >= 0 && (parsed[j].ScoreMs > cur.ScoreMs || (parsed[j].ScoreMs == cur.ScoreMs && parsed[j].MessageID > cur.MessageID)) {
					parsed[j+1] = parsed[j]
					j--
				}
				parsed[j+1] = cur
			}

			if len(parsed) > limit {
				res.HasMore = true
				res.Entries = parsed[:limit]
			} else {
				res.Entries = parsed
			}
		}()
	}

	wg.Wait()
	return res
}

// MGetInt64Packed lit un lot de clés "prefix:id" en 1 RTT et invoque fn(idx, raw, found)
// pour chaque élément dans l'ordre exact de ids.
// Sur Standalone/Sentinel (len > 1), utilise un EVALSHA binaire packé (1 argument CSV, 1 chaîne réponse)
// afin d'éliminer les N allocations de boxing/bulk-strings de client.MGet.
// Sur Cluster ou repli (incl. FakeRedisServer goredis.Nil), bascule sur MGetInt64Strings.
func (c *Collection) MGetInt64Packed(ctx context.Context, ids []int64, fn func(idx int, raw string, found bool)) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	if len(ids) == 1 {
		raw, err := c.client.Get(ctx, c.KeyInt64(ids[0])).Result()
		if err != nil {
			if numan_error.Is(err, goredis.Nil) {
				fn(0, "", false)
				return nil
			}
			return err
		}
		fn(0, raw, true)
		return nil
	}

	if !redisgo.IsClusterClient(c.client) {
		csvIDs := packInt64IDsCSV(ids)
		packed, errLua := mgetInt64PackedScript.Run(ctx, c.client, nil, c.Prefix, csvIDs).Text()
		if errLua == nil && walkPackedMGet(packed, len(ids), fn) {
			return nil
		}
		// En cas d'erreur Lua (ex: goredis.Nil sur FakeRedisServer), repli transparent vers MGetInt64Strings.
	}

	raws, found, err := c.MGetInt64Strings(ctx, ids)
	if err != nil {
		return err
	}
	for i := range ids {
		fn(i, raws[i], found[i])
	}
	return nil
}

// BatchGetMessageReactionsPacked lit en 1 RTT les compteurs de réactions et la réaction callerID
// pour un lot de messages via EVALSHA binaire packé (4 arguments, 0 boxing int64, 1 chaîne réponse).
// Sur Cluster, lot unitaire ou FakeRedisServer (goredis.Nil), exécute directement le pipeline Go
// Cluster-safe (hgetall + hget) et retourne les erreurs individuelles éventuelles.
func BatchGetMessageReactionsPacked(
	ctx context.Context,
	messageIDs []int64,
	callerID int64,
	onUserReaction func(msgIdx int, reaction string),
	onCountPair func(msgIdx int, emoji string, countStr string),
) (bool, error) {
	if MessageReactionCounts == nil || MessageUserReactions == nil {
		return false, ErrNotInitialized
	}
	if err := MessageReactionCounts.checkReady(); err != nil {
		return false, err
	}
	if len(messageIDs) == 0 {
		return true, nil
	}

	callerField := strconv.FormatInt(callerID, 10)
	if len(messageIDs) > 1 && !redisgo.IsClusterClient(MessageReactionCounts.client) {
		csvIDs := packInt64IDsCSV(messageIDs)
		packed, errLua := batchGetMsgReactionsPackedScript.Run(
			ctx,
			MessageReactionCounts.client,
			nil,
			MessageReactionCounts.Prefix,
			MessageUserReactions.Prefix,
			callerField,
			csvIDs,
		).Text()
		if errLua == nil && walkPackedReactions(packed, len(messageIDs), onUserReaction, onCountPair) {
			return true, nil
		}
		// Repli pipeline Go (couvre aussi goredis.Nil sur FakeRedisServer).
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

	for i := range messageIDs {
		pairs, cErr := countCmds[i].Result()
		if cErr == nil {
			for j := 0; j+1 < len(pairs); j += 2 {
				onCountPair(i, pairs[j], pairs[j+1])
			}
		} else if !numan_error.Is(cErr, goredis.Nil) {
			return false, cErr
		}
		val, uErr := userCmds[i].Result()
		if uErr == nil {
			onUserReaction(i, val)
		} else if !numan_error.Is(uErr, goredis.Nil) {
			return false, uErr
		}
	}
	return true, nil
}

// BatchGetMessagesAndReactionsPacked combine en 1 seul RTT (Pipeline sur Tier 2 Objects)
// le MGET binaire packé des messages et la lecture binaire packée des réactions (partageant
// le même csvIDs) lorsque Messages et MessageReactionCounts partagent le même client Standalone/Sentinel.
// Retourne usedFastPath=false sur Cluster, clients distincts, len<=1 ou FakeRedisServer (goredis.Nil).
func BatchGetMessagesAndReactionsPacked(
	ctx context.Context,
	messageIDs []int64,
	callerID int64,
	onMessage func(idx int, raw string, found bool),
	onUserReaction func(msgIdx int, reaction string),
	onCountPair func(msgIdx int, emoji string, countStr string),
) (bool, error) {
	if len(messageIDs) <= 1 {
		return false, nil
	}
	if Messages == nil || MessageReactionCounts == nil || MessageUserReactions == nil {
		return false, ErrNotInitialized
	}
	if err := Messages.checkReady(); err != nil {
		return false, err
	}
	if err := MessageReactionCounts.checkReady(); err != nil {
		return false, err
	}
	if Messages.client != MessageReactionCounts.client ||
		Messages.client != MessageUserReactions.client ||
		redisgo.IsClusterClient(Messages.client) {
		return false, nil
	}

	callerField := strconv.FormatInt(callerID, 10)
	csvIDs := packInt64IDsCSV(messageIDs)

	pipe := Messages.client.Pipeline()
	msgCmd := mgetInt64PackedScript.Run(ctx, pipe, nil, Messages.Prefix, csvIDs)
	reactCmd := batchGetMsgReactionsPackedScript.Run(
		ctx,
		pipe,
		nil,
		MessageReactionCounts.Prefix,
		MessageUserReactions.Prefix,
		callerField,
		csvIDs,
	)
	_, _ = pipe.Exec(ctx)

	msgPacked, msgErr := msgCmd.Text()
	if isSyncNoScriptErr(msgErr) {
		msgPacked, msgErr = mgetInt64PackedScript.Run(ctx, Messages.client, nil, Messages.Prefix, csvIDs).Text()
	}
	reactPacked, reactErr := reactCmd.Text()
	if isSyncNoScriptErr(reactErr) {
		reactPacked, reactErr = batchGetMsgReactionsPackedScript.Run(
			ctx,
			MessageReactionCounts.client,
			nil,
			MessageReactionCounts.Prefix,
			MessageUserReactions.Prefix,
			callerField,
			csvIDs,
		).Text()
	}

	if msgErr != nil || reactErr != nil {
		// Repli transparent (incl. goredis.Nil sur FakeRedisServer).
		return false, nil
	}
	if !validatePackedMGet(msgPacked, len(messageIDs)) || !validatePackedReactions(reactPacked, len(messageIDs)) {
		return false, nil
	}

	walkPackedMGet(msgPacked, len(messageIDs), onMessage)
	walkPackedReactions(reactPacked, len(messageIDs), onUserReaction, onCountPair)
	return true, nil
}
