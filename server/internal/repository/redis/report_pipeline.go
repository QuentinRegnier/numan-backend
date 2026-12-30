package redis

import (
	"bytes"
	"context"
	"strconv"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	goredis "github.com/redis/go-redis/v9"
	"github.com/vmihailenco/msgpack/v5"
)

const maxReportSlabBufCap = 256 * 1024

var reportSlabBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 2048))
	},
}

func acquireReportSlabBuf() *bytes.Buffer {
	buf := reportSlabBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	return buf
}

func releaseReportSlabBuf(buf *bytes.Buffer) {
	if buf != nil && buf.Cap() <= maxReportSlabBufCap {
		reportSlabBufPool.Put(buf)
	}
}

// CompositeInt64Item associe un identifiant secondaire int64 à son objet à sérialiser en MsgPack.
type CompositeInt64Item struct {
	ID   int64
	Data any
}

// ReportWave1CoreResult regroupe en un seul aller-retour Redis Core les lectures indépendantes
// de l'étape 1 d'un signalement (caller UsersLite + cibles UsersLite optionnelles + ReportAggregators).
type ReportWave1CoreResult struct {
	CallerRaw        string
	CallerFound      bool
	TargetUsersRaw   []string
	TargetUsersFound []bool
	AggsRaw          []string
	AggsFound        []bool
}

// ReadReportWave1Core lit en 1 seul MGET Cluster-safe sur le client Core Redis :
// - UsersLite(callerID)
// - optionnellement UsersLite(targetIDs...) quand includeTargetUsers == true (ex: ReportTargetUser)
// - ReportAggregators(targetType, targetIDs...)
func ReadReportWave1Core(
	ctx context.Context,
	callerID int64,
	targetType int64,
	targetIDs []int64,
	includeTargetUsers bool,
) (ReportWave1CoreResult, bool) {
	var res ReportWave1CoreResult
	n := len(targetIDs)
	if n == 0 {
		return res, false
	}
	if !UsersLite.IsReady() || !ReportAggregators.IsReady() || UsersLite.client != ReportAggregators.client {
		return res, false
	}

	userKeysCount := 1
	if includeTargetUsers {
		userKeysCount += n
	}
	totalKeys := userKeysCount + n

	keys := make([]string, totalKeys)
	keys[0] = UsersLite.KeyInt64(callerID)
	if includeTargetUsers {
		for i, id := range targetIDs {
			keys[1+i] = UsersLite.KeyInt64(id)
		}
	}
	for i, id := range targetIDs {
		keys[userKeysCount+i] = ReportAggregators.KeyCompositeInt64(targetType, id)
	}

	vals, err := mgetKeysClusterSafe(ctx, UsersLite.client, keys)
	if err != nil {
		return res, false
	}

	if vals[0] != nil {
		switch v := vals[0].(type) {
		case string:
			res.CallerRaw = v
			res.CallerFound = true
		case []byte:
			res.CallerRaw = string(v)
			res.CallerFound = true
		}
	}

	if includeTargetUsers {
		res.TargetUsersRaw = make([]string, n)
		res.TargetUsersFound = make([]bool, n)
		for i := 0; i < n; i++ {
			if vals[1+i] == nil {
				continue
			}
			switch v := vals[1+i].(type) {
			case string:
				res.TargetUsersRaw[i] = v
				res.TargetUsersFound[i] = true
			case []byte:
				res.TargetUsersRaw[i] = string(v)
				res.TargetUsersFound[i] = true
			}
		}
	}

	res.AggsRaw = make([]string, n)
	res.AggsFound = make([]bool, n)
	for i := 0; i < n; i++ {
		val := vals[userKeysCount+i]
		if val == nil {
			continue
		}
		switch v := val.(type) {
		case string:
			res.AggsRaw[i] = v
			res.AggsFound[i] = true
		case []byte:
			res.AggsRaw[i] = string(v)
			res.AggsFound[i] = true
		}
	}
	return res, true
}

// SetManyCompositeInt64Slice enregistre un lot d'objets MsgPack sous les clés "prefix:a:b"
// en 1 seul pipeline Redis à partir d'un slab buffer MsgPack poolé (zéro map[int64]any, zéro alloc par item).
func (c *Collection) SetManyCompositeInt64Slice(ctx context.Context, a int64, items []CompositeInt64Item) error {
	if err := c.checkReady(); err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}

	buf := acquireReportSlabBuf()
	defer releaseReportSlabBuf(buf)

	type span struct {
		key   string
		start int
		end   int
	}
	var stackSpans [24]span
	spans := stackSpans[:0]
	if len(items) > len(stackSpans) {
		spans = make([]span, 0, len(items))
	}

	enc := msgpack.GetEncoder()
	enc.Reset(buf)
	for _, it := range items {
		start := buf.Len()
		if err := enc.Encode(it.Data); err != nil {
			msgpack.PutEncoder(enc)
			return err
		}
		spans = append(spans, span{
			key:   c.KeyCompositeInt64(a, it.ID),
			start: start,
			end:   buf.Len(),
		})
	}
	msgpack.PutEncoder(enc)

	raw := buf.Bytes()
	for start := 0; start < len(spans); start += defaultBatchChunkSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := start + defaultBatchChunkSize
		if end > len(spans) {
			end = len(spans)
		}
		chunk := spans[start:end]

		pipe := c.client.Pipeline()
		cmds := make([]*goredis.StatusCmd, len(chunk))
		for i, sp := range chunk {
			cmds[i] = pipe.Set(ctx, sp.key, raw[sp.start:sp.end], c.DefaultTTL)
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

// PersistReportWithAggregatorsAndEnqueue regroupe en 1 seul pipeline Redis Core :
// 1. La mise à jour des agrégateurs ReportAggregators (encodés dans un slab buffer MsgPack poolé),
// 2. La sauvegarde du ticket de modération (ModerationTickets),
// 3. L'indexation ZSET dans la file de modération (ModerationQueues),
// 4. L'enqueue Write-Behind (RPUSH + HINCRBY + HSETNX via encodeur JSON poolé).
// Préserve strictement l'isolation des erreurs non bloquantes (aggErr, ticketErr, queueIndexErr) vs critique (enqueueErr).
func PersistReportWithAggregatorsAndEnqueue(
	ctx context.Context,
	aggTargetType int64,
	aggItems []CompositeInt64Item,
	reportID int64,
	ticket any,
	queueName string,
	priorityScore float64,
	partitionKey int64,
	entity EntityType,
	action ActionType,
	data any,
	target DBTarget,
) (aggErr error, ticketErr error, queueIndexErr error, enqueueErr error) {
	coreClient := redisgo.CoreClient()
	aggsReady := len(aggItems) > 0 && ReportAggregators.IsReady() && ReportAggregators.client == coreClient
	ticketsReady := ticket != nil && ModerationTickets.IsReady() && ModerationTickets.client == coreClient
	queuesReady := ModerationQueues.IsReady() && ModerationQueues.client == coreClient

	if coreClient == nil || (!aggsReady && !ticketsReady && !queuesReady) {
		if len(aggItems) > 0 && ReportAggregators != nil {
			aggErr = ReportAggregators.SetManyCompositeInt64Slice(ctx, aggTargetType, aggItems)
		}
		if ticket != nil && ModerationTickets != nil {
			ticketErr = ModerationTickets.SetObjectInt64(ctx, reportID, ticket)
		}
		if ModerationQueues != nil {
			queueIndexErr = ModerationQueues.ZAdd(ctx, queueName, priorityScore, strconv.FormatInt(reportID, 10))
		}
		enqueueErr = EnqueueDB(ctx, reportID, partitionKey, entity, action, data, target)
		return aggErr, ticketErr, queueIndexErr, enqueueErr
	}

	now := domain.NowMillis()
	event := AsyncEvent{
		ID:        reportID,
		Type:      entity,
		Action:    action,
		Payload:   data,
		Targets:   target,
		Timestamp: now,
	}
	ae, encoded, errMarshalEvent := marshalAsyncEvent(event)
	if errMarshalEvent != nil {
		return nil, nil, nil, numan_error.NewInternal(errMarshalEvent)
	}
	defer asyncEventBufPool.Put(ae)

	keyForSharding := reportID
	if partitionKey != 0 {
		keyForSharding = partitionKey
	}
	shardID := int(getShardID(keyForSharding))
	queueKey := QueueShardKey(shardID)
	statsKey := StatsShardKey(shardID)

	buf := acquireReportSlabBuf()
	defer releaseReportSlabBuf(buf)

	type encodedSpan struct {
		key   string
		start int
		end   int
	}
	var stackAggSpans [24]encodedSpan
	aggSpans := stackAggSpans[:0]
	if aggsReady && len(aggItems) > len(stackAggSpans) {
		aggSpans = make([]encodedSpan, 0, len(aggItems))
	}

	var ticketStart, ticketEnd int
	hasTicketBytes := false

	if aggsReady || ticketsReady {
		enc := msgpack.GetEncoder()
		enc.Reset(buf)
		if aggsReady {
			for _, it := range aggItems {
				start := buf.Len()
				if errEnc := enc.Encode(it.Data); errEnc != nil {
					buf.Truncate(start)
					if aggErr == nil {
						aggErr = errEnc
					}
					continue
				}
				aggSpans = append(aggSpans, encodedSpan{
					key:   ReportAggregators.KeyCompositeInt64(aggTargetType, it.ID),
					start: start,
					end:   buf.Len(),
				})
			}
		}
		if ticketsReady {
			ticketStart = buf.Len()
			if errEnc := enc.Encode(ticket); errEnc != nil {
				buf.Truncate(ticketStart)
				ticketErr = errEnc
			} else {
				ticketEnd = buf.Len()
				hasTicketBytes = true
			}
		}
		msgpack.PutEncoder(enc)
	}

	if !aggsReady && len(aggItems) > 0 && ReportAggregators != nil {
		aggErr = ReportAggregators.SetManyCompositeInt64Slice(ctx, aggTargetType, aggItems)
	}
	if !ticketsReady && ticket != nil && ModerationTickets != nil {
		ticketErr = ModerationTickets.SetObjectInt64(ctx, reportID, ticket)
	}

	rawSlab := buf.Bytes()
	pipe := coreClient.Pipeline()

	var aggCmds []*goredis.StatusCmd
	if len(aggSpans) > 0 {
		var stackCmds [24]*goredis.StatusCmd
		if len(aggSpans) <= len(stackCmds) {
			aggCmds = stackCmds[:len(aggSpans)]
		} else {
			aggCmds = make([]*goredis.StatusCmd, len(aggSpans))
		}
		for i, sp := range aggSpans {
			aggCmds[i] = pipe.Set(ctx, sp.key, rawSlab[sp.start:sp.end], ReportAggregators.DefaultTTL)
		}
	}

	var ticketCmd *goredis.StatusCmd
	if hasTicketBytes {
		ticketCmd = pipe.Set(ctx, ModerationTickets.KeyInt64(reportID), rawSlab[ticketStart:ticketEnd], ModerationTickets.DefaultTTL)
	}

	var queueCmd *goredis.IntCmd
	if queuesReady {
		queueCmd = pipe.ZAdd(ctx, ModerationQueues.Key(queueName), goredis.Z{
			Score:  priorityScore,
			Member: strconv.FormatInt(reportID, 10),
		})
	} else if ModerationQueues != nil {
		queueIndexErr = ModerationQueues.ZAdd(ctx, queueName, priorityScore, strconv.FormatInt(reportID, 10))
	}

	rpushCmd := pipe.RPush(ctx, queueKey, encoded)
	hincrCmd := pipe.HIncrBy(ctx, statsKey, "count", 1)
	hsetnxCmd := pipe.HSetNX(ctx, statsKey, "ts", now)

	_, execErr := pipe.Exec(ctx)

	for _, cmd := range aggCmds {
		if err := cmd.Err(); err != nil && aggErr == nil {
			aggErr = err
		}
	}
	if ticketCmd != nil {
		ticketErr = ticketCmd.Err()
	}
	if queueCmd != nil {
		queueIndexErr = queueCmd.Err()
	}

	switch {
	case rpushCmd.Err() != nil:
		enqueueErr = numan_error.NewInternal(rpushCmd.Err())
	case hincrCmd.Err() != nil:
		enqueueErr = numan_error.NewInternal(hincrCmd.Err())
	case hsetnxCmd.Err() != nil:
		enqueueErr = numan_error.NewInternal(hsetnxCmd.Err())
	case execErr != nil && aggErr == nil && ticketErr == nil && queueIndexErr == nil:
		enqueueErr = numan_error.NewInternal(execErr)
	}

	return aggErr, ticketErr, queueIndexErr, enqueueErr
}

// ShadowbanPostWrite décrit une mise à jour L1 post + retrait timeline pour le shadowban préventif batché.
type ShadowbanPostWrite struct {
	PostID int64
	UserID int64
	Post   any
}

// ShadowbanMediaWrite décrit une mise à jour L1 média pour le shadowban préventif batché.
type ShadowbanMediaWrite struct {
	MediaID int64
	Media   any
}

// ShadowbanObjectCachePipeline regroupe en 1 seul pipeline Redis Object Tier les écritures L1 :
// - Posts SET (Visibility = Quarantine)
// - UserTimeline ZREM (retrait de la timeline auteur)
// - Media SET (Visibility = Quarantine)
// Retourne les éventuelles premières erreurs par catégorie sans bloquer les autres opérations.
func ShadowbanObjectCachePipeline(
	ctx context.Context,
	posts []ShadowbanPostWrite,
	media []ShadowbanMediaWrite,
) (postSetErr error, timelineErr error, mediaSetErr error) {
	if len(posts) == 0 && len(media) == 0 {
		return nil, nil, nil
	}

	objClient := redisgo.ObjectClient()
	postsReady := len(posts) > 0 && Posts.IsReady() && Posts.client == objClient
	timelineReady := len(posts) > 0 && UserTimeline.IsReady() && UserTimeline.client == objClient
	mediaReady := len(media) > 0 && Media.IsReady() && Media.client == objClient

	if objClient == nil || (!postsReady && !timelineReady && !mediaReady) {
		for _, p := range posts {
			if Posts != nil {
				if err := Posts.SetObject(ctx, p.PostID, p.Post); err != nil && postSetErr == nil {
					postSetErr = err
				}
			}
			if UserTimeline != nil {
				if err := UserTimeline.ZRem(ctx, p.UserID, strconv.FormatInt(p.PostID, 10)); err != nil && timelineErr == nil {
					timelineErr = err
				}
			}
		}
		for _, m := range media {
			if Media != nil {
				if err := Media.SetObject(ctx, m.MediaID, m.Media); err != nil && mediaSetErr == nil {
					mediaSetErr = err
				}
			}
		}
		return postSetErr, timelineErr, mediaSetErr
	}

	buf := acquireReportSlabBuf()
	defer releaseReportSlabBuf(buf)

	type encodedSpan struct {
		key   string
		start int
		end   int
	}
	postSpans := make([]encodedSpan, 0, len(posts))
	mediaSpans := make([]encodedSpan, 0, len(media))

	enc := msgpack.GetEncoder()
	enc.Reset(buf)
	if postsReady {
		for _, p := range posts {
			start := buf.Len()
			if err := enc.Encode(p.Post); err != nil {
				buf.Truncate(start)
				if postSetErr == nil {
					postSetErr = err
				}
				continue
			}
			postSpans = append(postSpans, encodedSpan{
				key:   Posts.KeyInt64(p.PostID),
				start: start,
				end:   buf.Len(),
			})
		}
	}
	if mediaReady {
		for _, m := range media {
			start := buf.Len()
			if err := enc.Encode(m.Media); err != nil {
				buf.Truncate(start)
				if mediaSetErr == nil {
					mediaSetErr = err
				}
				continue
			}
			mediaSpans = append(mediaSpans, encodedSpan{
				key:   Media.KeyInt64(m.MediaID),
				start: start,
				end:   buf.Len(),
			})
		}
	}
	msgpack.PutEncoder(enc)

	rawSlab := buf.Bytes()
	pipe := objClient.Pipeline()

	postCmds := make([]*goredis.StatusCmd, len(postSpans))
	for i, sp := range postSpans {
		postCmds[i] = pipe.Set(ctx, sp.key, rawSlab[sp.start:sp.end], Posts.DefaultTTL)
	}

	var timelineCmds []*goredis.IntCmd
	if timelineReady {
		timelineCmds = make([]*goredis.IntCmd, len(posts))
		for i, p := range posts {
			timelineCmds[i] = pipe.ZRem(ctx, UserTimeline.KeyInt64(p.UserID), strconv.FormatInt(p.PostID, 10))
		}
	}

	mediaCmds := make([]*goredis.StatusCmd, len(mediaSpans))
	for i, sp := range mediaSpans {
		mediaCmds[i] = pipe.Set(ctx, sp.key, rawSlab[sp.start:sp.end], Media.DefaultTTL)
	}

	_, _ = pipe.Exec(ctx)

	for _, cmd := range postCmds {
		if err := cmd.Err(); err != nil && postSetErr == nil {
			postSetErr = err
		}
	}
	for _, cmd := range timelineCmds {
		if err := cmd.Err(); err != nil && !numan_error.Is(err, goredis.Nil) && timelineErr == nil {
			timelineErr = err
		}
	}
	for _, cmd := range mediaCmds {
		if err := cmd.Err(); err != nil && mediaSetErr == nil {
			mediaSetErr = err
		}
	}

	if !postsReady && Posts != nil {
		for _, p := range posts {
			if err := Posts.SetObject(ctx, p.PostID, p.Post); err != nil && postSetErr == nil {
				postSetErr = err
			}
		}
	}
	if !timelineReady && UserTimeline != nil {
		for _, p := range posts {
			if err := UserTimeline.ZRem(ctx, p.UserID, strconv.FormatInt(p.PostID, 10)); err != nil && timelineErr == nil {
				timelineErr = err
			}
		}
	}
	if !mediaReady && Media != nil {
		for _, m := range media {
			if err := Media.SetObject(ctx, m.MediaID, m.Media); err != nil && mediaSetErr == nil {
				mediaSetErr = err
			}
		}
	}

	return postSetErr, timelineErr, mediaSetErr
}
