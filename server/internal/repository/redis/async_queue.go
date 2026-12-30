package redis

import (
	"bytes"
	"context"
	"fmt"
	"hash/crc32"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	json "github.com/goccy/go-json"
	"github.com/redis/go-redis/v9"
)

// --- CONSTANTES ---

type ActionType string

const (
	ActionCreate                      ActionType = "ADD"
	ActionUpdate                      ActionType = "UPD"
	ActionDelete                      ActionType = "DEL"
	ActionHardDelete                  ActionType = "HARD_DELETE"
	ActionBuild                       ActionType = "BUILD"
	ActionGenerateUserRecommendations ActionType = "GENERATE_USER_RECOMMENDATIONS"
)

// EntityType : Sur quoi on agit
type EntityType string

const (
	EntityUser               EntityType = "Users"
	EntityUserSettings       EntityType = "UserSettings"
	EntitySession            EntityType = "Sessions"
	EntityRelation           EntityType = "Relations"
	EntityPost               EntityType = "Posts"
	EntityComment            EntityType = "Comments"
	EntityLike               EntityType = "Likes"
	EntityMediaBlob          EntityType = "MediaBlobs"
	EntityMedia              EntityType = "Media"
	EntityConversation       EntityType = "Conversations"
	EntityMembers            EntityType = "Members"
	EntityMessage            EntityType = "Messages"
	EntityMessageReaction    EntityType = "MessageReactions"
	EntityView               EntityType = "Views"
	EntityReport             EntityType = "Reports"
	EntityTelemetry          EntityType = "Telemetry"
	EntitySaved              EntityType = "Saved"
	EntityRepost             EntityType = "Reposts"
	EntityPasskey            EntityType = "Passkeys"
	EntityNotification       EntityType = "Notifications"
	EntityPOI                EntityType = "POIs"
	EntityPOIReview          EntityType = "POIReviews"
	EntityPOICounter         EntityType = "POICounters"
	EntityUserRecoSkip       EntityType = "UserRecoSkips"
	EntityUserRecommendation EntityType = "UserRecommendations"
	EntityArticle            EntityType = "Articles"
	EntityLCENLog            EntityType = "LCENLogs"
	EntityLegalHold          EntityType = "LegalHolds"
	EntityErasureRequest     EntityType = "ErasureRequests"
	EntityWatermarkDelivery  EntityType = "WatermarkDeliveries"
	EntityInteractionEvent   EntityType = "InteractionEvents"
)

// DBTarget : Bitmask pour savoir où envoyer (Mongo, Postgres, ou les deux)
type DBTarget int

const (
	TargetMongo    DBTarget = 1 << 0
	TargetPostgres DBTarget = 1 << 1
	TargetWorker   DBTarget = 1 << 2
	TargetAll               = TargetMongo | TargetPostgres
)

// --- STRUCTURE DE L'EVENT ---

type AsyncEvent struct {
	ID        int64      `json:"id"`
	Type      EntityType `json:"t"`
	Action    ActionType `json:"a"`
	Payload   any        `json:"p"`
	Targets   DBTarget   `json:"tg"`
	Timestamp int64      `json:"ts"` // Timestamp UnixMilli
}

// --- QUEUE MANAGER ---

const (
	QueueShards = 64

	// queueBasePrefix et statsBasePrefix utilisent le hash tag {<shardID>}
	// afin que request_cache:q:{shard} et request_cache:stats:{shard} atterrissent
	// systématiquement sur le même slot Redis Cluster.
	queueBasePrefix = "request_cache:q:"
	statsBasePrefix = "request_cache:stats:"
)

var (
	precomputedQueueShardKeys       [QueueShards]string
	precomputedLegacyQueueShardKeys [QueueShards]string
	precomputedStatsShardKeys       [QueueShards]string
)

func init() {
	for i := 0; i < QueueShards; i++ {
		idx := strconv.Itoa(i)
		precomputedQueueShardKeys[i] = queueBasePrefix + "{" + idx + "}"
		precomputedLegacyQueueShardKeys[i] = queueBasePrefix + idx
		precomputedStatsShardKeys[i] = statsBasePrefix + "{" + idx + "}"
	}
}

// QueueShardKey retourne la clé hash-taggée Redis Cluster pour un shard (ex: request_cache:q:{14}).
func QueueShardKey(shardID int) string {
	if shardID >= 0 && shardID < QueueShards {
		return precomputedQueueShardKeys[shardID]
	}
	return fmt.Sprintf("%s{%d}", queueBasePrefix, shardID)
}

// LegacyQueueShardKey retourne l'ancienne clé non hash-taggée (rolling upgrade drain fallback).
func LegacyQueueShardKey(shardID int) string {
	if shardID >= 0 && shardID < QueueShards {
		return precomputedLegacyQueueShardKeys[shardID]
	}
	return fmt.Sprintf("%s%d", queueBasePrefix, shardID)
}

// StatsShardKey retourne la clé hash-taggée des statistiques d'un shard (ex: request_cache:stats:{14}).
func StatsShardKey(shardID int) string {
	if shardID >= 0 && shardID < QueueShards {
		return precomputedStatsShardKeys[shardID]
	}
	return fmt.Sprintf("%s{%d}", statsBasePrefix, shardID)
}

func extractShardStatsKey(queueKey string) string {
	suffix := strings.TrimPrefix(queueKey, queueBasePrefix)
	return statsBasePrefix + suffix
}

// EnqueueItem décrit un événement Write-Behind à pousser dans un lot synchrone via EnqueueDBBatch.
type EnqueueItem struct {
	ID           int64
	PartitionKey int64
	Entity       EntityType
	Action       ActionType
	Data         interface{}
	Target       DBTarget
}

var asyncBatchBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 8192))
	},
}

var enqueueDBBatchScript = redis.NewScript(`
local now = ARGV[1]
local qPrefix = ARGV[2]
local sPrefix = ARGV[3]
local counts = {}
for i = 4, #ARGV, 2 do
	local shard = ARGV[i]
	redis.call('RPUSH', qPrefix .. '{' .. shard .. '}', ARGV[i+1])
	counts[shard] = (counts[shard] or 0) + 1
end
for shard, cnt in pairs(counts) do
	local sk = sPrefix .. '{' .. shard .. '}'
	redis.call('HINCRBY', sk, 'count', cnt)
	redis.call('HSETNX', sk, 'ts', now)
end
return 1
`)

// EnqueueDBBatch pousse plusieurs événements Write-Behind en un seul aller-retour Redis synchrone.
// Encode tous les événements dans un slab buffer poolé unique ; utilise EVALSHA en 1 commande sur
// Standalone/Sentinel et un pipeline regroupé par shard sur Cluster tout en préservant l'ordre FIFO.
func EnqueueDBBatch(ctx context.Context, items []EnqueueItem) error {
	if len(items) == 0 {
		return nil
	}
	if len(items) == 1 {
		it := items[0]
		return EnqueueDB(ctx, it.ID, it.PartitionKey, it.Entity, it.Action, it.Data, it.Target)
	}

	client := redisgo.CoreClient()
	if client == nil {
		return numan_error.NewInternal(numan_error.New("redis core client not initialized"))
	}

	now := domain.NowMillis()
	buf := asyncBatchBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		if buf.Cap() <= 1<<20 {
			asyncBatchBufPool.Put(buf)
		}
	}()

	enc := json.NewEncoder(buf)
	type encodedSpan struct {
		shardID int
		start   int
		end     int
	}
	var stackSpans [8]encodedSpan
	var spans []encodedSpan
	if len(items) <= len(stackSpans) {
		spans = stackSpans[:0]
	} else {
		spans = make([]encodedSpan, 0, len(items))
	}

	var event AsyncEvent
	event.Timestamp = now
	for _, it := range items {
		event.ID = it.ID
		event.Type = it.Entity
		event.Action = it.Action
		event.Payload = it.Data
		event.Targets = it.Target

		start := buf.Len()
		if err := enc.Encode(&event); err != nil {
			return numan_error.NewInternal(err)
		}
		end := buf.Len()
		if end > start && buf.Bytes()[end-1] == '\n' {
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

	rawSlab := buf.Bytes()

	// Fast-path Standalone/Sentinel : 1 seul EVALSHA au lieu de 3*N commandes pipelinées.
	if !redisgo.IsClusterClient(client) {
		slabStr := unsafe.String(unsafe.SliceData(rawSlab), len(rawSlab))
		args := make([]any, 3+len(spans)*2)
		args[0] = now
		args[1] = queueBasePrefix
		args[2] = statsBasePrefix
		for i, sp := range spans {
			args[3+i*2] = sp.shardID
			args[4+i*2] = slabStr[sp.start:sp.end]
		}
		errLua := enqueueDBBatchScript.Run(ctx, client, nil, args...).Err()
		if errLua == nil {
			return nil
		}
		if !numan_error.Is(errLua, redis.Nil) {
			return numan_error.NewInternal(errLua)
		}
	}

	shardGroups := make(map[int][]any, 8)
	for _, sp := range spans {
		shardGroups[sp.shardID] = append(shardGroups[sp.shardID], rawSlab[sp.start:sp.end])
	}

	pipe := client.Pipeline()
	for shardID, payloads := range shardGroups {
		pipe.RPush(ctx, QueueShardKey(shardID), payloads...)
		statsKey := StatsShardKey(shardID)
		pipe.HIncrBy(ctx, statsKey, "count", int64(len(payloads)))
		pipe.HSetNX(ctx, statsKey, "ts", now)
	}

	if _, err := pipe.Exec(ctx); err != nil {
		return numan_error.NewInternal(err)
	}
	return nil
}

type asyncEventEncoder struct {
	buf *bytes.Buffer
	enc *json.Encoder
}

var asyncEventBufPool = sync.Pool{
	New: func() any {
		buf := bytes.NewBuffer(make([]byte, 0, 256))
		enc := json.NewEncoder(buf)
		return &asyncEventEncoder{
			buf: buf,
			enc: enc,
		}
	},
}

func marshalAsyncEvent(event AsyncEvent) (*asyncEventEncoder, []byte, error) {
	ae := asyncEventBufPool.Get().(*asyncEventEncoder)
	ae.buf.Reset()
	if err := ae.enc.Encode(event); err != nil {
		asyncEventBufPool.Put(ae)
		return nil, nil, err
	}
	encoded := ae.buf.Bytes()
	if n := len(encoded); n > 0 && encoded[n-1] == '\n' {
		encoded = encoded[:n-1]
	}
	return ae, encoded, nil
}

// EnqueueDB : Ajout du paramètre partitionKey (int64)
// Si partitionKey est 0, on utilise l'ID de l'objet pour choisir la file.
// Si partitionKey est fourni (ex: ID du User), on utilise ça pour forcer la file.
func EnqueueDB(ctx context.Context, id int64, partitionKey int64, entity EntityType, action ActionType, data interface{}, target DBTarget) error {
	client := redisgo.CoreClient()
	if client == nil {
		return numan_error.NewInternal(numan_error.New("redis core client not initialized"))
	}

	now := domain.NowMillis()
	event := AsyncEvent{
		ID:        id,
		Type:      entity,
		Action:    action,
		Payload:   data,
		Targets:   target,
		Timestamp: now,
	}

	buf, encoded, err := marshalAsyncEvent(event)
	if err != nil {
		return numan_error.NewInternal(err)
	}

	keyForSharding := id
	if partitionKey != 0 {
		keyForSharding = partitionKey
	}
	shardID := int(getShardID(keyForSharding))

	queueKey := QueueShardKey(shardID)
	statsKey := StatsShardKey(shardID)

	pipe := client.Pipeline()
	pipe.RPush(ctx, queueKey, encoded)
	pipe.HIncrBy(ctx, statsKey, "count", 1)
	pipe.HSetNX(ctx, statsKey, "ts", now)

	_, err = pipe.Exec(ctx)
	asyncEventBufPool.Put(buf)
	if err != nil {
		return numan_error.NewInternal(err)
	}

	return nil
}

// EnqueueDBWithZRemInt64 exécute dans un seul pipeline Redis Core la mise en file Write-Behind
// (RPUSH + HINCRBY + HSETNX) et la suppression d'un membre sur plusieurs collections ZSET
// partageant le même client (Cluster-safe via go-redis). Retourne séparément l'erreur d'enqueue
// et les éventuelles erreurs par collection ZSET (nil si toutes réussissent, 0 allocation).
func EnqueueDBWithZRemInt64(
	ctx context.Context,
	id int64,
	partitionKey int64,
	entity EntityType,
	action ActionType,
	data interface{},
	target DBTarget,
	zremID int64,
	zremMember string,
	zremColls ...*Collection,
) (error, []error) {
	client := redisgo.CoreClient()
	if client == nil {
		return numan_error.NewInternal(numan_error.New("redis core client not initialized")), nil
	}

	now := domain.NowMillis()
	event := AsyncEvent{
		ID:        id,
		Type:      entity,
		Action:    action,
		Payload:   data,
		Targets:   target,
		Timestamp: now,
	}

	buf, encoded, err := marshalAsyncEvent(event)
	if err != nil {
		return numan_error.NewInternal(err), nil
	}

	keyForSharding := id
	if partitionKey != 0 {
		keyForSharding = partitionKey
	}
	shardID := int(getShardID(keyForSharding))
	queueKey := QueueShardKey(shardID)
	statsKey := StatsShardKey(shardID)

	pipe := client.Pipeline()
	rpushCmd := pipe.RPush(ctx, queueKey, encoded)
	hincrCmd := pipe.HIncrBy(ctx, statsKey, "count", 1)
	hsetnxCmd := pipe.HSetNX(ctx, statsKey, "ts", now)

	var cmdsStack [8]*redis.IntCmd
	var zremCmds []*redis.IntCmd
	if len(zremColls) <= len(cmdsStack) {
		zremCmds = cmdsStack[:len(zremColls)]
	} else {
		zremCmds = make([]*redis.IntCmd, len(zremColls))
	}

	var fallbackIdx []int
	for i, coll := range zremColls {
		if !coll.IsReady() {
			continue
		}
		if coll.client == client {
			zremCmds[i] = pipe.ZRem(ctx, coll.KeyInt64(zremID), zremMember)
		} else {
			fallbackIdx = append(fallbackIdx, i)
		}
	}

	_, _ = pipe.Exec(ctx)
	asyncEventBufPool.Put(buf)

	var enqueueErr error
	if errR := rpushCmd.Err(); errR != nil {
		enqueueErr = numan_error.NewInternal(errR)
	} else if errH := hincrCmd.Err(); errH != nil {
		enqueueErr = numan_error.NewInternal(errH)
	} else if errT := hsetnxCmd.Err(); errT != nil {
		enqueueErr = numan_error.NewInternal(errT)
	}

	var zremErrs []error
	for i, cmd := range zremCmds {
		if cmd == nil {
			continue
		}
		if errZ := cmd.Err(); errZ != nil {
			if zremErrs == nil {
				zremErrs = make([]error, len(zremColls))
			}
			zremErrs[i] = errZ
		}
	}

	for _, i := range fallbackIdx {
		coll := zremColls[i]
		if errZ := coll.client.ZRem(ctx, coll.KeyInt64(zremID), zremMember).Err(); errZ != nil {
			if zremErrs == nil {
				zremErrs = make([]error, len(zremColls))
			}
			zremErrs[i] = errZ
		}
	}

	return enqueueErr, zremErrs
}

// --- OUTILS POUR LE WORKER INTELLIGENT ---

// PopSmartBatchBlocking attend une donnée sans consommer de CPU, puis rafle jusqu'à batchSize éléments sur un shard.
func PopSmartBatchBlocking(ctx context.Context, shardID int, batchSize int64) ([]AsyncEvent, error) {
	return PopSmartBatchBlockingMulti(ctx, []int{shardID}, batchSize)
}

// PopSmartBatchBlockingMulti attend des événements sur un ou plusieurs shards assignés à une goroutine worker,
// puis rafle jusqu'à batchSize éléments sur le shard réveillé.
//   - En mode Standalone/Sentinel ou mono-shard : utilise BLPOP bloquant natif (0 CPU).
//   - En mode Redis Cluster multi-shards (>1) : utilise un pipeline LPop multi-shards avec backoff adaptatif
//     (50ms..500ms) pour éviter toute erreur CROSSSLOT sur BLPOP multi-clés.
func PopSmartBatchBlockingMulti(ctx context.Context, shardIDs []int, batchSize int64) ([]AsyncEvent, error) {
	if len(shardIDs) == 0 {
		return nil, nil
	}
	client := redisgo.CoreClient()
	if client == nil {
		return nil, numan_error.New("redis core client not initialized")
	}

	isCluster := redisgo.IsClusterClient(client)
	if isCluster && len(shardIDs) > 1 {
		return popClusterMultiShardAdaptive(ctx, client, shardIDs, batchSize)
	}

	// Mono-shard en Cluster ou Standalone/Sentinel (1..N shards)
	var queueKeys []string
	if isCluster {
		// En Cluster avec 1 shard : 1 seule clé (hash-taggée) pour BLPOP sans CROSSSLOT.
		// Fallback drain opportuniste de l'ancienne clé legacy avant de bloquer.
		legacyKey := LegacyQueueShardKey(shardIDs[0])
		if rawLegacy, errL := client.LPop(ctx, legacyKey).Result(); errL == nil && rawLegacy != "" {
			return drainRemainingAndDecode(ctx, client, legacyKey, rawLegacy, batchSize), nil
		}
		queueKeys = []string{QueueShardKey(shardIDs[0])}
	} else {
		queueKeys = make([]string, 0, len(shardIDs)*2)
		for _, id := range shardIDs {
			queueKeys = append(queueKeys, QueueShardKey(id), LegacyQueueShardKey(id))
		}
	}

	blpopRes, err := client.BLPop(ctx, 2*time.Second, queueKeys...).Result()
	if err != nil {
		if numan_error.Is(err, redis.Nil) {
			return nil, nil
		}
		return nil, err
	}

	return drainRemainingAndDecode(ctx, client, blpopRes[0], blpopRes[1], batchSize), nil
}

// popClusterMultiShardAdaptive dépile en mode Redis Cluster multi-shards sans jamais déclencher CROSSSLOT.
func popClusterMultiShardAdaptive(ctx context.Context, client redis.UniversalClient, shardIDs []int, batchSize int64) ([]AsyncEvent, error) {
	deadline := time.Now().Add(2 * time.Second)
	backoff := 50 * time.Millisecond
	const maxClusterBackoff = 500 * time.Millisecond

	keys := make([]string, 0, len(shardIDs)*2)
	for _, id := range shardIDs {
		keys = append(keys, QueueShardKey(id), LegacyQueueShardKey(id))
	}

	for {
		pipe := client.Pipeline()
		cmds := make([]*redis.StringCmd, len(keys))
		for i, k := range keys {
			cmds[i] = pipe.LPop(ctx, k)
		}
		_, err := pipe.Exec(ctx)
		if err != nil && !numan_error.Is(err, redis.Nil) {
			return nil, err
		}

		var collected []AsyncEvent
		for i, cmd := range cmds {
			val, errCmd := cmd.Result()
			if errCmd != nil || val == "" {
				continue
			}
			remainingBudget := batchSize - int64(len(collected))
			if remainingBudget < 1 {
				remainingBudget = 1
			}
			batch := drainRemainingAndDecode(ctx, client, keys[i], val, remainingBudget)
			collected = append(collected, batch...)
			if int64(len(collected)) >= batchSize {
				break
			}
		}
		if len(collected) > 0 {
			return collected, nil
		}

		if time.Now().After(deadline) {
			return nil, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > maxClusterBackoff {
			backoff = maxClusterBackoff
		}
	}
}

func drainRemainingAndDecode(ctx context.Context, client redis.UniversalClient, queueKey, firstVal string, batchSize int64) []AsyncEvent {
	statsKey := extractShardStatsKey(queueKey)
	rawElements := []string{firstVal}

	if batchSize > 1 {
		rest, err := client.LPopCount(ctx, queueKey, int(batchSize)-1).Result()
		if err == nil && len(rest) > 0 {
			rawElements = append(rawElements, rest...)
		} else if err != nil && !numan_error.Is(err, redis.Nil) {
			numan_log.Warn(ctx).Dep(numan_log.DepRedis).Operation("lpop_count").Str("queue_key", queueKey).Err(err).Msg("redis_async_queue_lpop_failed")
		}
	}

	countPopped := int64(len(rawElements))
	events := make([]AsyncEvent, 0, countPopped)
	for _, res := range rawElements {
		var evt AsyncEvent
		decoder := json.NewDecoder(strings.NewReader(res))
		decoder.UseNumber()

		if err := decoder.Decode(&evt); err == nil {
			events = append(events, evt)
		} else {
			numan_log.Error(ctx).Dep(numan_log.DepRedis).Operation("decode_event").Str("queue_key", queueKey).Err(err).Msg("redis_async_queue_event_decode_failed")
		}
	}

	go updateDashboardAfterPop(context.Background(), client, statsKey, queueKey, countPopped)
	return events
}

// updateDashboardAfterPop gère la cohérence du tableau de bord (Async pour perf)
func updateDashboardAfterPop(ctx context.Context, client redis.UniversalClient, statsKey, queueKey string, poppedCnt int64) {
	if client == nil {
		return
	}
	pipe := client.Pipeline()
	pipe.HIncrBy(ctx, statsKey, "count", -poppedCnt)
	lindexCmd := pipe.LIndex(ctx, queueKey, 0)

	if _, err := pipe.Exec(ctx); err != nil && !numan_error.Is(err, redis.Nil) {
		numan_log.Warn(ctx).Dep(numan_log.DepRedis).Operation("pipeline_exec").Str("stats_key", statsKey).Str("queue_key", queueKey).Err(err).Msg("redis_async_queue_dashboard_pipeline_failed")
		return
	}

	nextHeadVal, err := lindexCmd.Result()
	if err == nil && nextHeadVal != "" {
		var nextEvt AsyncEvent
		if errUnmarshal := json.Unmarshal([]byte(nextHeadVal), &nextEvt); errUnmarshal != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepRedis).Operation("decode_head").Str("queue_key", queueKey).Err(errUnmarshal).Msg("redis_async_queue_dashboard_head_decode_failed")
		} else if errSet := client.HSet(ctx, statsKey, "ts", nextEvt.Timestamp).Err(); errSet != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepRedis).Operation("hset").Str("stats_key", statsKey).Err(errSet).Msg("redis_async_queue_dashboard_ts_update_failed")
		}
	} else {
		if err != nil && !numan_error.Is(err, redis.Nil) {
			numan_log.Warn(ctx).Dep(numan_log.DepRedis).Operation("lindex").Str("queue_key", queueKey).Err(err).Msg("redis_async_queue_dashboard_lindex_failed")
		}
		if errDel := client.HDel(ctx, statsKey, "ts").Err(); errDel != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepRedis).Operation("hdel").Str("stats_key", statsKey).Err(errDel).Msg("redis_async_queue_dashboard_ts_delete_failed")
		}
		if errSet := client.HSet(ctx, statsKey, "count", 0).Err(); errSet != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepRedis).Operation("hset").Str("stats_key", statsKey).Err(errSet).Msg("redis_async_queue_dashboard_count_reset_failed")
		}
	}
}

// GetShardID calcule de manière déterministe (CRC32) le shard de file d'attente associé à un identifiant.
func GetShardID(id int64) int {
	return int(getShardID(id))
}

func getShardID(id int64) uint32 {
	var buf [20]byte
	i := len(buf)
	neg := id < 0
	var u uint64
	if neg {
		u = uint64(-id)
	} else {
		u = uint64(id)
	}
	if u == 0 {
		i--
		buf[i] = '0'
	} else {
		for u > 0 {
			i--
			buf[i] = '0' + byte(u%10)
			u /= 10
		}
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return crc32.ChecksumIEEE(buf[i:]) % QueueShards
}

// TotalQueueDepth retourne le nombre total d'événements Write-Behind en attente sur les 64 shards Redis (Cluster-safe).
func TotalQueueDepth(ctx context.Context) (int64, error) {
	client := redisgo.CoreClient()
	if client == nil {
		return 0, numan_error.New("redis client not initialized")
	}
	pipe := client.Pipeline()
	cmds := make([]*redis.IntCmd, 0, QueueShards*2)
	for i := 0; i < QueueShards; i++ {
		cmds = append(cmds, pipe.LLen(ctx, QueueShardKey(i)), pipe.LLen(ctx, LegacyQueueShardKey(i)))
	}
	if _, err := pipe.Exec(ctx); err != nil && !numan_error.Is(err, redis.Nil) {
		return 0, err
	}
	var total int64
	for _, cmd := range cmds {
		if n, err := cmd.Result(); err == nil {
			total += n
		}
	}
	return total, nil
}

var totalQueueDepthCache struct {
	mu        sync.RWMutex
	client    redis.UniversalClient
	depth     int64
	expiresAt time.Time
}

// TotalQueueDepthCached retourne la profondeur totale des 64 shards avec un micro-cache en RAM
// (idéal pour les endpoints de topologie/télémétrie admin afin d'éviter 128 commandes LLEN par requête).
func TotalQueueDepthCached(ctx context.Context, ttl time.Duration) (int64, error) {
	client := redisgo.CoreClient()
	if client == nil {
		return 0, numan_error.New("redis client not initialized")
	}
	now := time.Now()
	totalQueueDepthCache.mu.RLock()
	if totalQueueDepthCache.client == client && now.Before(totalQueueDepthCache.expiresAt) {
		depth := totalQueueDepthCache.depth
		totalQueueDepthCache.mu.RUnlock()
		return depth, nil
	}
	totalQueueDepthCache.mu.RUnlock()

	depth, err := TotalQueueDepth(ctx)
	if err != nil {
		return 0, err
	}

	totalQueueDepthCache.mu.Lock()
	totalQueueDepthCache.client = client
	totalQueueDepthCache.depth = depth
	totalQueueDepthCache.expiresAt = time.Now().Add(ttl)
	totalQueueDepthCache.mu.Unlock()
	return depth, nil
}

// OldestQueueEventAgeSeconds calcule l'âge en secondes de l'événement Write-Behind le plus ancien sur les 64 shards (Cluster-safe).
func OldestQueueEventAgeSeconds(ctx context.Context) (float64, error) {
	client := redisgo.CoreClient()
	if client == nil {
		return 0, numan_error.New("redis client not initialized")
	}
	pipe := client.Pipeline()
	cmds := make([]*redis.StringCmd, 0, QueueShards*2)
	for i := 0; i < QueueShards; i++ {
		cmds = append(cmds, pipe.HGet(ctx, StatsShardKey(i), "ts"), pipe.HGet(ctx, fmt.Sprintf("%s%d", statsBasePrefix, i), "ts"))
	}
	if _, err := pipe.Exec(ctx); err != nil && !numan_error.Is(err, redis.Nil) {
		return 0, err
	}

	nowMs := domain.NowMillis()
	var oldestMs int64
	for _, cmd := range cmds {
		raw, err := cmd.Result()
		if err != nil || raw == "" {
			continue
		}
		ts, errParse := strconv.ParseInt(raw, 10, 64)
		if errParse != nil || ts <= 0 {
			continue
		}
		if oldestMs == 0 || ts < oldestMs {
			oldestMs = ts
		}
	}
	if oldestMs == 0 || oldestMs >= nowMs {
		return 0, nil
	}
	return float64(nowMs-oldestMs) / 1000.0, nil
}
