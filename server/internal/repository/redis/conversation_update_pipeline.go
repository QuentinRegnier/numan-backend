package redis

import (
	"bytes"
	"context"
	"strconv"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	goredis "github.com/redis/go-redis/v9"
)

// UserPublishItem représente un événement sérialisé à publier sur un canal ChannelUser.
type UserPublishItem struct {
	UserID  int64
	Message []byte
}

// BatchSetMemberAndConversation écrit en 1 RTT (Pipeline) le membre (Members) et/ou la conversation
// (Conversations) dans le cache L1 Redis lorsque les deux collections partagent le même client.
func BatchSetMemberAndConversation(
	ctx context.Context,
	member any,
	convID, userID int64,
	setMember bool,
	conv any,
	setConv bool,
) (memberErr error, convErr error) {
	if !setMember && !setConv {
		return nil, nil
	}

	var memberBuf, convBuf *bytes.Buffer
	if setMember {
		if err := Members.checkReady(); err != nil {
			memberErr = err
			setMember = false
		} else {
			buf, err := marshalMsgPackToBuf(member)
			if err != nil {
				memberErr = err
				setMember = false
			} else {
				memberBuf = buf
				defer releaseMsgPackBuf(memberBuf)
			}
		}
	}

	if setConv {
		if err := Conversations.checkReady(); err != nil {
			convErr = err
			setConv = false
		} else {
			buf, err := marshalMsgPackToBuf(conv)
			if err != nil {
				convErr = err
				setConv = false
			} else {
				convBuf = buf
				defer releaseMsgPackBuf(convBuf)
			}
		}
	}

	if !setMember && !setConv {
		return memberErr, convErr
	}

	if setMember && setConv && Members.client == Conversations.client {
		pipe := Members.client.Pipeline()
		mCmd := pipe.Set(ctx, Members.KeyCompositeInt64(convID, userID), memberBuf.Bytes(), Members.DefaultTTL)
		cCmd := pipe.Set(ctx, Conversations.KeyInt64(convID), convBuf.Bytes(), Conversations.DefaultTTL)
		_, _ = pipe.Exec(ctx)
		return mCmd.Err(), cCmd.Err()
	}

	if setMember {
		memberErr = Members.client.Set(ctx, Members.KeyCompositeInt64(convID, userID), memberBuf.Bytes(), Members.DefaultTTL).Err()
	}
	if setConv {
		convErr = Conversations.client.Set(ctx, Conversations.KeyInt64(convID), convBuf.Bytes(), Conversations.DefaultTTL).Err()
	}
	return memberErr, convErr
}

// ExecConversationUpdateCommit exécute en un seul pipeline Redis (1 RTT en topologie mono-tier,
// ou 1 RTT Object + 1 RTT Core en multi-tier dédié) les écritures synchrones de mise à jour d'une
// conversation : Object Cache (Conversations), Speed Cache optionnel (ConvMeta), mise en file
// Write-Behind (RPUSH + HINCRBY + HSETNX) et horodatage d'activité inbox (InboxActivity).
func ExecConversationUpdateCommit(
	ctx context.Context,
	convID int64,
	convData any,
	updateConvMeta bool,
	metaData any,
	enqueueID int64,
	partitionKey int64,
	entity EntityType,
	action ActionType,
	target DBTarget,
	callerID int64,
	activityMs int64,
) (objErr error, metaErr error, enqueueErr error, activityErr error) {
	coreClient := redisgo.CoreClient()
	if coreClient == nil {
		if Conversations != nil && Conversations.IsReady() {
			objErr = Conversations.SetObjectInt64(ctx, convID, convData)
		} else {
			objErr = ErrNotInitialized
		}
		return objErr, nil, numan_error.NewInternal(numan_error.New("redis core client not initialized")), ErrNotInitialized
	}

	now := domain.NowMillis()
	event := AsyncEvent{
		ID:        enqueueID,
		Type:      entity,
		Action:    action,
		Payload:   convData,
		Targets:   target,
		Timestamp: now,
	}

	asyncBuf, encodedEvent, errMarshal := marshalAsyncEvent(event)
	if errMarshal != nil {
		return nil, nil, numan_error.NewInternal(errMarshal), nil
	}
	defer asyncEventBufPool.Put(asyncBuf)

	var convBytes []byte
	canWriteConv := false
	if Conversations == nil || !Conversations.IsReady() {
		objErr = ErrNotInitialized
	} else if buf, err := marshalMsgPackToBuf(convData); err != nil {
		objErr = err
	} else {
		defer releaseMsgPackBuf(buf)
		convBytes = buf.Bytes()
		canWriteConv = true
	}

	var metaBytes []byte
	canWriteMeta := false
	if updateConvMeta {
		if ConvMeta == nil || !ConvMeta.IsReady() {
			metaErr = ErrNotInitialized
		} else if buf, err := marshalMsgPackToBuf(metaData); err != nil {
			metaErr = err
		} else {
			defer releaseMsgPackBuf(buf)
			metaBytes = buf.Bytes()
			canWriteMeta = true
		}
	}

	keyForSharding := enqueueID
	if partitionKey != 0 {
		keyForSharding = partitionKey
	}
	shardID := int(getShardID(keyForSharding))
	queueKey := QueueShardKey(shardID)
	statsKey := StatsShardKey(shardID)

	sameObjClient := canWriteConv && Conversations.client == coreClient
	sameMetaClient := canWriteMeta && ConvMeta.client == coreClient
	canWriteActivity := InboxActivity != nil && InboxActivity.IsReady()
	sameActivityClient := canWriteActivity && InboxActivity.client == coreClient
	if !canWriteActivity {
		activityErr = ErrNotInitialized
	}

	// En mode multi-tier dédié (ObjectClient != CoreClient), écrire l'Object Cache avant le pipeline Core.
	if canWriteConv && !sameObjClient {
		objErr = Conversations.client.Set(ctx, Conversations.KeyInt64(convID), convBytes, Conversations.DefaultTTL).Err()
	}
	if canWriteMeta && !sameMetaClient {
		metaErr = ConvMeta.client.Set(ctx, ConvMeta.KeyInt64(convID), metaBytes, ConvMeta.DefaultTTL).Err()
	}

	pipe := coreClient.Pipeline()

	var convCmd, metaCmd, actCmd *goredis.StatusCmd
	if sameObjClient {
		convCmd = pipe.Set(ctx, Conversations.KeyInt64(convID), convBytes, Conversations.DefaultTTL)
	}
	if sameMetaClient {
		metaCmd = pipe.Set(ctx, ConvMeta.KeyInt64(convID), metaBytes, ConvMeta.DefaultTTL)
	}

	rpushCmd := pipe.RPush(ctx, queueKey, encodedEvent)
	hincrCmd := pipe.HIncrBy(ctx, statsKey, "count", 1)
	hsetnxCmd := pipe.HSetNX(ctx, statsKey, "ts", now)

	if sameActivityClient {
		actCmd = pipe.Set(ctx, InboxActivity.KeyInt64(callerID), activityMs, InboxActivity.DefaultTTL)
	}

	_, _ = pipe.Exec(ctx)

	if convCmd != nil {
		objErr = convCmd.Err()
	}
	if metaCmd != nil {
		metaErr = metaCmd.Err()
	}

	if err := rpushCmd.Err(); err != nil {
		enqueueErr = numan_error.NewInternal(err)
	} else if err := hincrCmd.Err(); err != nil {
		enqueueErr = numan_error.NewInternal(err)
	} else if err := hsetnxCmd.Err(); err != nil {
		enqueueErr = numan_error.NewInternal(err)
	}

	if actCmd != nil {
		activityErr = actCmd.Err()
	} else if canWriteActivity && !sameActivityClient && enqueueErr == nil {
		activityErr = InboxActivity.client.Set(ctx, InboxActivity.KeyInt64(callerID), activityMs, InboxActivity.DefaultTTL).Err()
	}

	return objErr, metaErr, enqueueErr, activityErr
}

var recordConversationSyncLedgerScript = goredis.NewScript(`
local participants = redis.call('SMEMBERS', KEYS[1])
local prefix = ARGV[1]
local score = ARGV[2]
local member = ARGV[3]
local ttl = tonumber(ARGV[4])
for i = 1, #participants do
	if tonumber(participants[i]) then
		local k = prefix .. ':' .. participants[i]
		redis.call('ZADD', k, score, member)
		if ttl and ttl > 0 then
			redis.call('EXPIRE', k, ttl)
		end
	end
end
for i = 5, #ARGV do
	if tonumber(ARGV[i]) then
		local k = prefix .. ':' .. ARGV[i]
		redis.call('ZADD', k, score, member)
		if ttl and ttl > 0 then
			redis.call('EXPIRE', k, ttl)
		end
	end
end
return #participants
`)

// RecordConversationSyncLedgerForParticipants enregistre la mutation d'une conversation dans
// UserSyncLedger pour tous les membres de ConvParticipants (plus d'éventuels extraUserIDs, ex. leaver).
// En Standalone/Sentinel (client partagé), s'exécute côté serveur en 1 seul EVALSHA Lua sans transférer
// les IDs de participants sur le réseau ; en mode Redis Cluster, bascule sur SMEMBERS + ZAddMultiple.
func RecordConversationSyncLedgerForParticipants(
	ctx context.Context,
	convID int64,
	score float64,
	member string,
	extraUserIDs ...int64,
) error {
	if err := ConvParticipants.checkReady(); err != nil {
		return err
	}
	if err := UserSyncLedger.checkReady(); err != nil {
		return err
	}

	if !redisgo.IsClusterClient(ConvParticipants.client) && ConvParticipants.client == UserSyncLedger.client {
		key := ConvParticipants.KeyInt64(convID)
		ttlSec := int64(UserSyncLedger.DefaultTTL.Seconds())

		var scoreBuf [32]byte
		scoreStr := string(strconv.AppendFloat(scoreBuf[:0], score, 'f', -1, 64))

		var errLua error
		if len(extraUserIDs) == 0 {
			errLua = recordConversationSyncLedgerScript.Run(
				ctx,
				ConvParticipants.client,
				[]string{key},
				UserSyncLedger.Prefix,
				scoreStr,
				member,
				ttlSec,
			).Err()
		} else {
			args := make([]any, 0, 4+len(extraUserIDs))
			args = append(args, UserSyncLedger.Prefix, scoreStr, member, ttlSec)
			for _, uid := range extraUserIDs {
				if uid > 0 {
					args = append(args, uid)
				}
			}
			errLua = recordConversationSyncLedgerScript.Run(
				ctx,
				ConvParticipants.client,
				[]string{key},
				args...,
			).Err()
		}
		if errLua == nil {
			return nil
		}
		// FakeRedisServer renvoie goredis.Nil sur EVAL/EVALSHA : repli propre sur le pipeline Go.
		if !numan_error.Is(errLua, goredis.Nil) {
			return errLua
		}
	}

	// Fallback Cluster-safe (ou clients distincts)
	participants, err := ConvParticipants.client.SMembers(ctx, ConvParticipants.KeyInt64(convID)).Result()
	if err != nil {
		return err
	}
	ids := make([]int64, 0, len(participants)+len(extraUserIDs))
	for _, s := range participants {
		if parsed, errParse := strconv.ParseInt(s, 10, 64); errParse == nil {
			ids = append(ids, parsed)
		}
	}
	for _, uid := range extraUserIDs {
		if uid > 0 {
			ids = append(ids, uid)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return UserSyncLedger.ZAddMultiple(ctx, ids, score, member)
}

// ExecPublishMultipleEventsToUsers publie plusieurs événements WebSocket sérialisés vers leurs
// canaux utilisateurs respectifs en un pipeline borné (SPUBLISH en mode Cluster, PUBLISH sinon).
func ExecPublishMultipleEventsToUsers(ctx context.Context, items []UserPublishItem) error {
	if err := ChannelUser.checkReady(); err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}
	if len(items) == 1 {
		if items[0].UserID <= 0 {
			return nil
		}
		return ChannelUser.PublishInt64(ctx, items[0].UserID, items[0].Message)
	}

	isCluster := redisgo.IsClusterClient(ChannelUser.client)
	for start := 0; start < len(items); start += defaultBatchChunkSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := start + defaultBatchChunkSize
		if end > len(items) {
			end = len(items)
		}
		chunk := items[start:end]

		pipe := ChannelUser.client.Pipeline()
		queued := 0
		for _, item := range chunk {
			if item.UserID <= 0 {
				continue
			}
			key := ChannelUser.KeyInt64(item.UserID)
			if isCluster {
				pipe.SPublish(ctx, key, item.Message)
			} else {
				pipe.Publish(ctx, key, item.Message)
			}
			queued++
		}
		if queued == 0 {
			continue
		}
		if _, err := pipe.Exec(ctx); err != nil {
			return err
		}
	}
	return nil
}
