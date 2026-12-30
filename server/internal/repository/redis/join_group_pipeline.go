package redis

import (
	"bytes"
	"context"
	"strconv"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	goredis "github.com/redis/go-redis/v9"
)

// joinGroupPublicCommGrowthScript ajoute convID au SET user:public_comms:{uid} (KEYS[1]) et,
// uniquement si l'adhésion est nouvelle (SADD > 0), incrémente community:reco:growth:{date} (KEYS[2])
// avec EXPIRE ... NX (repli EXPIRE si Redis < 7).
// Réservé au mode Standalone/Sentinel (jamais appelé en mode Redis Cluster).
const joinGroupPublicCommGrowthScript = `
local added = redis.call('SADD', KEYS[1], ARGV[1])
if added > 0 then
	redis.call('HINCRBY', KEYS[2], ARGV[1], 1)
	local ttl = tonumber(ARGV[2])
	if ttl and ttl > 0 then
		local ok = pcall(redis.call, 'EXPIRE', KEYS[2], ttl, 'NX')
		if not ok then
			redis.call('EXPIRE', KEYS[2], ttl)
		end
	end
end
return added
`

var joinGroupPublicCommGrowthCompiled = goredis.NewScript(joinGroupPublicCommGrowthScript)

// JoinGroupCorePipelineOpts décrit l'ensemble des écritures CoreClient (+ ObjectClient si même client)
// regroupées en 1 RTT lors d'un JoinGroup.
type JoinGroupCorePipelineOpts struct {
	ConversationID      int64
	UserID              int64
	MemberLiteRaw       []byte // Optionnel : payload MsgPack déjà encodé (prioritaire sur MemberLiteData)
	MemberLiteData      any    // Optionnel : struct encodée via MsgPack si MemberLiteRaw est vide
	AddParticipant      bool   // true -> SAdd sur ConvParticipants, false -> SRem
	LastMessageID       int64  // Score pour UserInbox ZAddWithCap
	MaxInboxSize        int    // Plafond ZSET UserInbox (défaut 100)
	NowMs               int64  // Timestamp UnixMilli pour InboxActivity & EnqueueDB (si <= 0, calculé)
	RecordPublicComm    bool   // true pour Communauté Publique + MemberRoleNormal
	GrowthDateBucket    string // Bucket UTC YYYY-MM-DD pour CommunityRecoGrowth
	GrowthTTL           time.Duration
	FetchSpeedCommunity bool         // true pour Communauté Publique + rôle actif (>= 0)
	Enqueue             *EnqueueItem // Write-Behind EnqueueDB dans le même RTT
	ObjectMemberData    any          // Optionnel : SET Members(convID, userID) si même client Redis
	ObjectConvData      any          // Optionnel : SET Conversations(convID) si même client Redis
}

// JoinGroupCorePipelineResult retourne les résultats détaillés par opération de ExecJoinGroupCorePipeline.
type JoinGroupCorePipelineResult struct {
	NowMs             int64
	SpeedCommRaw      string
	SpeedCommFound    bool
	WroteObjectMember bool
	WroteObjectConv   bool
	PublicCommAdded   bool
	GrowthRecorded    bool
	EnqueueErr        error
	SpeedCacheErr     error
	InboxErr          error
	PublicCommErr     error
	GrowthErr         error
	InboxActivityErr  error
	ObjectMemberErr   error
	ObjectConvErr     error
}

// ExecJoinGroupCorePipeline regroupe en 1 RTT CoreClient (Cluster-safe) toutes les écritures L1 + Write-Behind
// d'une adhésion à un groupe ou une communauté :
//   - UserInbox ZAddWithCap (EVALSHA)
//   - ConvMembers SET (MsgPack) + ConvParticipants SAdd/SRem
//   - InboxActivity SET
//   - EnqueueDB (RPUSH + HINCRBY + HSETNX)
//   - UserPublicComms SAdd + CommunityRecoGrowth HIncrBy/ExpireNX (atomique en 1 RTT en Standalone/Sentinel,
//     avec repli Cluster-safe / FakeRedisServer automatique)
//   - SpeedCommunity GET optionnel (pour éviter tout RTT si la communauté n'est pas en L1)
//   - Object Cache Members & Conversations si ObjectClient partage la même instance Redis que CoreClient.
func ExecJoinGroupCorePipeline(ctx context.Context, opts JoinGroupCorePipelineOpts) (JoinGroupCorePipelineResult, error) {
	var res JoinGroupCorePipelineResult
	if ConvMembers == nil || ConvParticipants == nil || UserInbox == nil || InboxActivity == nil {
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

	maxInboxSize := opts.MaxInboxSize
	if maxInboxSize <= 0 {
		maxInboxSize = 100
	}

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

	client := ConvMembers.client

	var objMemberBuf *bytes.Buffer
	writeObjMemberInPipe := opts.ObjectMemberData != nil && Members != nil && Members.IsReady() && Members.client == client
	if writeObjMemberInPipe {
		var err error
		objMemberBuf, err = marshalMsgPackToBuf(opts.ObjectMemberData)
		if err != nil {
			return res, err
		}
		defer releaseMsgPackBuf(objMemberBuf)
	}

	var objConvBuf *bytes.Buffer
	writeObjConvInPipe := opts.ObjectConvData != nil && Conversations != nil && Conversations.IsReady() && Conversations.client == client
	if writeObjConvInPipe {
		var err error
		objConvBuf, err = marshalMsgPackToBuf(opts.ObjectConvData)
		if err != nil {
			return res, err
		}
		defer releaseMsgPackBuf(objConvBuf)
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

	inboxKey := UserInbox.KeyInt64(opts.UserID)
	inboxScore := float64(opts.LastMessageID)
	inboxTTLSec := int64(UserInbox.DefaultTTL.Seconds())

	canPublicComm := opts.RecordPublicComm && opts.UserID > 0 && opts.ConversationID > 0 &&
		UserPublicComms != nil && UserPublicComms.IsReady() &&
		CommunityRecoGrowth != nil && CommunityRecoGrowth.IsReady()

	var (
		convIDStr            string
		pubCommKey           string
		growthKey            string
		growthTTL            time.Duration
		growthTTLSec         int64
		usePublicCommLuaPipe bool
	)
	if canPublicComm {
		convIDStr = strconv.FormatInt(opts.ConversationID, 10)
		growthTTL = opts.GrowthTTL
		if growthTTL <= 0 {
			growthTTL = CommunityRecoGrowth.DefaultTTL
		}
		growthTTLSec = int64(growthTTL / time.Second)
		if growthTTL > 0 && growthTTLSec <= 0 {
			growthTTLSec = 1
		}
		if opts.GrowthDateBucket != "" && !redisgo.IsClusterClient(client) &&
			UserPublicComms.client == client && CommunityRecoGrowth.client == client {
			pubCommKey = UserPublicComms.KeyInt64(opts.UserID)
			growthKey = CommunityRecoGrowth.Key(opts.GrowthDateBucket)
			usePublicCommLuaPipe = true
		}
	}

	pipe := client.Pipeline()

	var (
		inboxZAddCmd        *goredis.Cmd
		convMemberCmd       *goredis.StatusCmd
		partCmd             *goredis.IntCmd
		inboxActCmd         *goredis.StatusCmd
		speedCommCmd        *goredis.StringCmd
		pubCommGrowthLuaCmd *goredis.Cmd
		pubCommSAddCmd      *goredis.IntCmd
		rpushCmd            *goredis.IntCmd
		hincrCmd            *goredis.IntCmd
		hsetnxCmd           *goredis.BoolCmd
		objMemberCmd        *goredis.StatusCmd
		objConvCmd          *goredis.StatusCmd
	)

	inboxZAddCmd = pipe.EvalSha(ctx, zaddCapCompiled.Hash(), []string{inboxKey}, inboxScore, opts.ConversationID, maxInboxSize, inboxTTLSec)

	if len(memberBytes) > 0 {
		convMemberCmd = pipe.Set(ctx, ConvMembers.KeyCompositeInt64(opts.ConversationID, opts.UserID), memberBytes, ConvMembers.DefaultTTL)
	}
	if opts.AddParticipant {
		partCmd = pipe.SAdd(ctx, ConvParticipants.KeyInt64(opts.ConversationID), opts.UserID)
	} else {
		partCmd = pipe.SRem(ctx, ConvParticipants.KeyInt64(opts.ConversationID), opts.UserID)
	}

	inboxActCmd = pipe.Set(ctx, InboxActivity.KeyInt64(opts.UserID), nowMs, InboxActivity.DefaultTTL)

	if opts.FetchSpeedCommunity && SpeedCommunity != nil && SpeedCommunity.IsReady() {
		speedCommCmd = pipe.Get(ctx, SpeedCommunity.KeyInt64(opts.ConversationID))
	}

	if canPublicComm {
		if usePublicCommLuaPipe {
			pubCommGrowthLuaCmd = pipe.EvalSha(ctx, joinGroupPublicCommGrowthCompiled.Hash(), []string{pubCommKey, growthKey}, convIDStr, growthTTLSec)
		} else {
			pubCommSAddCmd = pipe.SAdd(ctx, UserPublicComms.KeyInt64(opts.UserID), opts.ConversationID)
		}
	}

	if opts.Enqueue != nil {
		rpushCmd = pipe.RPush(ctx, queueKey, encoded)
		hincrCmd = pipe.HIncrBy(ctx, statsKey, "count", 1)
		hsetnxCmd = pipe.HSetNX(ctx, statsKey, "ts", nowMs)
	}

	if writeObjMemberInPipe {
		objMemberCmd = pipe.Set(ctx, Members.KeyCompositeInt64(opts.ConversationID, opts.UserID), objMemberBuf.Bytes(), Members.DefaultTTL)
	}
	if writeObjConvInPipe {
		objConvCmd = pipe.Set(ctx, Conversations.KeyInt64(opts.ConversationID), objConvBuf.Bytes(), Conversations.DefaultTTL)
	}

	_, _ = pipe.Exec(ctx)

	// 1. UserInbox ZAddWithCap (gestion NOSCRIPT sans jamais rejouer le pipeline complet ni EnqueueDB)
	if zErr := inboxZAddCmd.Err(); zErr != nil {
		if isNoScriptErr(zErr) {
			if errRun := zaddCapCompiled.Run(ctx, client, []string{inboxKey}, inboxScore, opts.ConversationID, maxInboxSize, inboxTTLSec).Err(); errRun != nil {
				res.InboxErr = errRun
			}
		} else {
			res.InboxErr = zErr
		}
	}

	// 2. ConvMembers + ConvParticipants
	if convMemberCmd != nil && convMemberCmd.Err() != nil {
		res.SpeedCacheErr = convMemberCmd.Err()
	}
	if partCmd != nil && partCmd.Err() != nil && res.SpeedCacheErr == nil {
		res.SpeedCacheErr = partCmd.Err()
	}

	// 3. InboxActivity
	if inboxActCmd != nil && inboxActCmd.Err() != nil {
		res.InboxActivityErr = inboxActCmd.Err()
	}

	// 4. SpeedCommunity (optionnel)
	if speedCommCmd != nil {
		val, sErr := speedCommCmd.Result()
		if sErr == nil {
			res.SpeedCommRaw = val
			res.SpeedCommFound = true
		}
	}

	// 5. EnqueueDB
	if rpushCmd != nil {
		if err := rpushCmd.Err(); err != nil {
			res.EnqueueErr = numan_error.NewInternal(err)
		} else if err := hincrCmd.Err(); err != nil {
			res.EnqueueErr = numan_error.NewInternal(err)
		} else if err := hsetnxCmd.Err(); err != nil {
			res.EnqueueErr = numan_error.NewInternal(err)
		}
	}

	// 6. Object Cache (si même client Redis)
	if objMemberCmd != nil {
		res.WroteObjectMember = true
		if objMemberCmd.Err() != nil {
			res.ObjectMemberErr = objMemberCmd.Err()
		}
	}
	if objConvCmd != nil {
		res.WroteObjectConv = true
		if objConvCmd.Err() != nil {
			res.ObjectConvErr = objConvCmd.Err()
		}
	}

	// 7. UserPublicComms + CommunityRecoGrowth (avec fallback propre sur NOSCRIPT / goredis.Nil / Cluster)
	if pubCommGrowthLuaCmd != nil {
		luaErr := pubCommGrowthLuaCmd.Err()
		if luaErr == nil {
			added, convErr := pubCommGrowthLuaCmd.Int64()
			if convErr == nil {
				res.PublicCommAdded = added > 0
				res.GrowthRecorded = added > 0
			} else {
				execJoinGroupPublicCommGrowthFallback(ctx, opts.UserID, opts.ConversationID, opts.GrowthDateBucket, convIDStr, growthTTL, &res)
			}
		} else if isNoScriptErr(luaErr) {
			added, runErr := joinGroupPublicCommGrowthCompiled.Run(ctx, client, []string{pubCommKey, growthKey}, convIDStr, growthTTLSec).Int64()
			if runErr == nil {
				res.PublicCommAdded = added > 0
				res.GrowthRecorded = added > 0
			} else if numan_error.Is(runErr, goredis.Nil) {
				// FakeRedisServer retourne Nil pour les scripts Lua non reconnus : repli Cluster-safe propre.
				execJoinGroupPublicCommGrowthFallback(ctx, opts.UserID, opts.ConversationID, opts.GrowthDateBucket, convIDStr, growthTTL, &res)
			} else {
				execJoinGroupPublicCommGrowthFallback(ctx, opts.UserID, opts.ConversationID, opts.GrowthDateBucket, convIDStr, growthTTL, &res)
			}
		} else if numan_error.Is(luaErr, goredis.Nil) {
			// FakeRedisServer retourne Nil lorsque le script est déjà chargé mais non émulé.
			execJoinGroupPublicCommGrowthFallback(ctx, opts.UserID, opts.ConversationID, opts.GrowthDateBucket, convIDStr, growthTTL, &res)
		} else {
			res.PublicCommErr = luaErr
		}
	} else if pubCommSAddCmd != nil {
		added, addErr := pubCommSAddCmd.Result()
		if addErr != nil {
			res.PublicCommErr = addErr
		} else if added > 0 {
			res.PublicCommAdded = true
			if opts.GrowthDateBucket != "" {
				if _, gErr := CommunityRecoGrowth.HIncrByWithExpireNX(ctx, opts.GrowthDateBucket, convIDStr, 1, growthTTL); gErr != nil {
					res.GrowthErr = gErr
				} else {
					res.GrowthRecorded = true
				}
			}
		}
	}

	return res, nil
}

func execJoinGroupPublicCommGrowthFallback(
	ctx context.Context,
	userID int64,
	convID int64,
	dateBucket string,
	convIDStr string,
	growthTTL time.Duration,
	res *JoinGroupCorePipelineResult,
) {
	added, addErr := UserPublicComms.SAddCount(ctx, userID, convID)
	if addErr != nil {
		res.PublicCommErr = addErr
		return
	}
	if added > 0 {
		res.PublicCommAdded = true
		if dateBucket != "" {
			if _, gErr := CommunityRecoGrowth.HIncrByWithExpireNX(ctx, dateBucket, convIDStr, 1, growthTTL); gErr != nil {
				res.GrowthErr = gErr
			} else {
				res.GrowthRecorded = true
			}
		}
	}
}
