package redis

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	goredis "github.com/redis/go-redis/v9"
)

// ErrInteractionMutationConflict est retourné lorsqu'un client réutilise un client_mutation_id
// déjà enregistré pour une opération ou une publication différente (NL-7 Scénario M).
var ErrInteractionMutationConflict = numan_error.New("client_mutation_id already used with a different operation or post_id")

// InteractionAppendResult est le résultat atomique de AppendInteractionEventAtomic (NL-7).
type InteractionAppendResult struct {
	PrevRev  int64
	NewRev   int64
	Replayed bool
	Event    sync_models.InteractionEvent
}

// Clés hash-taggées Redis Cluster pour garantir qu'un même script Lua manipule
// revision, journal FIFO et table d'idempotence dans le même slot Cluster (NL-7 §5.5).
func interactionRevKey(userID int64) string {
	return "interactions:{" + strconv.FormatInt(userID, 10) + "}:revision"
}

func interactionJournalKey(userID int64) string {
	return "interactions:{" + strconv.FormatInt(userID, 10) + "}:journal"
}

func interactionMutsKey(userID int64) string {
	return "interactions:{" + strconv.FormatInt(userID, 10) + "}:muts"
}

// appendInteractionEventScript exécute atomiquement dans le même slot Redis Cluster :
//  1. Vérifie l'idempotence par client_mutation_id (si fourni).
//     - Même (op, post_id) -> retourne {replayed=1, rev, rev} sans incrémenter ni dupliquer.
//     - Différent (op, post_id) -> retourne {-1, 0, 0} (conflit 409).
//  2. Incrémente interactions:{uid}:revision de façon strictement monotone (plancher durable).
//  3. Ajoute l'événement compact dans le ZSET FIFO interactions:{uid}:journal (score = rev).
//  4. Tronque les plus anciens événements si la cardinalité dépasse MAX_INTERACTION_EVENTS.
//  5. Enregistre client_mutation_id -> "op:post_id:rev" et rafraîchit le TTL long sur les 3 clés.
var appendInteractionEventScript = goredis.NewScript(`
local revKey = KEYS[1]
local journalKey = KEYS[2]
local mutsKey = KEYS[3]

local floor = tonumber(ARGV[1]) or 0
local op = ARGV[2]
local postID = ARGV[3]
local occurredMs = ARGV[4]
local mutID = ARGV[5]
local maxEvents = tonumber(ARGV[6]) or 200
local ttlSec = tonumber(ARGV[7]) or 7776000

if mutID ~= '' then
	local existing = redis.call('HGET', mutsKey, mutID)
	if existing ~= false and existing ~= nil then
		local eOp, ePost, eRev = string.match(existing, '([^:]+):([^:]+):([^:]+)')
		if eOp == op and ePost == postID then
			local r = tonumber(eRev) or 0
			return {1, r, r}
		else
			return {-1, 0, 0}
		end
	end
end

local cur = tonumber(redis.call('GET', revKey)) or 0
if cur < floor then
	cur = floor
end
local nxt = cur + 1
redis.call('SET', revKey, nxt)

local member = nxt .. ':' .. op .. ':' .. postID .. ':' .. occurredMs .. ':' .. mutID
redis.call('ZADD', journalKey, nxt, member)

local card = redis.call('ZCARD', journalKey)
if card > maxEvents then
	redis.call('ZREMRANGEBYRANK', journalKey, 0, card - maxEvents - 1)
end

if mutID ~= '' then
	redis.call('HSET', mutsKey, mutID, op .. ':' .. postID .. ':' .. nxt)
	redis.call('EXPIRE', mutsKey, ttlSec)
end
redis.call('EXPIRE', revKey, ttlSec)
redis.call('EXPIRE', journalKey, ttlSec)

return {0, cur, nxt}
`)

// AppendInteractionEventAtomic attribue une révision monotone, enregistre l'événement dans
// la FIFO bornée Redis Core et gère l'idempotence par client_mutation_id de façon atomique (NL-7).
func AppendInteractionEventAtomic(
	ctx context.Context,
	userID int64,
	opCode int16,
	postID int64,
	occurredAtMs int64,
	clientMutationID string,
	durableFloorRev int64,
) (InteractionAppendResult, error) {
	if InteractionRev == nil || !InteractionRev.IsReady() {
		return InteractionAppendResult{}, ErrNotInitialized
	}
	client := redisgo.CoreClient()
	if client == nil {
		return InteractionAppendResult{}, ErrNotInitialized
	}

	maxEvents := variables.MaxInteractionJournalEvents
	if maxEvents <= 0 {
		maxEvents = 200
	}
	ttlSec := int64(variables.InteractionJournalTTL / time.Second)
	if ttlSec <= 0 {
		ttlSec = 90 * 24 * 3600
	}
	mutID := strings.TrimSpace(clientMutationID)
	opStr := strconv.FormatInt(int64(opCode), 10)
	postStr := strconv.FormatInt(postID, 10)
	occStr := strconv.FormatInt(occurredAtMs, 10)

	keys := []string{
		interactionRevKey(userID),
		interactionJournalKey(userID),
		interactionMutsKey(userID),
	}

	res, err := appendInteractionEventScript.Run(ctx, client, keys, durableFloorRev, opStr, postStr, occStr, mutID, maxEvents, ttlSec).Int64Slice()
	if err == nil && len(res) == 3 {
		return buildAppendResult(userID, opCode, postID, occurredAtMs, mutID, res)
	}
	if err != nil && err != goredis.Nil {
		return InteractionAppendResult{}, err
	}

	// Fallback Go standard (couvre FakeRedisServer en tests unitaires qui retourne redis.Nil sur EVAL).
	return appendInteractionEventGoFallback(ctx, client, keys, userID, opCode, postID, occurredAtMs, mutID, durableFloorRev, maxEvents, ttlSec)
}

func buildAppendResult(userID int64, opCode int16, postID, occurredAtMs int64, mutID string, res []int64) (InteractionAppendResult, error) {
	status, prevRev, newRev := res[0], res[1], res[2]
	if status == -1 {
		return InteractionAppendResult{}, ErrInteractionMutationConflict
	}
	return InteractionAppendResult{
		PrevRev:  prevRev,
		NewRev:   newRev,
		Replayed: status == 1,
		Event: sync_models.InteractionEvent{
			UserID:           userID,
			Rev:              newRev,
			Op:               variables.InteractionOpName(opCode),
			OpCode:           opCode,
			PostID:           postID,
			OccurredAtMs:     occurredAtMs,
			ClientMutationID: mutID,
		},
	}, nil
}

func appendInteractionEventGoFallback(
	ctx context.Context,
	client goredis.UniversalClient,
	keys []string,
	userID int64,
	opCode int16,
	postID, occurredAtMs int64,
	mutID string,
	durableFloorRev, maxEvents, ttlSec int64,
) (InteractionAppendResult, error) {
	revKey, journalKey, mutsKey := keys[0], keys[1], keys[2]
	opStr := strconv.FormatInt(int64(opCode), 10)
	postStr := strconv.FormatInt(postID, 10)

	if mutID != "" {
		existing, errGet := client.HGet(ctx, mutsKey, mutID).Result()
		if errGet == nil && existing != "" {
			parts := strings.SplitN(existing, ":", 3)
			if len(parts) == 3 && parts[0] == opStr && parts[1] == postStr {
				rev, _ := strconv.ParseInt(parts[2], 10, 64)
				return buildAppendResult(userID, opCode, postID, occurredAtMs, mutID, []int64{1, rev, rev})
			}
			return InteractionAppendResult{}, ErrInteractionMutationConflict
		}
	}

	var cur int64
	if raw, errGet := client.Get(ctx, revKey).Result(); errGet == nil {
		cur, _ = strconv.ParseInt(raw, 10, 64)
	}
	if cur < durableFloorRev {
		cur = durableFloorRev
	}
	nxt := cur + 1
	ttl := time.Duration(ttlSec) * time.Second

	member := fmt.Sprintf("%d:%d:%d:%d:%s", nxt, opCode, postID, occurredAtMs, mutID)
	pipe := client.Pipeline()
	pipe.Set(ctx, revKey, strconv.FormatInt(nxt, 10), ttl)
	pipe.ZAdd(ctx, journalKey, goredis.Z{Score: float64(nxt), Member: member})
	if mutID != "" {
		pipe.HSet(ctx, mutsKey, mutID, fmt.Sprintf("%d:%d:%d", opCode, postID, nxt))
		pipe.Expire(ctx, mutsKey, ttl)
	}
	pipe.Expire(ctx, journalKey, ttl)
	if _, errExec := pipe.Exec(ctx); errExec != nil {
		return InteractionAppendResult{}, errExec
	}

	if card, errCard := client.ZCard(ctx, journalKey).Result(); errCard == nil && card > maxEvents {
		_ = client.ZRemRangeByRank(ctx, journalKey, 0, card-maxEvents-1).Err()
	}

	return buildAppendResult(userID, opCode, postID, occurredAtMs, mutID, []int64{0, cur, nxt})
}

// GetInteractionCurrentRevL1 lit la révision courante d'interactions d'un utilisateur depuis Redis Core.
func GetInteractionCurrentRevL1(ctx context.Context, userID int64) (int64, bool, error) {
	if InteractionRev == nil || !InteractionRev.IsReady() {
		return 0, false, ErrNotInitialized
	}
	client := redisgo.CoreClient()
	if client == nil {
		return 0, false, ErrNotInitialized
	}
	raw, err := client.Get(ctx, interactionRevKey(userID)).Result()
	if err != nil {
		if err == goredis.Nil {
			return 0, false, nil
		}
		return 0, false, err
	}
	v, errParse := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if errParse != nil {
		return 0, false, errParse
	}
	return v, true, nil
}

// LoadInteractionEventsRangeL1 lit les événements dans la FIFO Redis Core pour (afterRev, toRev].
// L'appelant DOIT vérifier la continuité exacte des révisions retournées (la FIFO est bornée).
func LoadInteractionEventsRangeL1(ctx context.Context, userID, afterRev, toRev int64, limit int64) ([]sync_models.InteractionEvent, error) {
	if InteractionJournal == nil || !InteractionJournal.IsReady() {
		return nil, ErrNotInitialized
	}
	client := redisgo.CoreClient()
	if client == nil {
		return nil, ErrNotInitialized
	}
	maxScore := "+inf"
	if toRev > 0 {
		maxScore = strconv.FormatInt(toRev, 10)
	}
	members, err := client.ZRangeByScore(ctx, interactionJournalKey(userID), &goredis.ZRangeBy{
		Min:    "(" + strconv.FormatInt(afterRev, 10),
		Max:    maxScore,
		Offset: 0,
		Count:  limit,
	}).Result()
	if err != nil {
		if err == goredis.Nil {
			return nil, nil
		}
		return nil, err
	}

	out := make([]sync_models.InteractionEvent, 0, len(members))
	for _, m := range members {
		parts := strings.SplitN(m, ":", 5)
		if len(parts) < 4 {
			continue
		}
		rev, errR := strconv.ParseInt(parts[0], 10, 64)
		opInt, errO := strconv.ParseInt(parts[1], 10, 16)
		postID, errP := strconv.ParseInt(parts[2], 10, 64)
		occMs, errT := strconv.ParseInt(parts[3], 10, 64)
		if errR != nil || errO != nil || errP != nil || errT != nil {
			continue
		}
		mutID := ""
		if len(parts) == 5 {
			mutID = parts[4]
		}
		opCode := int16(opInt)
		out = append(out, sync_models.InteractionEvent{
			UserID:           userID,
			Rev:              rev,
			Op:               variables.InteractionOpName(opCode),
			OpCode:           opCode,
			PostID:           postID,
			OccurredAtMs:     occMs,
			ClientMutationID: mutID,
		})
	}
	return out, nil
}
