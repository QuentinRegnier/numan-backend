package redis

import (
	"bytes"
	"context"
	"strconv"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	json "github.com/goccy/go-json"
	goredis "github.com/redis/go-redis/v9"
)

// LeaveConversationL1ReadResult regroupe les résultats bruts lus en 1 RTT (Single-Tier)
// ou 2 RTT (Multi-Tier ObjectPool dédié) pour LeaveConversation.
type LeaveConversationL1ReadResult struct {
	MemberRaw           string
	MemberFound         bool
	MemberErr           error
	ConvRaw             string
	ConvFound           bool
	ConvErr             error
	ActiveParticipants  int64
	ParticipantCountErr error
	ConvMemberRaw       string
	ConvMemberFound     bool
	ConvMemberErr       error
	SpeedCommunityRaw   string
	SpeedCommunityFound bool
	SpeedCommunityErr   error
}

// BatchReadLeaveConversationL1 lit en 1 pipeline (Single-Tier) ou 2 pipelines isolés (Multi-Tier)
// l'objet Membre, l'objet Conversation, SCARD ConvParticipants, ConvMembers et SpeedCommunity.
// 100% Cluster-safe et respecte strictement l'isolation Multi-Tier (ObjectClient vs CoreClient).
func BatchReadLeaveConversationL1(ctx context.Context, convID, userID int64) (LeaveConversationL1ReadResult, error) {
	var res LeaveConversationL1ReadResult

	if Members == nil || Conversations == nil {
		return res, ErrNotInitialized
	}
	if err := Members.checkReady(); err != nil {
		return res, err
	}
	if err := Conversations.checkReady(); err != nil {
		return res, err
	}

	coreReady := ConvParticipants != nil && ConvParticipants.IsReady()
	convMembersReady := ConvMembers != nil && ConvMembers.IsReady()
	speedCommReady := SpeedCommunity != nil && SpeedCommunity.IsReady()

	memberKey := Members.KeyCompositeInt64(convID, userID)
	convKey := Conversations.KeyInt64(convID)

	sameClient := coreReady && !redisgo.HasDedicatedObjectPool() && Members.client == ConvParticipants.client

	var (
		memberCmd    *goredis.StringCmd
		convCmd      *goredis.StringCmd
		cardCmd      *goredis.IntCmd
		convMemCmd   *goredis.StringCmd
		speedCommCmd *goredis.StringCmd
	)

	if sameClient {
		pipe := Members.client.Pipeline()
		memberCmd = pipe.Get(ctx, memberKey)
		convCmd = pipe.Get(ctx, convKey)
		cardCmd = pipe.SCard(ctx, ConvParticipants.KeyInt64(convID))
		if convMembersReady {
			convMemCmd = pipe.Get(ctx, ConvMembers.KeyCompositeInt64(convID, userID))
		}
		if speedCommReady {
			speedCommCmd = pipe.Get(ctx, SpeedCommunity.KeyInt64(convID))
		}
		_, _ = pipe.Exec(ctx)
	} else {
		objPipe := Members.client.Pipeline()
		memberCmd = objPipe.Get(ctx, memberKey)
		convCmd = objPipe.Get(ctx, convKey)
		_, _ = objPipe.Exec(ctx)

		if coreReady {
			corePipe := ConvParticipants.client.Pipeline()
			cardCmd = corePipe.SCard(ctx, ConvParticipants.KeyInt64(convID))
			if convMembersReady {
				convMemCmd = corePipe.Get(ctx, ConvMembers.KeyCompositeInt64(convID, userID))
			}
			if speedCommReady {
				speedCommCmd = corePipe.Get(ctx, SpeedCommunity.KeyInt64(convID))
			}
			_, _ = corePipe.Exec(ctx)
		} else {
			res.ParticipantCountErr = ErrNotInitialized
		}
	}

	if val, err := memberCmd.Result(); err == nil {
		res.MemberRaw = val
		res.MemberFound = true
	} else if !numan_error.Is(err, goredis.Nil) {
		res.MemberErr = err
	}

	if val, err := convCmd.Result(); err == nil {
		res.ConvRaw = val
		res.ConvFound = true
	} else if !numan_error.Is(err, goredis.Nil) {
		res.ConvErr = err
	}

	if cardCmd != nil {
		if card, err := cardCmd.Result(); err == nil {
			res.ActiveParticipants = card
		} else {
			res.ParticipantCountErr = err
		}
	}

	if convMemCmd != nil {
		if val, err := convMemCmd.Result(); err == nil {
			res.ConvMemberRaw = val
			res.ConvMemberFound = true
		} else if !numan_error.Is(err, goredis.Nil) {
			res.ConvMemberErr = err
		}
	}

	if speedCommCmd != nil {
		if val, err := speedCommCmd.Result(); err == nil {
			res.SpeedCommunityRaw = val
			res.SpeedCommunityFound = true
		} else if !numan_error.Is(err, goredis.Nil) {
			res.SpeedCommunityErr = err
		}
	}

	return res, nil
}

// LeaveConversationWriteParams décrit l'ensemble des écritures L1 + Write-Behind de LeaveConversation.
type LeaveConversationWriteParams struct {
	ConvID               int64
	UserID               int64
	NowMs                int64
	MemberData           any
	HasNewOwner          bool
	NewOwnerUserID       int64
	NewOwnerData         any
	IsPublicCommunity    bool
	RecoCacheReady       bool
	UpdateSpeedCommunity bool
	SpeedCommunityData   any
	IsExtinction         bool
	ExtinctionConvData   any
	ExtinctionLang       string
	ExtinctionOldPinSlot int
	EnqueueItems         []EnqueueItem
}

// LeaveConversationWriteResult expose les erreurs par opération afin de préserver exactement
// la distinction entre erreurs fatales (Write-Behind EnqueueDB) et avertissements non bloquants (caches L1).
type LeaveConversationWriteResult struct {
	MemberObjectErr         error
	NewOwnerObjectErr       error
	SpeedCacheErr           error
	SpeedCommunityErr       error
	PublicCommErr           error
	EnqueueErr              error
	ExtinctionConvObjectErr error
	ExtinctionRankErr       error
	ExtinctionPinDelErr     error
	ExtinctionPinsRaw       map[string]string
	ExtinctionPinsErr       error
}

// ExecLeaveConversationWritePipeline exécute en 1 RTT (Single-Tier) ou 2 RTT isolés (Multi-Tier)
// toutes les mises à jour Object Cache, Speed Cache, index communautaires, extinction et Write-Behind.
// 100% Cluster-safe (chaque commande pipeline cible une seule clé ou le même hash tag {shardID}).
func ExecLeaveConversationWritePipeline(ctx context.Context, params LeaveConversationWriteParams) LeaveConversationWriteResult {
	var res LeaveConversationWriteResult

	coreClient := redisgo.CoreClient()
	if coreClient == nil {
		res.EnqueueErr = numan_error.NewInternal(numan_error.New("redis core client not initialized"))
		return res
	}

	// ── 1. Encodage MsgPack des objets dans des buffers poolés ──────────────
	var memberBuf, newOwnerBuf, speedCommBuf, extinctConvBuf *bytes.Buffer
	defer func() {
		releaseMsgPackBuf(memberBuf)
		releaseMsgPackBuf(newOwnerBuf)
		releaseMsgPackBuf(speedCommBuf)
		releaseMsgPackBuf(extinctConvBuf)
	}()

	if Members != nil && Members.IsReady() {
		var err error
		memberBuf, err = marshalMsgPackToBuf(params.MemberData)
		if err != nil {
			res.MemberObjectErr = err
		}
		if params.HasNewOwner {
			newOwnerBuf, err = marshalMsgPackToBuf(params.NewOwnerData)
			if err != nil {
				res.NewOwnerObjectErr = err
			}
		}
	} else {
		res.MemberObjectErr = ErrNotInitialized
		if params.HasNewOwner {
			res.NewOwnerObjectErr = ErrNotInitialized
		}
	}

	if params.UpdateSpeedCommunity && SpeedCommunity != nil && SpeedCommunity.IsReady() {
		var err error
		speedCommBuf, err = marshalMsgPackToBuf(params.SpeedCommunityData)
		if err != nil {
			res.SpeedCommunityErr = err
		}
	}

	if params.IsExtinction {
		if Conversations != nil && Conversations.IsReady() {
			var err error
			extinctConvBuf, err = marshalMsgPackToBuf(params.ExtinctionConvData)
			if err != nil {
				res.ExtinctionConvObjectErr = err
			}
		} else {
			res.ExtinctionConvObjectErr = ErrNotInitialized
		}
	}

	// ── 2. Encodage JSON Write-Behind dans un slab poolé ────────────────────
	type encodedSpan struct {
		shardID int
		start   int
		end     int
	}
	var queueBuf *bytes.Buffer
	var stackSpans [4]encodedSpan
	spans := stackSpans[:0]

	if len(params.EnqueueItems) > 0 {
		queueBuf = asyncBatchBufPool.Get().(*bytes.Buffer)
		queueBuf.Reset()
		defer func() {
			if queueBuf.Cap() <= 1<<20 {
				asyncBatchBufPool.Put(queueBuf)
			}
		}()

		enc := json.NewEncoder(queueBuf)
		var event AsyncEvent
		event.Timestamp = params.NowMs

		for _, it := range params.EnqueueItems {
			event.ID = it.ID
			event.Type = it.Entity
			event.Action = it.Action
			event.Payload = it.Data
			event.Targets = it.Target

			start := queueBuf.Len()
			if err := enc.Encode(&event); err != nil {
				res.EnqueueErr = numan_error.NewInternal(err)
				return res
			}
			end := queueBuf.Len()
			if end > start && queueBuf.Bytes()[end-1] == '\n' {
				end--
			}

			keyForSharding := it.ID
			if it.PartitionKey != 0 {
				keyForSharding = it.PartitionKey
			}
			spans = append(spans, encodedSpan{
				shardID: int(getShardID(keyForSharding)),
				start:   start,
				end:     end,
			})
		}
	}

	// ── 3. Construction & exécution du/des pipelines ────────────────────────
	objReady := Members != nil && Members.IsReady()
	sameClient := objReady && !redisgo.HasDedicatedObjectPool() && Members.client == coreClient

	var (
		memberSetCmd      *goredis.StatusCmd
		newOwnerSetCmd    *goredis.StatusCmd
		extinctConvSetCmd *goredis.StatusCmd
		sremPartCmd       *goredis.IntCmd
		delConvMemCmd     *goredis.IntCmd
		zremInboxCmd      *goredis.IntCmd
		setActivityCmd    *goredis.StatusCmd
		sremPublicCommCmd *goredis.IntCmd
		setSpeedCommCmd   *goredis.StatusCmd
		zremRankCmd       *goredis.IntCmd
		hdelPinCmd        *goredis.IntCmd
		hgetPinsCmd       *goredis.MapStringStringCmd
		enqueueCmds       [12]goredis.Cmder
		enqueueCmdCount   int
	)

	addObjectWrites := func(pipe goredis.Pipeliner) {
		if newOwnerBuf != nil {
			newOwnerSetCmd = pipe.Set(ctx, Members.KeyCompositeInt64(params.ConvID, params.NewOwnerUserID), newOwnerBuf.Bytes(), Members.DefaultTTL)
		}
		if memberBuf != nil {
			memberSetCmd = pipe.Set(ctx, Members.KeyCompositeInt64(params.ConvID, params.UserID), memberBuf.Bytes(), Members.DefaultTTL)
		}
		if extinctConvBuf != nil {
			extinctConvSetCmd = pipe.Set(ctx, Conversations.KeyInt64(params.ConvID), extinctConvBuf.Bytes(), Conversations.DefaultTTL)
		}
	}

	addCoreWrites := func(pipe goredis.Pipeliner) {
		if ConvParticipants != nil && ConvParticipants.IsReady() &&
			ConvMembers != nil && ConvMembers.IsReady() &&
			UserInbox != nil && UserInbox.IsReady() &&
			InboxActivity != nil && InboxActivity.IsReady() {
			sremPartCmd = pipe.SRem(ctx, ConvParticipants.KeyInt64(params.ConvID), params.UserID)
			delConvMemCmd = pipe.Del(ctx, ConvMembers.KeyCompositeInt64(params.ConvID, params.UserID))
			zremInboxCmd = pipe.ZRem(ctx, UserInbox.KeyInt64(params.UserID), params.ConvID)
			setActivityCmd = pipe.Set(ctx, InboxActivity.KeyInt64(params.UserID), params.NowMs, InboxActivity.DefaultTTL)
		} else {
			res.SpeedCacheErr = ErrNotInitialized
		}

		if speedCommBuf != nil {
			setSpeedCommCmd = pipe.Set(ctx, SpeedCommunity.KeyInt64(params.ConvID), speedCommBuf.Bytes(), SpeedCommunity.DefaultTTL)
		}

		if params.IsPublicCommunity && params.RecoCacheReady && UserPublicComms != nil && UserPublicComms.IsReady() {
			sremPublicCommCmd = pipe.SRem(ctx, UserPublicComms.KeyInt64(params.UserID), params.ConvID)
		}

		if params.IsExtinction && params.IsPublicCommunity && params.RecoCacheReady && params.ExtinctionLang != "" {
			if CommunityRecoRanked != nil && CommunityRecoRanked.IsReady() {
				zremRankCmd = pipe.ZRem(ctx, CommunityRecoRanked.Key(params.ExtinctionLang), strconv.FormatInt(params.ConvID, 10))
			}
			if CommunityRecoPins != nil && CommunityRecoPins.IsReady() {
				pinsKey := CommunityRecoPins.Key(params.ExtinctionLang)
				if params.ExtinctionOldPinSlot > 0 {
					hdelPinCmd = pipe.HDel(ctx, pinsKey, strconv.Itoa(params.ExtinctionOldPinSlot))
				}
				hgetPinsCmd = pipe.HGetAll(ctx, pinsKey)
			}
		}

		if len(spans) > 0 {
			rawSlab := queueBuf.Bytes()
			// Fast-path mono-shard (toujours vrai dans LeaveConversation car PartitionKey == ConvID)
			singleShard := true
			shard0 := spans[0].shardID
			for i := 1; i < len(spans); i++ {
				if spans[i].shardID != shard0 {
					singleShard = false
					break
				}
			}

			if singleShard {
				var stackArgs [4]any
				args := stackArgs[:0]
				for _, sp := range spans {
					args = append(args, rawSlab[sp.start:sp.end])
				}
				statsKey := StatsShardKey(shard0)
				enqueueCmds[enqueueCmdCount] = pipe.RPush(ctx, QueueShardKey(shard0), args...)
				enqueueCmdCount++
				enqueueCmds[enqueueCmdCount] = pipe.HIncrBy(ctx, statsKey, "count", int64(len(spans)))
				enqueueCmdCount++
				enqueueCmds[enqueueCmdCount] = pipe.HSetNX(ctx, statsKey, "ts", params.NowMs)
				enqueueCmdCount++
			} else {
				shardGroups := make(map[int][]any, len(spans))
				for _, sp := range spans {
					shardGroups[sp.shardID] = append(shardGroups[sp.shardID], rawSlab[sp.start:sp.end])
				}
				for shardID, payloads := range shardGroups {
					statsKey := StatsShardKey(shardID)
					c1 := pipe.RPush(ctx, QueueShardKey(shardID), payloads...)
					c2 := pipe.HIncrBy(ctx, statsKey, "count", int64(len(payloads)))
					c3 := pipe.HSetNX(ctx, statsKey, "ts", params.NowMs)
					if enqueueCmdCount+3 <= len(enqueueCmds) {
						enqueueCmds[enqueueCmdCount] = c1
						enqueueCmds[enqueueCmdCount+1] = c2
						enqueueCmds[enqueueCmdCount+2] = c3
						enqueueCmdCount += 3
					}
				}
			}
		}
	}

	if sameClient {
		pipe := coreClient.Pipeline()
		addObjectWrites(pipe)
		addCoreWrites(pipe)
		_, _ = pipe.Exec(ctx)
	} else {
		if objReady && (memberBuf != nil || newOwnerBuf != nil || extinctConvBuf != nil) {
			objPipe := Members.client.Pipeline()
			addObjectWrites(objPipe)
			_, _ = objPipe.Exec(ctx)
		}
		corePipe := coreClient.Pipeline()
		addCoreWrites(corePipe)
		_, _ = corePipe.Exec(ctx)
	}

	// ── 4. Collecte granulaire des erreurs par commande ─────────────────────
	if newOwnerSetCmd != nil {
		res.NewOwnerObjectErr = newOwnerSetCmd.Err()
	}
	if memberSetCmd != nil {
		res.MemberObjectErr = memberSetCmd.Err()
	}
	if extinctConvSetCmd != nil {
		res.ExtinctionConvObjectErr = extinctConvSetCmd.Err()
	}
	if sremPartCmd != nil {
		if err := sremPartCmd.Err(); err != nil {
			res.SpeedCacheErr = err
		} else if err := delConvMemCmd.Err(); err != nil {
			res.SpeedCacheErr = err
		} else if err := zremInboxCmd.Err(); err != nil {
			res.SpeedCacheErr = err
		} else if err := setActivityCmd.Err(); err != nil {
			res.SpeedCacheErr = err
		}
	}
	if setSpeedCommCmd != nil {
		res.SpeedCommunityErr = setSpeedCommCmd.Err()
	}
	if sremPublicCommCmd != nil {
		res.PublicCommErr = sremPublicCommCmd.Err()
	}
	if zremRankCmd != nil {
		res.ExtinctionRankErr = zremRankCmd.Err()
	}
	if hdelPinCmd != nil {
		res.ExtinctionPinDelErr = hdelPinCmd.Err()
	}
	if hgetPinsCmd != nil {
		pinsMap, err := hgetPinsCmd.Result()
		if err != nil && !numan_error.Is(err, goredis.Nil) {
			res.ExtinctionPinsErr = err
		} else {
			res.ExtinctionPinsRaw = pinsMap
		}
	}
	for i := 0; i < enqueueCmdCount; i++ {
		if err := enqueueCmds[i].Err(); err != nil {
			res.EnqueueErr = numan_error.NewInternal(err)
			break
		}
	}

	return res
}
