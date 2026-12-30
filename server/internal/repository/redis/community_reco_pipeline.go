package redis

import (
	"context"
	"reflect"
	"strconv"

	"github.com/goccy/go-json"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	goredis "github.com/redis/go-redis/v9"
)

// CoreClientIdentity retourne un identifiant opaque de l'instance CoreClient courante
// afin de détecter automatiquement les réinitialisations de client (ex: tests parallèles / FakeRedisServer).
func CoreClientIdentity() uintptr {
	c := redisgo.CoreClient()
	if c == nil {
		return 0
	}
	v := reflect.ValueOf(c)
	if v.Kind() == reflect.Pointer || v.Kind() == reflect.UnsafePointer {
		return v.Pointer()
	}
	return 0
}

// CommunityRecoPhase1Raw regroupe les résultats bruts de la phase 1 de lecture des recommandations
// communautaires exécutée en un seul Pipeline Redis Core (Cluster-safe).
type CommunityRecoPhase1Raw struct {
	Ranked      []ZMember
	RankedErr   error
	Pins        map[string]string
	PinsErr     error
	FriendsIn   []string
	FriendsOut  []string
	FriendsErr  error
	HasFriendsQ bool
}

// buildRelationIndexKey construit "prefix:dir:state:userID" sur stack sans fmt.Sprintf.
func buildRelationIndexKey(prefix, dir string, relationState int, userID int64) string {
	var stack [96]byte
	buf := stack[:0]
	buf = append(buf, prefix...)
	buf = append(buf, ':')
	buf = append(buf, dir...)
	buf = append(buf, ':')
	buf = strconv.AppendInt(buf, int64(relationState), 10)
	buf = append(buf, ':')
	buf = strconv.AppendInt(buf, userID, 10)
	return string(buf)
}

// FetchCommunityRecoPhase1 exécute en un seul Pipeline Redis Core (1 RTT, Cluster-safe) :
//   - ZREVRANGE community:reco:ranked:{lang} 0 -1 WITHSCORES
//   - HGETALL   community:reco:pins:{lang}
//   - ZREVRANGE speed_relations:in:{state}:{userID} 0 (cap-1)   (si userID > 0 && friendCap > 0)
//   - ZREVRANGE speed_relations:out:{state}:{userID} 0 (cap-1)  (si userID > 0 && friendCap > 0)
//
// Chaque sous-résultat conserve sa propre erreur afin de préserver la dégradation gracieuse par étape.
func FetchCommunityRecoPhase1(
	ctx context.Context,
	lang string,
	userID int64,
	relationState int,
	friendCap int,
) (CommunityRecoPhase1Raw, error) {
	client := redisgo.CoreClient()
	if client == nil || CommunityRecoRanked == nil || CommunityRecoPins == nil {
		return CommunityRecoPhase1Raw{}, ErrNotInitialized
	}

	pipe := client.Pipeline()
	rankedCmd := pipe.ZRevRangeWithScores(ctx, CommunityRecoRanked.Key(lang), 0, -1)

	var pinsCmd *goredis.MapStringStringCmd
	if lang != "" {
		pinsCmd = pipe.HGetAll(ctx, CommunityRecoPins.Key(lang))
	}

	var inCmd, outCmd *goredis.StringSliceCmd
	queryFriends := userID > 0 && friendCap > 0 && SpeedRelationsIndex != nil
	if queryFriends {
		stop := int64(friendCap - 1)
		inCmd = pipe.ZRevRange(ctx, buildRelationIndexKey(SpeedRelationsIndex.Prefix, "in", relationState, userID), 0, stop)
		outCmd = pipe.ZRevRange(ctx, buildRelationIndexKey(SpeedRelationsIndex.Prefix, "out", relationState, userID), 0, stop)
	}

	// go-redis exécute et renseigne chaque commande individuellement même si l'une retourne Nil/erreur.
	_, _ = pipe.Exec(ctx)

	var res CommunityRecoPhase1Raw
	res.HasFriendsQ = queryFriends

	rawRanked, errRanked := rankedCmd.Result()
	if errRanked != nil && !numan_error.Is(errRanked, goredis.Nil) {
		res.RankedErr = errRanked
	} else if len(rawRanked) > 0 {
		res.Ranked = make([]ZMember, len(rawRanked))
		for i, z := range rawRanked {
			res.Ranked[i] = ZMember{Score: z.Score, Member: z.Member}
		}
	}

	if pinsCmd != nil {
		rawPins, errPins := pinsCmd.Result()
		if errPins != nil && !numan_error.Is(errPins, goredis.Nil) {
			res.PinsErr = errPins
		} else {
			res.Pins = rawPins
		}
	}

	if queryFriends {
		inList, errIn := inCmd.Result()
		if errIn != nil && !numan_error.Is(errIn, goredis.Nil) {
			res.FriendsErr = errIn
		} else {
			res.FriendsIn = inList
		}
		outList, errOut := outCmd.Result()
		if errOut != nil && !numan_error.Is(errOut, goredis.Nil) {
			if res.FriendsErr == nil {
				res.FriendsErr = errOut
			}
		} else {
			res.FriendsOut = outList
		}
	}

	return res, nil
}

// CommunityRecoPageHydrationRaw regroupe les résultats bruts d'hydratation de page (<= 50 communautés)
// exécutée en un seul Pipeline Redis Core (1 RTT, Cluster-safe).
type CommunityRecoPageHydrationRaw struct {
	// Alignés positionnellement 1:1 avec les `ids` passés à FetchCommunityRecoPageHydration.
	ConvMetaRaw       []string
	ConvMetaFound     []bool
	ConvMetaErr       error
	SpeedCommRaw      []string
	SpeedCommFound    []bool
	ParticipantCounts []int64
	MemberCountsErr   error
}

// FetchCommunityRecoPageHydration lit en un seul Pipeline Redis Core (1 RTT, Cluster-safe) :
//   - GET   ConvMeta (pour chaque id)
//   - GET   SpeedCommunity (pour chaque id)
//   - SCARD ConvParticipants (pour chaque id, coût O(1) Redis, évite le 2e RTT de fallback en cas de miss SpeedCommunity)
func FetchCommunityRecoPageHydration(ctx context.Context, ids []int64) (CommunityRecoPageHydrationRaw, error) {
	n := len(ids)
	if n == 0 {
		return CommunityRecoPageHydrationRaw{}, nil
	}
	client := redisgo.CoreClient()
	if client == nil {
		return CommunityRecoPageHydrationRaw{}, ErrNotInitialized
	}

	pipe := client.Pipeline()

	var metaCmds []*goredis.StringCmd
	if ConvMeta != nil {
		metaCmds = make([]*goredis.StringCmd, n)
		for i, id := range ids {
			metaCmds[i] = pipe.Get(ctx, ConvMeta.KeyInt64(id))
		}
	}

	var speedCmds []*goredis.StringCmd
	if SpeedCommunity != nil {
		speedCmds = make([]*goredis.StringCmd, n)
		for i, id := range ids {
			speedCmds[i] = pipe.Get(ctx, SpeedCommunity.KeyInt64(id))
		}
	}

	var cardCmds []*goredis.IntCmd
	if ConvParticipants != nil {
		cardCmds = make([]*goredis.IntCmd, n)
		for i, id := range ids {
			cardCmds[i] = pipe.SCard(ctx, ConvParticipants.KeyInt64(id))
		}
	}

	_, _ = pipe.Exec(ctx)

	res := CommunityRecoPageHydrationRaw{
		ConvMetaRaw:       make([]string, n),
		ConvMetaFound:     make([]bool, n),
		SpeedCommRaw:      make([]string, n),
		SpeedCommFound:    make([]bool, n),
		ParticipantCounts: make([]int64, n),
	}

	for i, cmd := range metaCmds {
		val, err := cmd.Result()
		if err != nil {
			if !numan_error.Is(err, goredis.Nil) && res.ConvMetaErr == nil {
				res.ConvMetaErr = err
			}
			continue
		}
		res.ConvMetaRaw[i] = val
		res.ConvMetaFound[i] = true
	}

	for i, cmd := range speedCmds {
		val, err := cmd.Result()
		if err != nil {
			if !numan_error.Is(err, goredis.Nil) && res.MemberCountsErr == nil {
				res.MemberCountsErr = err
			}
			continue
		}
		res.SpeedCommRaw[i] = val
		res.SpeedCommFound[i] = true
	}

	for i, cmd := range cardCmds {
		card, err := cmd.Result()
		if err != nil {
			if !numan_error.Is(err, goredis.Nil) && res.MemberCountsErr == nil {
				res.MemberCountsErr = err
			}
			continue
		}
		res.ParticipantCounts[i] = card
	}

	return res, nil
}

// AdminCommunityCoreSyncOps décrit un lot d'écritures Redis Core consécutives à une mutation admin
// (pin/unpin/partner) à exécuter atomiquement en un seul Pipeline Redis Core (1 RTT).
type AdminCommunityCoreSyncOps struct {
	// Pin HASH updates (optionnels)
	PinLang       string
	DeletePinSlot int
	SetPinSlot    int
	SetPinConvID  int64

	// ConvMeta SET (optionnel, plusieurs entrées possibles ex: cible + déplacée)
	ConvMetaUpdates []AdminConvMetaUpdate

	// Write-Behind TargetMongo (optionnel, plusieurs entrées possibles)
	EnqueueItems []EnqueueItem
}

// AdminConvMetaUpdate représente une écriture ConvMeta à inclure dans le pipeline Core.
type AdminConvMetaUpdate struct {
	ConvID int64
	Data   any
}

// AdminCommunityCoreSyncResult détaille les erreurs éventuelles par groupe de commandes.
type AdminCommunityCoreSyncResult struct {
	DeletePinErr error
	SetPinErr    error
	ConvMetaErr  error
	EnqueueErr   error
}

// ExecAdminCommunityCoreSync exécute en un seul Pipeline Redis Core (1 RTT) l'ensemble des écritures
// Core post-Postgres d'une mutation admin (HDEL/HSET pins + SET ConvMeta + EnqueueDB Write-Behind).
func ExecAdminCommunityCoreSync(ctx context.Context, ops AdminCommunityCoreSyncOps) AdminCommunityCoreSyncResult {
	var res AdminCommunityCoreSyncResult
	client := redisgo.CoreClient()
	if client == nil {
		if ops.DeletePinSlot > 0 {
			res.DeletePinErr = ErrNotInitialized
		}
		if ops.SetPinSlot > 0 && ops.SetPinConvID > 0 {
			res.SetPinErr = ErrNotInitialized
		}
		if len(ops.ConvMetaUpdates) > 0 {
			res.ConvMetaErr = ErrNotInitialized
		}
		if len(ops.EnqueueItems) > 0 {
			res.EnqueueErr = ErrNotInitialized
		}
		return res
	}

	// Sérialiser les payloads avant de construire le pipeline (et libérer les buffers poolés après Exec).
	var releases []func()
	defer func() {
		for _, rel := range releases {
			rel()
		}
	}()

	type encodedMeta struct {
		key  string
		data []byte
	}
	var metas []encodedMeta
	if len(ops.ConvMetaUpdates) > 0 && ConvMeta != nil {
		metas = make([]encodedMeta, 0, len(ops.ConvMetaUpdates))
		for _, u := range ops.ConvMetaUpdates {
			b, rel, err := marshalMsgPackPooled(u.Data)
			if err != nil {
				res.ConvMetaErr = err
				continue
			}
			releases = append(releases, rel)
			metas = append(metas, encodedMeta{
				key:  ConvMeta.KeyInt64(u.ConvID),
				data: b,
			})
		}
	}

	type encodedEvent struct {
		shardID int
		bytes   []byte
	}
	var events []encodedEvent
	var now int64
	if len(ops.EnqueueItems) > 0 {
		now = domain.NowMillis()
		events = make([]encodedEvent, 0, len(ops.EnqueueItems))
		for _, item := range ops.EnqueueItems {
			ev := AsyncEvent{
				ID:        item.ID,
				Type:      item.Entity,
				Action:    item.Action,
				Payload:   item.Data,
				Targets:   item.Target,
				Timestamp: now,
			}
			b, err := json.Marshal(ev)
			if err != nil {
				res.EnqueueErr = numan_error.NewInternal(err)
				continue
			}
			keyForSharding := item.ID
			if item.PartitionKey != 0 {
				keyForSharding = item.PartitionKey
			}
			events = append(events, encodedEvent{
				shardID: int(getShardID(keyForSharding)),
				bytes:   b,
			})
		}
	}

	pipe := client.Pipeline()
	hasCmds := false

	var delPinCmd *goredis.IntCmd
	if ops.PinLang != "" && ops.DeletePinSlot > 0 && CommunityRecoPins != nil {
		delPinCmd = pipe.HDel(ctx, CommunityRecoPins.Key(ops.PinLang), strconv.Itoa(ops.DeletePinSlot))
		hasCmds = true
	}

	var setPinCmd *goredis.IntCmd
	if ops.PinLang != "" && ops.SetPinSlot > 0 && ops.SetPinConvID > 0 && CommunityRecoPins != nil {
		setPinCmd = pipe.HSet(ctx, CommunityRecoPins.Key(ops.PinLang), strconv.Itoa(ops.SetPinSlot), strconv.FormatInt(ops.SetPinConvID, 10))
		hasCmds = true
	}

	var metaCmds []*goredis.StatusCmd
	if len(metas) > 0 {
		metaCmds = make([]*goredis.StatusCmd, len(metas))
		for i, m := range metas {
			metaCmds[i] = pipe.Set(ctx, m.key, m.data, ConvMeta.DefaultTTL)
		}
		hasCmds = true
	}

	var enqueueCmds []goredis.Cmder
	if len(events) > 0 {
		if len(events) == 1 {
			e := events[0]
			qKey := QueueShardKey(e.shardID)
			sKey := StatsShardKey(e.shardID)
			enqueueCmds = []goredis.Cmder{
				pipe.RPush(ctx, qKey, e.bytes),
				pipe.HIncrBy(ctx, sKey, "count", 1),
				pipe.HSetNX(ctx, sKey, "ts", now),
			}
		} else {
			shardCounts := make(map[int]int64, len(events))
			enqueueCmds = make([]goredis.Cmder, 0, len(events)*3)
			for _, e := range events {
				enqueueCmds = append(enqueueCmds, pipe.RPush(ctx, QueueShardKey(e.shardID), e.bytes))
				shardCounts[e.shardID]++
			}
			for shardID, cnt := range shardCounts {
				sKey := StatsShardKey(shardID)
				enqueueCmds = append(enqueueCmds,
					pipe.HIncrBy(ctx, sKey, "count", cnt),
					pipe.HSetNX(ctx, sKey, "ts", now),
				)
			}
		}
		hasCmds = true
	}

	if !hasCmds {
		return res
	}

	_, _ = pipe.Exec(ctx)

	if delPinCmd != nil {
		if err := delPinCmd.Err(); err != nil && !numan_error.Is(err, goredis.Nil) {
			res.DeletePinErr = err
		}
	}
	if setPinCmd != nil {
		if err := setPinCmd.Err(); err != nil && !numan_error.Is(err, goredis.Nil) {
			res.SetPinErr = err
		}
	}
	for _, cmd := range metaCmds {
		if err := cmd.Err(); err != nil && !numan_error.Is(err, goredis.Nil) && res.ConvMetaErr == nil {
			res.ConvMetaErr = err
		}
	}
	for _, cmd := range enqueueCmds {
		if err := cmd.Err(); err != nil && !numan_error.Is(err, goredis.Nil) && res.EnqueueErr == nil {
			res.EnqueueErr = numan_error.NewInternal(err)
		}
	}

	return res
}
