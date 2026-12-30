package redis

import (
	"bytes"
	"context"
	"strconv"
	"sync"
	"time"
	"unsafe"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	json "github.com/goccy/go-json"
	goredis "github.com/redis/go-redis/v9"
	"github.com/vmihailenco/msgpack/v5"
)

// PushFluxBatch publie plusieurs messages Claim-Check (SET + PUBLISH/SPUBLISH) en 1 seul pipeline Redis (1 RTT).
func (c *Collection) PushFluxBatch(ctx context.Context, messages [][]byte) error {
	if len(messages) == 0 {
		return nil
	}
	if len(messages) == 1 {
		return c.PushFlux(ctx, messages[0])
	}
	if err := c.checkReady(); err != nil {
		return err
	}

	baseNano := domain.NowTime().UnixNano()
	channelKey := c.Key("channel")
	isCluster := redisgo.IsClusterClient(c.client)

	pipe := c.client.Pipeline()
	for i, msg := range messages {
		msgID := strconv.FormatInt(baseNano+int64(i), 10)
		pipe.Set(ctx, c.Key("msg:"+msgID), msg, c.DefaultTTL)
		if isCluster {
			pipe.SPublish(ctx, channelKey, msgID)
		} else {
			pipe.Publish(ctx, channelKey, msgID)
		}
	}
	_, err := pipe.Exec(ctx)
	return err
}

// SignupRiskResult contient les compteurs de vélocité et le signal de ban récent sur sous-réseau.
type SignupRiskResult struct {
	SubnetCount     int64
	SubnetErr       error
	UACount         int64
	UAErr           error
	RecentBanSubnet bool
}

// EvalSignupRiskPipeline exécute en 1 seul pipeline Redis Core les vérifications de risque
// d'inscription : vélocité sous-réseau (Lua fenêtre glissante), vélocité UserAgent (optionnelle)
// et corrélation avec un Hard Ban récent sur le sous-réseau (EXISTS).
func EvalSignupRiskPipeline(
	ctx context.Context,
	subnetBucket string,
	uaBucket string,
	recentBanSubnetKey string,
	member string,
	cutoffMs int64,
	nowMs int64,
	velocityTTL time.Duration,
) SignupRiskResult {
	var res SignupRiskResult

	velReady := SignupRiskVelocity != nil && SignupRiskVelocity.IsReady()
	banReady := BanEvasionIdentityBlacklist != nil && BanEvasionIdentityBlacklist.IsReady()

	if !velReady && !banReady {
		return res
	}

	ttlSec := int64(velocityTTL.Seconds())
	if ttlSec <= 0 && velReady {
		ttlSec = int64(SignupRiskVelocity.DefaultTTL.Seconds())
	}

	// Fast-path : les 2 collections partagent le même client Tier 1 Core -> 1 seul pipeline (1 RTT).
	if velReady && (!banReady || recentBanSubnetKey == "" || SignupRiskVelocity.client == BanEvasionIdentityBlacklist.client) {
		pipe := SignupRiskVelocity.client.Pipeline()
		var (
			subnetCmd *goredis.Cmd
			uaCmd     *goredis.Cmd
			banCmd    *goredis.IntCmd
			hasCmd    bool
		)
		if subnetBucket != "" {
			subnetCmd = zWindowTrackAndCountCompiled.Run(ctx, pipe, []string{SignupRiskVelocity.Key(subnetBucket)}, cutoffMs, nowMs, member, ttlSec)
			hasCmd = true
		}
		if uaBucket != "" {
			uaCmd = zWindowTrackAndCountCompiled.Run(ctx, pipe, []string{SignupRiskVelocity.Key(uaBucket)}, cutoffMs, nowMs, member, ttlSec)
			hasCmd = true
		}
		if banReady && recentBanSubnetKey != "" {
			banCmd = pipe.Exists(ctx, BanEvasionIdentityBlacklist.Key(recentBanSubnetKey))
			hasCmd = true
		}
		if !hasCmd {
			return res
		}

		_, _ = pipe.Exec(ctx)

		if subnetCmd != nil {
			v, err := subnetCmd.Int64()
			if err != nil && goredis.HasErrorPrefix(err, "NOSCRIPT") {
				v, err = zWindowTrackAndCountCompiled.Run(ctx, SignupRiskVelocity.client, []string{SignupRiskVelocity.Key(subnetBucket)}, cutoffMs, nowMs, member, ttlSec).Int64()
			}
			res.SubnetCount = v
			res.SubnetErr = err
		}
		if uaCmd != nil {
			v, err := uaCmd.Int64()
			if err != nil && goredis.HasErrorPrefix(err, "NOSCRIPT") {
				v, err = zWindowTrackAndCountCompiled.Run(ctx, SignupRiskVelocity.client, []string{SignupRiskVelocity.Key(uaBucket)}, cutoffMs, nowMs, member, ttlSec).Int64()
			}
			res.UACount = v
			res.UAErr = err
		}
		if banCmd != nil {
			if cnt, err := banCmd.Result(); err == nil && cnt > 0 {
				res.RecentBanSubnet = true
			}
		}
		return res
	}

	// Fallback si les clients diffèrent ou seule BanEvasionIdentityBlacklist est prête.
	if velReady {
		if subnetBucket != "" {
			res.SubnetCount, res.SubnetErr = SignupRiskVelocity.ZWindowTrackAndCount(ctx, subnetBucket, cutoffMs, nowMs, member, velocityTTL)
		}
		if uaBucket != "" {
			res.UACount, res.UAErr = SignupRiskVelocity.ZWindowTrackAndCount(ctx, uaBucket, cutoffMs, nowMs, member, velocityTTL)
		}
	}
	if banReady && recentBanSubnetKey != "" {
		if exists, err := BanEvasionIdentityBlacklist.Exists(ctx, recentBanSubnetKey); err == nil {
			res.RecentBanSubnet = exists
		}
	}
	return res
}

// SignupCommitRequest regroupe l'ensemble des écritures L1 (Core + Object) et des événements
// Write-Behind d'une inscription afin de les exécuter en 1 seul RTT Redis.
type SignupCommitRequest struct {
	UserID              int64
	SessionID           int64
	SessionIndexKey     string
	LexEntry            string
	LexGlobalKey        string
	TimelineEmptyMarker string
	UserLang            int
	IndexLang           bool

	UserAuth     any
	Session      any
	UserLite     any
	UserSettings any
	EnqueueItems []EnqueueItem
}

// SignupCommitResult expose séparément les éventuelles erreurs par opération afin de
// préserver la granularité des logs d'avertissement/erreur dans CreateUser.
type SignupCommitResult struct {
	ErrUserAuth     error
	ErrTimeline     error
	ErrTimelineTTL  error
	ErrSession      error
	ErrLex          error
	ErrUserLite     error
	ErrUserLang     error
	ErrUserSettings error
	ErrEnqueue      error
}

var signupMsgPackSlabPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 4096))
	},
}

// CommitSignupStateAndEnqueue exécute toutes les écritures L1 et l'enqueue Write-Behind d'un
// signup en un unique pipeline Redis lorsque Core == Object (1 RTT), ou en 2 pipelines
// parallèles (Core || Object = 1 RTT wall-clock) en production multi-tiers.
func CommitSignupStateAndEnqueue(ctx context.Context, req SignupCommitRequest) SignupCommitResult {
	var res SignupCommitResult

	// 1. Encodage MsgPack groupé dans un slab buffer poolé unique (0 allocation intermédiaire par objet).
	mpBuf := signupMsgPackSlabPool.Get().(*bytes.Buffer)
	mpBuf.Reset()
	defer func() {
		if mpBuf.Cap() <= maxPooledMsgPackBufCap {
			signupMsgPackSlabPool.Put(mpBuf)
		}
	}()

	enc := msgpack.GetEncoder()
	enc.Reset(mpBuf)

	type byteSpan struct {
		start int
		end   int
		ok    bool
	}
	encodeObj := func(obj any) (byteSpan, error) {
		if obj == nil {
			return byteSpan{}, nil
		}
		start := mpBuf.Len()
		if err := enc.Encode(obj); err != nil {
			mpBuf.Truncate(start)
			return byteSpan{}, err
		}
		return byteSpan{start: start, end: mpBuf.Len(), ok: true}, nil
	}

	var authSpan, sessSpan, liteSpan, settingsSpan byteSpan
	if UsersAuth != nil && UsersAuth.IsReady() {
		authSpan, res.ErrUserAuth = encodeObj(req.UserAuth)
	}
	if Sessions != nil && Sessions.IsReady() {
		sessSpan, res.ErrSession = encodeObj(req.Session)
	}
	if UsersLite != nil && UsersLite.IsReady() {
		liteSpan, res.ErrUserLite = encodeObj(req.UserLite)
	}
	if UserSettings != nil && UserSettings.IsReady() {
		settingsSpan, res.ErrUserSettings = encodeObj(req.UserSettings)
	}
	msgpack.PutEncoder(enc)
	mpSlab := mpBuf.Bytes()

	// 2. Encodage JSON groupé des événements Write-Behind dans le slab buffer poolé.
	var (
		jsonBuf     *bytes.Buffer
		enqueueNow  int64
		shardGroups map[int][]any
	)
	coreClient := redisgo.CoreClient()
	if len(req.EnqueueItems) > 0 {
		if coreClient == nil {
			res.ErrEnqueue = numan_error.NewInternal(numan_error.New("redis core client not initialized"))
		} else {
			enqueueNow = domain.NowMillis()
			jsonBuf = asyncBatchBufPool.Get().(*bytes.Buffer)
			jsonBuf.Reset()
			defer func() {
				if jsonBuf.Cap() <= 1<<20 {
					asyncBatchBufPool.Put(jsonBuf)
				}
			}()

			jenc := json.NewEncoder(jsonBuf)
			type encodedSpan struct {
				shardID int
				start   int
				end     int
			}
			var stackSpans [8]encodedSpan
			spans := stackSpans[:0]
			if len(req.EnqueueItems) > len(stackSpans) {
				spans = make([]encodedSpan, 0, len(req.EnqueueItems))
			}

			var evt AsyncEvent
			evt.Timestamp = enqueueNow
			for _, it := range req.EnqueueItems {
				evt.ID = it.ID
				evt.Type = it.Entity
				evt.Action = it.Action
				evt.Payload = it.Data
				evt.Targets = it.Target

				start := jsonBuf.Len()
				if err := jenc.Encode(&evt); err != nil {
					res.ErrEnqueue = numan_error.NewInternal(err)
					break
				}
				end := jsonBuf.Len()
				if end > start && jsonBuf.Bytes()[end-1] == '\n' {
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

			if res.ErrEnqueue == nil && len(spans) > 0 {
				rawSlab := jsonBuf.Bytes()
				slabStr := unsafe.String(unsafe.SliceData(rawSlab), len(rawSlab))
				shardGroups = make(map[int][]any, len(spans))
				for _, sp := range spans {
					shardGroups[sp.shardID] = append(shardGroups[sp.shardID], slabStr[sp.start:sp.end])
				}
			}
		}
	}

	// Détermine le client Object pour savoir si Core et Object partagent le même client.
	var objClient goredis.UniversalClient
	if UserTimeline != nil && UserTimeline.IsReady() {
		objClient = UserTimeline.client
	} else if UserSettings != nil && UserSettings.IsReady() {
		objClient = UserSettings.client
	}

	// Helper pour pousser les commandes Object (UserTimeline + UserSettings) dans un pipeline donné.
	type objectCmds struct {
		timelineZAdd *goredis.IntCmd
		timelineExp  *goredis.BoolCmd
		settingsSet  *goredis.StatusCmd
	}
	enqueueObjectCmds := func(pipe goredis.Pipeliner) objectCmds {
		var oc objectCmds
		if UserTimeline != nil && UserTimeline.IsReady() && req.TimelineEmptyMarker != "" {
			tlKey := UserTimeline.KeyInt64(req.UserID)
			oc.timelineZAdd = pipe.ZAdd(ctx, tlKey, goredis.Z{Score: 0, Member: req.TimelineEmptyMarker})
			if UserTimeline.DefaultTTL > 0 {
				oc.timelineExp = pipe.Expire(ctx, tlKey, UserTimeline.DefaultTTL)
			}
		}
		if settingsSpan.ok {
			oc.settingsSet = pipe.Set(ctx, UserSettings.KeyInt64(req.UserID), mpSlab[settingsSpan.start:settingsSpan.end], UserSettings.DefaultTTL)
		}
		return oc
	}
	collectObjectErrs := func(oc objectCmds) {
		if oc.timelineZAdd != nil {
			res.ErrTimeline = oc.timelineZAdd.Err()
		}
		if oc.timelineExp != nil {
			res.ErrTimelineTTL = oc.timelineExp.Err()
		}
		if oc.settingsSet != nil {
			res.ErrUserSettings = oc.settingsSet.Err()
		}
	}

	// Helper pour pousser toutes les commandes Core dans un pipeline donné.
	type coreCmds struct {
		authSet     *goredis.StatusCmd
		sessSet     *goredis.StatusCmd
		sessIdxSet  *goredis.StatusCmd
		lexZAdd     *goredis.IntCmd
		liteSet     *goredis.StatusCmd
		langSAdd    *goredis.IntCmd
		enqueueCmds []goredis.Cmder
	}
	enqueueCoreCmds := func(pipe goredis.Pipeliner) coreCmds {
		var cc coreCmds
		if authSpan.ok {
			cc.authSet = pipe.Set(ctx, UsersAuth.KeyInt64(req.UserID), mpSlab[authSpan.start:authSpan.end], UsersAuth.DefaultTTL)
		}
		if sessSpan.ok {
			cc.sessSet = pipe.Set(ctx, Sessions.KeyInt64(req.SessionID), mpSlab[sessSpan.start:sessSpan.end], Sessions.DefaultTTL)
			if req.SessionIndexKey != "" && SessionIndexes != nil && SessionIndexes.IsReady() {
				cc.sessIdxSet = pipe.Set(ctx, SessionIndexes.Key(req.SessionIndexKey), req.SessionID, SessionIndexes.DefaultTTL)
			}
		}
		if req.LexEntry != "" && UsersLex != nil && UsersLex.IsReady() {
			cc.lexZAdd = pipe.ZAdd(ctx, UsersLex.Key(req.LexGlobalKey), goredis.Z{Score: 0, Member: req.LexEntry})
		}
		if liteSpan.ok {
			cc.liteSet = pipe.Set(ctx, UsersLite.KeyInt64(req.UserID), mpSlab[liteSpan.start:liteSpan.end], UsersLite.DefaultTTL)
		}
		if req.IndexLang && req.UserLang >= 0 && UsersLang != nil && UsersLang.IsReady() {
			cc.langSAdd = pipe.SAdd(ctx, UsersLang.KeyInt64(int64(req.UserLang)), req.UserID)
		}
		if len(shardGroups) > 0 {
			cc.enqueueCmds = make([]goredis.Cmder, 0, len(shardGroups)*3)
			for shardID, payloads := range shardGroups {
				statsKey := StatsShardKey(shardID)
				cc.enqueueCmds = append(cc.enqueueCmds,
					pipe.RPush(ctx, QueueShardKey(shardID), payloads...),
					pipe.HIncrBy(ctx, statsKey, "count", int64(len(payloads))),
					pipe.HSetNX(ctx, statsKey, "ts", enqueueNow),
				)
			}
		}
		return cc
	}
	collectCoreErrs := func(cc coreCmds) {
		if cc.authSet != nil {
			res.ErrUserAuth = cc.authSet.Err()
		}
		if cc.sessSet != nil && cc.sessSet.Err() != nil {
			res.ErrSession = cc.sessSet.Err()
		} else if cc.sessIdxSet != nil && cc.sessIdxSet.Err() != nil {
			res.ErrSession = cc.sessIdxSet.Err()
		}
		if cc.lexZAdd != nil {
			res.ErrLex = cc.lexZAdd.Err()
		}
		if cc.liteSet != nil {
			res.ErrUserLite = cc.liteSet.Err()
		}
		if cc.langSAdd != nil {
			res.ErrUserLang = cc.langSAdd.Err()
		}
		for _, cmd := range cc.enqueueCmds {
			if err := cmd.Err(); err != nil {
				res.ErrEnqueue = numan_error.NewInternal(err)
				break
			}
		}
	}

	// 3. Exécution :
	// - Si CoreClient == ObjectClient (Standalone / Benchmark / miniredis) -> 1 seul pipe.Exec (1 RTT total).
	// - Si CoreClient != ObjectClient (Production multi-tiers) -> 2 pipelines en parallèle (1 RTT wall-clock).
	if coreClient != nil && (objClient == nil || coreClient == objClient) {
		pipe := coreClient.Pipeline()
		cc := enqueueCoreCmds(pipe)
		var oc objectCmds
		if objClient != nil {
			oc = enqueueObjectCmds(pipe)
		}
		_, _ = pipe.Exec(ctx)
		collectCoreErrs(cc)
		collectObjectErrs(oc)
		return res
	}

	var wg sync.WaitGroup
	var cc coreCmds
	var oc objectCmds
	if coreClient != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pipe := coreClient.Pipeline()
			cc = enqueueCoreCmds(pipe)
			_, _ = pipe.Exec(ctx)
		}()
	}
	if objClient != nil {
		pipe := objClient.Pipeline()
		oc = enqueueObjectCmds(pipe)
		_, _ = pipe.Exec(ctx)
	}
	wg.Wait()
	collectCoreErrs(cc)
	collectObjectErrs(oc)
	return res
}
