package redis

import (
	"bytes"
	"context"
	"strconv"
	"time"
	"unsafe"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	json "github.com/goccy/go-json"
	goredis "github.com/redis/go-redis/v9"
)

// AddMemberCommitEntry représente les payloads d'un membre ajouté directement à une conversation.
type AddMemberCommitEntry struct {
	MemberID      int64
	UserID        int64
	MemberPayload any
	MemberLite    any
}

// AddMembersCommitParams regroupe les paramètres du commit synchrone L1 + Write-Behind
// d'un lot d'ajouts directs de membres dans une conversation.
type AddMembersCommitParams struct {
	ConversationID      int64
	CallerID            int64
	NowMs               int64
	TouchCallerActivity bool
	IsPublicCommunity   bool
	GrowthDateBucket    string
	GrowthTTL           time.Duration
	Entries             []AddMemberCommitEntry
}

// AddMembersCommitResult détaille les erreurs granulaires par opération ainsi que
// la lecture optionnelle SpeedCommunity effectuée dans le même aller-retour réseau.
type AddMembersCommitResult struct {
	ObjectCacheErr      error
	SpeedCacheErr       error
	EnqueueErr          error
	PublicCommIndexErr  error
	GrowthErr           error
	ActivityErr         error
	SpeedCommunityRaw   string
	SpeedCommunityFound bool
	SpeedCommunityErr   error
}

var addPublicCommAndGrowthScript = goredis.NewScript(`
local convID = ARGV[1]
local ttl = tonumber(ARGV[2])
local userPrefix = ARGV[3]
local growthKey = KEYS[1]
local totalAdded = 0
for i = 4, #ARGV do
	local added = redis.call('SADD', userPrefix .. ':' .. ARGV[i], convID)
	if added > 0 then
		totalAdded = totalAdded + added
	end
end
if totalAdded > 0 then
	redis.call('HINCRBY', growthKey, convID, totalAdded)
	if ttl and ttl > 0 then
		if redis.call('TTL', growthKey) == -1 then
			redis.call('EXPIRE', growthKey, ttl)
		end
	end
end
return totalAdded
`)

// ExecAddMembersCommitPipeline exécute en un seul pipeline CoreClient (1 RTT en topologie mono-tier,
// ou 1 RTT ObjectClient + 1 RTT CoreClient en topologie dédiée) toutes les écritures synchrones
// d'un ajout direct de membres :
//   - Object Cache : Members SET (MsgPack)
//   - Speed Cache  : ConvParticipants SADD + ConvMembers SET (MsgPack)
//   - Write-Behind : RPUSH + HINCRBY + HSETNX sur le shard unique de la conversation
//   - Communauté publique (si actif) : GET SpeedCommunity + Lua atomique UserPublicComms SADD & CommunityRecoGrowth HINCRBY/EXPIRE NX
//   - Activité Inbox (si demandé)    : InboxActivity SET pour l'appelant
//
// Compatible Standalone, Sentinel, Redis Cluster et FakeRedisServer (repli transparent sur goredis.Nil).
func ExecAddMembersCommitPipeline(ctx context.Context, params AddMembersCommitParams) AddMembersCommitResult {
	var res AddMembersCommitResult
	n := len(params.Entries)
	if n == 0 {
		if params.TouchCallerActivity {
			if InboxActivity == nil || !InboxActivity.IsReady() {
				res.ActivityErr = ErrNotInitialized
			} else {
				res.ActivityErr = InboxActivity.client.Set(ctx, InboxActivity.KeyInt64(params.CallerID), params.NowMs, InboxActivity.DefaultTTL).Err()
			}
		}
		return res
	}

	coreClient := redisgo.CoreClient()
	if coreClient == nil {
		res.EnqueueErr = numan_error.NewInternal(numan_error.New("redis core client not initialized"))
		res.SpeedCacheErr = ErrNotInitialized
		if params.TouchCallerActivity {
			res.ActivityErr = ErrNotInitialized
		}
		if Members != nil && Members.IsReady() {
			res.ObjectCacheErr = writeMembersObjectCacheOnly(ctx, params.ConversationID, params.Entries)
		} else {
			res.ObjectCacheErr = ErrNotInitialized
		}
		return res
	}

	// ── 1. SÉRIALISATION MSGPACK (OBJECT CACHE & SPEED CACHE) ───────────────
	var objBufSingle *bytes.Buffer
	var objBufs []*bytes.Buffer
	canWriteObj := Members != nil && Members.IsReady()
	if !canWriteObj {
		res.ObjectCacheErr = ErrNotInitialized
	} else if n == 1 {
		b, err := marshalMsgPackToBuf(params.Entries[0].MemberPayload)
		if err != nil {
			res.ObjectCacheErr = err
			canWriteObj = false
		} else {
			objBufSingle = b
			defer releaseMsgPackBuf(objBufSingle)
		}
	} else {
		objBufs = make([]*bytes.Buffer, n)
		defer func() {
			for _, b := range objBufs {
				releaseMsgPackBuf(b)
			}
		}()
		for i := range params.Entries {
			b, err := marshalMsgPackToBuf(params.Entries[i].MemberPayload)
			if err != nil {
				res.ObjectCacheErr = err
				canWriteObj = false
				break
			}
			objBufs[i] = b
		}
	}

	var liteBufSingle *bytes.Buffer
	var liteBufs []*bytes.Buffer
	canWriteSpeed := ConvParticipants != nil && ConvParticipants.IsReady() && ConvMembers != nil && ConvMembers.IsReady()
	if !canWriteSpeed {
		res.SpeedCacheErr = ErrNotInitialized
	} else if n == 1 {
		b, err := marshalMsgPackToBuf(params.Entries[0].MemberLite)
		if err != nil {
			res.SpeedCacheErr = err
			canWriteSpeed = false
		} else {
			liteBufSingle = b
			defer releaseMsgPackBuf(liteBufSingle)
		}
	} else {
		liteBufs = make([]*bytes.Buffer, n)
		defer func() {
			for _, b := range liteBufs {
				releaseMsgPackBuf(b)
			}
		}()
		for i := range params.Entries {
			b, err := marshalMsgPackToBuf(params.Entries[i].MemberLite)
			if err != nil {
				res.SpeedCacheErr = err
				canWriteSpeed = false
				break
			}
			liteBufs[i] = b
		}
	}

	// ── 2. SÉRIALISATION WRITE-BEHIND (SHARD UNIQUE PAR CONVERSATION) ───────
	nowQueueMs := params.NowMs
	if nowQueueMs <= 0 {
		nowQueueMs = domain.NowMillis()
	}
	shardID := int(getShardID(params.ConversationID))
	queueKey := QueueShardKey(shardID)
	statsKey := StatsShardKey(shardID)

	var singleAsyncBuf *asyncEventEncoder
	var batchAsyncBuf *bytes.Buffer
	var singleEventArgs [1]any
	var rpushArgs []any
	canEnqueue := true

	if n == 1 {
		event := AsyncEvent{
			ID:        params.Entries[0].MemberID,
			Type:      EntityMembers,
			Action:    ActionCreate,
			Payload:   params.Entries[0].MemberPayload,
			Targets:   TargetAll,
			Timestamp: nowQueueMs,
		}
		ae, encoded, errMarshal := marshalAsyncEvent(event)
		if errMarshal != nil {
			res.EnqueueErr = numan_error.NewInternal(errMarshal)
			canEnqueue = false
		} else {
			singleAsyncBuf = ae
			defer asyncEventBufPool.Put(singleAsyncBuf)
			singleEventArgs[0] = encoded
			rpushArgs = singleEventArgs[:]
		}
	} else {
		batchAsyncBuf = asyncBatchBufPool.Get().(*bytes.Buffer)
		batchAsyncBuf.Reset()
		defer func() {
			if batchAsyncBuf.Cap() <= 1<<20 {
				asyncBatchBufPool.Put(batchAsyncBuf)
			}
		}()
		enc := json.NewEncoder(batchAsyncBuf)
		type span struct{ start, end int }
		spans := make([]span, 0, n)
		event := AsyncEvent{
			Type:      EntityMembers,
			Action:    ActionCreate,
			Targets:   TargetAll,
			Timestamp: nowQueueMs,
		}
		for i := range params.Entries {
			event.ID = params.Entries[i].MemberID
			event.Payload = params.Entries[i].MemberPayload
			start := batchAsyncBuf.Len()
			if err := enc.Encode(&event); err != nil {
				res.EnqueueErr = numan_error.NewInternal(err)
				canEnqueue = false
				break
			}
			end := batchAsyncBuf.Len()
			if end > start && batchAsyncBuf.Bytes()[end-1] == '\n' {
				end--
			}
			spans = append(spans, span{start: start, end: end})
		}
		if canEnqueue {
			rawSlab := batchAsyncBuf.Bytes()
			slabStr := unsafe.String(unsafe.SliceData(rawSlab), len(rawSlab))
			rpushArgs = make([]any, len(spans))
			for i, sp := range spans {
				rpushArgs[i] = slabStr[sp.start:sp.end]
			}
		}
	}

	// ── 3. DÉTECTION TOPOLOGIE CLIENTS ──────────────────────────────────────
	isCluster := redisgo.IsClusterClient(coreClient)
	sameObjClient := canWriteObj && Members.client == coreClient
	samePartClient := canWriteSpeed && ConvParticipants.client == coreClient
	sameLiteClient := canWriteSpeed && ConvMembers.client == coreClient

	canWriteActivity := params.TouchCallerActivity && InboxActivity != nil && InboxActivity.IsReady()
	if params.TouchCallerActivity && !canWriteActivity {
		res.ActivityErr = ErrNotInitialized
	}
	sameActivityClient := canWriteActivity && InboxActivity.client == coreClient

	canReadSpeedComm := params.IsPublicCommunity && SpeedCommunity != nil && SpeedCommunity.IsReady()
	sameSpeedCommClient := canReadSpeedComm && SpeedCommunity.client == coreClient

	canPublicComm := params.IsPublicCommunity &&
		params.ConversationID > 0 &&
		params.GrowthDateBucket != "" &&
		UserPublicComms != nil && UserPublicComms.IsReady() &&
		CommunityRecoGrowth != nil && CommunityRecoGrowth.IsReady()
	usePublicCommLua := canPublicComm && !isCluster &&
		UserPublicComms.client == coreClient &&
		CommunityRecoGrowth.client == coreClient
	samePublicCommCluster := canPublicComm && !usePublicCommLua && UserPublicComms.client == coreClient

	// Préparation des userIDs pour SADD ConvParticipants (stack array pour n==1).
	var singleUIDArg [1]any
	var uidArgs []any
	if canWriteSpeed {
		if n == 1 {
			singleUIDArg[0] = params.Entries[0].UserID
			uidArgs = singleUIDArg[:]
		} else {
			uidArgs = make([]any, n)
			for i := range params.Entries {
				uidArgs[i] = params.Entries[i].UserID
			}
		}
	}

	// Préparation des arguments Lua pour communauté publique (stack array pour n==1).
	var growthKey string
	var convIDStr string
	var growthTTL time.Duration
	var growthTTLSec int64
	var singleLuaArgs [4]any
	var luaArgs []any
	if canPublicComm {
		convIDStr = strconv.FormatInt(params.ConversationID, 10)
		growthTTL = params.GrowthTTL
		if growthTTL <= 0 {
			growthTTL = CommunityRecoGrowth.DefaultTTL
		}
		if growthTTL <= 0 {
			growthTTL = 8 * 24 * time.Hour
		}
		growthTTLSec = int64(growthTTL / time.Second)
		if growthTTL > 0 && growthTTLSec <= 0 {
			growthTTLSec = 1
		}
		growthKey = CommunityRecoGrowth.Key(params.GrowthDateBucket)
		if usePublicCommLua {
			if n == 1 {
				singleLuaArgs[0] = convIDStr
				singleLuaArgs[1] = growthTTLSec
				singleLuaArgs[2] = UserPublicComms.Prefix
				singleLuaArgs[3] = params.Entries[0].UserID
				luaArgs = singleLuaArgs[:]
			} else {
				luaArgs = make([]any, 3+n)
				luaArgs[0] = convIDStr
				luaArgs[1] = growthTTLSec
				luaArgs[2] = UserPublicComms.Prefix
				for i := range params.Entries {
					luaArgs[3+i] = params.Entries[i].UserID
				}
			}
		}
	}

	// En mode multi-tier dédié (ObjectClient != CoreClient), exécuter les écritures ObjectClient.
	if canWriteObj && !sameObjClient {
		if n == 1 {
			res.ObjectCacheErr = Members.client.Set(ctx, Members.KeyCompositeInt64(params.ConversationID, params.Entries[0].UserID), objBufSingle.Bytes(), Members.DefaultTTL).Err()
		} else {
			objPipe := Members.client.Pipeline()
			for i := range params.Entries {
				objPipe.Set(ctx, Members.KeyCompositeInt64(params.ConversationID, params.Entries[i].UserID), objBufs[i].Bytes(), Members.DefaultTTL)
			}
			_, res.ObjectCacheErr = objPipe.Exec(ctx)
		}
	}
	if canWriteSpeed && (!samePartClient || !sameLiteClient) {
		if !samePartClient {
			if err := ConvParticipants.client.SAdd(ctx, ConvParticipants.KeyInt64(params.ConversationID), uidArgs...).Err(); err != nil && res.SpeedCacheErr == nil {
				res.SpeedCacheErr = err
			}
		}
		if !sameLiteClient {
			if n == 1 {
				if err := ConvMembers.client.Set(ctx, ConvMembers.KeyCompositeInt64(params.ConversationID, params.Entries[0].UserID), liteBufSingle.Bytes(), ConvMembers.DefaultTTL).Err(); err != nil && res.SpeedCacheErr == nil {
					res.SpeedCacheErr = err
				}
			} else {
				spPipe := ConvMembers.client.Pipeline()
				for i := range params.Entries {
					spPipe.Set(ctx, ConvMembers.KeyCompositeInt64(params.ConversationID, params.Entries[i].UserID), liteBufs[i].Bytes(), ConvMembers.DefaultTTL)
				}
				if _, err := spPipe.Exec(ctx); err != nil && res.SpeedCacheErr == nil {
					res.SpeedCacheErr = err
				}
			}
		}
	}

	// ── 4. PIPELINE CORECLIENT UNIQUE (1 RTT) ───────────────────────────────
	pipe := coreClient.Pipeline()

	var objCmdSingle *goredis.StatusCmd
	var objCmds []*goredis.StatusCmd
	if sameObjClient {
		if n == 1 {
			objCmdSingle = pipe.Set(ctx, Members.KeyCompositeInt64(params.ConversationID, params.Entries[0].UserID), objBufSingle.Bytes(), Members.DefaultTTL)
		} else {
			objCmds = make([]*goredis.StatusCmd, n)
			for i := range params.Entries {
				objCmds[i] = pipe.Set(ctx, Members.KeyCompositeInt64(params.ConversationID, params.Entries[i].UserID), objBufs[i].Bytes(), Members.DefaultTTL)
			}
		}
	}

	var saddPartCmd *goredis.IntCmd
	if samePartClient {
		saddPartCmd = pipe.SAdd(ctx, ConvParticipants.KeyInt64(params.ConversationID), uidArgs...)
	}

	var liteCmdSingle *goredis.StatusCmd
	var liteCmds []*goredis.StatusCmd
	if sameLiteClient {
		if n == 1 {
			liteCmdSingle = pipe.Set(ctx, ConvMembers.KeyCompositeInt64(params.ConversationID, params.Entries[0].UserID), liteBufSingle.Bytes(), ConvMembers.DefaultTTL)
		} else {
			liteCmds = make([]*goredis.StatusCmd, n)
			for i := range params.Entries {
				liteCmds[i] = pipe.Set(ctx, ConvMembers.KeyCompositeInt64(params.ConversationID, params.Entries[i].UserID), liteBufs[i].Bytes(), ConvMembers.DefaultTTL)
			}
		}
	}

	var rpushCmd, hincrCmd *goredis.IntCmd
	var hsetnxCmd *goredis.BoolCmd
	if canEnqueue {
		rpushCmd = pipe.RPush(ctx, queueKey, rpushArgs...)
		hincrCmd = pipe.HIncrBy(ctx, statsKey, "count", int64(n))
		hsetnxCmd = pipe.HSetNX(ctx, statsKey, "ts", nowQueueMs)
	}

	var speedCommCmd *goredis.StringCmd
	if sameSpeedCommClient {
		speedCommCmd = pipe.Get(ctx, SpeedCommunity.KeyInt64(params.ConversationID))
	}

	var pubCommLuaCmd *goredis.Cmd
	var pubCommClusterCmds []*goredis.IntCmd
	if usePublicCommLua {
		pubCommLuaCmd = pipe.EvalSha(ctx, addPublicCommAndGrowthScript.Hash(), []string{growthKey}, luaArgs...)
	} else if samePublicCommCluster {
		pubCommClusterCmds = make([]*goredis.IntCmd, n)
		for i := range params.Entries {
			pubCommClusterCmds[i] = pipe.SAdd(ctx, UserPublicComms.KeyInt64(params.Entries[i].UserID), params.ConversationID)
		}
	}

	var actCmd *goredis.StatusCmd
	if sameActivityClient {
		actCmd = pipe.Set(ctx, InboxActivity.KeyInt64(params.CallerID), params.NowMs, InboxActivity.DefaultTTL)
	}

	_, _ = pipe.Exec(ctx)

	// ── 5. EXTRACTION DES RÉSULTATS & REPLIS PROPRES ────────────────────────
	if objCmdSingle != nil {
		res.ObjectCacheErr = objCmdSingle.Err()
	} else if len(objCmds) > 0 {
		for _, cmd := range objCmds {
			if err := cmd.Err(); err != nil {
				res.ObjectCacheErr = err
				break
			}
		}
	}

	if saddPartCmd != nil {
		if err := saddPartCmd.Err(); err != nil && res.SpeedCacheErr == nil {
			res.SpeedCacheErr = err
		}
	}
	if liteCmdSingle != nil {
		if err := liteCmdSingle.Err(); err != nil && res.SpeedCacheErr == nil {
			res.SpeedCacheErr = err
		}
	} else if len(liteCmds) > 0 {
		for _, cmd := range liteCmds {
			if err := cmd.Err(); err != nil && res.SpeedCacheErr == nil {
				res.SpeedCacheErr = err
				break
			}
		}
	}

	if canEnqueue {
		if err := rpushCmd.Err(); err != nil {
			res.EnqueueErr = numan_error.NewInternal(err)
		} else if err := hincrCmd.Err(); err != nil {
			res.EnqueueErr = numan_error.NewInternal(err)
		} else if err := hsetnxCmd.Err(); err != nil {
			res.EnqueueErr = numan_error.NewInternal(err)
		}
	}

	if speedCommCmd != nil {
		val, err := speedCommCmd.Result()
		if err == nil {
			res.SpeedCommunityRaw = val
			res.SpeedCommunityFound = true
		} else if !numan_error.Is(err, goredis.Nil) {
			res.SpeedCommunityErr = err
		}
	} else if canReadSpeedComm && !sameSpeedCommClient {
		val, err := SpeedCommunity.client.Get(ctx, SpeedCommunity.KeyInt64(params.ConversationID)).Result()
		if err == nil {
			res.SpeedCommunityRaw = val
			res.SpeedCommunityFound = true
		} else if !numan_error.Is(err, goredis.Nil) {
			res.SpeedCommunityErr = err
		}
	}

	if pubCommLuaCmd != nil {
		errLua := pubCommLuaCmd.Err()
		if errLua != nil {
			if isNoScriptErr(errLua) {
				errLua = addPublicCommAndGrowthScript.Run(ctx, coreClient, []string{growthKey}, luaArgs...).Err()
			}
			if errLua != nil {
				// FakeRedisServer renvoie goredis.Nil sur EVAL/EVALSHA : repli propre sur le pipeline Go.
				if numan_error.Is(errLua, goredis.Nil) {
					res.PublicCommIndexErr, res.GrowthErr = execPublicCommAndGrowthFallback(ctx, params.ConversationID, convIDStr, params.GrowthDateBucket, growthTTL, params.Entries)
				} else {
					res.PublicCommIndexErr = errLua
				}
			}
		}
	} else if len(pubCommClusterCmds) > 0 {
		var totalAdded int64
		for _, cmd := range pubCommClusterCmds {
			added, err := cmd.Result()
			if err != nil {
				if res.PublicCommIndexErr == nil {
					res.PublicCommIndexErr = err
				}
				continue
			}
			totalAdded += added
		}
		if totalAdded > 0 {
			if _, errGrowth := CommunityRecoGrowth.HIncrByWithExpireNX(ctx, params.GrowthDateBucket, convIDStr, totalAdded, growthTTL); errGrowth != nil {
				res.GrowthErr = errGrowth
			}
		}
	} else if canPublicComm {
		res.PublicCommIndexErr, res.GrowthErr = execPublicCommAndGrowthFallback(ctx, params.ConversationID, convIDStr, params.GrowthDateBucket, growthTTL, params.Entries)
	}

	if actCmd != nil {
		res.ActivityErr = actCmd.Err()
	} else if canWriteActivity && !sameActivityClient {
		res.ActivityErr = InboxActivity.client.Set(ctx, InboxActivity.KeyInt64(params.CallerID), params.NowMs, InboxActivity.DefaultTTL).Err()
	}

	return res
}

func writeMembersObjectCacheOnly(ctx context.Context, convID int64, entries []AddMemberCommitEntry) error {
	if len(entries) == 1 {
		return Members.SetObjectCompositeInt64(ctx, convID, entries[0].UserID, entries[0].MemberPayload)
	}
	writes := make([]MemberSpeedCacheWrite, len(entries))
	for i := range entries {
		writes[i] = MemberSpeedCacheWrite{
			ConversationID: convID,
			UserID:         entries[i].UserID,
			Data:           entries[i].MemberPayload,
		}
	}
	return ExecSetConversationAndMembersObjectPipeline(ctx, 0, nil, writes)
}

func execPublicCommAndGrowthFallback(
	ctx context.Context,
	convID int64,
	convIDStr string,
	dateBucket string,
	growthTTL time.Duration,
	entries []AddMemberCommitEntry,
) (indexErr error, growthErr error) {
	var totalAdded int64
	if len(entries) == 1 {
		added, err := UserPublicComms.SAddCount(ctx, entries[0].UserID, convID)
		if err != nil {
			indexErr = err
		} else {
			totalAdded = added
		}
	} else {
		pipe := UserPublicComms.client.Pipeline()
		cmds := make([]*goredis.IntCmd, len(entries))
		for i := range entries {
			cmds[i] = pipe.SAdd(ctx, UserPublicComms.KeyInt64(entries[i].UserID), convID)
		}
		_, _ = pipe.Exec(ctx)
		for _, cmd := range cmds {
			added, err := cmd.Result()
			if err != nil {
				if indexErr == nil {
					indexErr = err
				}
				continue
			}
			totalAdded += added
		}
	}
	if totalAdded > 0 {
		if _, err := CommunityRecoGrowth.HIncrByWithExpireNX(ctx, dateBucket, convIDStr, totalAdded, growthTTL); err != nil {
			growthErr = err
		}
	}
	return indexErr, growthErr
}
